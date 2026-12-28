// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"encoding/csv"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// recordMaxSize caps how much of a single RECORD file is read. Large wheels such as
// torch list a few tens of thousands of files, which is well below this.
const recordMaxSize = 32 << 20 // 32 MB

// foreignEcosystemPatterns are the default .agentignore rules that exist for .NET and
// Node projects (build output, IDE state, container files). They are written without
// a leading slash, so they also match inside installed Python packages, where those
// names are ordinary content: onnx/bin/, nodejs_wheel/bin/, vllm/.../obj/ and so on.
// Keys are the rule lines as azd generates them.
var foreignEcosystemPatterns = map[string]struct{}{
	"bin/":          {},
	"obj/":          {},
	"*.user":        {},
	"*.suo":         {},
	".vs/":          {},
	"node_modules/": {},
	"Dockerfile":    {},
	".dockerignore": {},
}

// withoutForeignEcosystemRules removes the lines that are exactly one of those rules.
func withoutForeignEcosystemRules(content string) string {
	var kept []string
	for line := range strings.SplitSeq(content, "\n") {
		if _, foreign := foreignEcosystemPatterns[strings.TrimSpace(line)]; !foreign {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// installedPackages is the set of paths that pip installed into the service directory
// (pip install -t .), as recorded by the RECORD file of each top-level *.dist-info
// directory. Paths are relative to the service directory and use forward slashes.
type installedPackages struct {
	files map[string]struct{}
	dirs  map[string]struct{} // every directory that holds at least one installed file
}

// contains reports whether relPath is an installed file, or, for a directory, whether
// it holds installed files. It is safe to call on a nil receiver.
func (p *installedPackages) contains(relPath string, isDir bool) bool {
	if p == nil {
		return false
	}
	set := p.files
	if isDir {
		set = p.dirs
	}
	_, ok := set[relPath]
	return ok
}

// loadInstalledPackages reads the RECORD files of *.dist-info directories in srcDir
// and in its immediate subdirectories (vendor/, lib/), matching what
// validatePythonBundledDeps accepts. It returns nil when none can be read. Reading is
// best effort: a bad RECORD only means its files get no special treatment.
func loadInstalledPackages(srcDir string) *installedPackages {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return nil
	}

	result := &installedPackages{
		files: map[string]struct{}{},
		dirs:  map[string]struct{}{},
	}
	result.addTarget(srcDir, "", entries)
	for _, e := range entries {
		if !e.IsDir() || strings.HasSuffix(e.Name(), ".dist-info") {
			continue
		}
		target := filepath.Join(srcDir, e.Name())
		if subEntries, err := os.ReadDir(target); err == nil {
			result.addTarget(target, e.Name(), subEntries)
		}
	}

	if len(result.files) == 0 {
		return nil
	}
	return result
}

// addTarget reads the RECORD files in one pip install target. prefix is the target's
// path relative to the service directory.
func (p *installedPackages) addTarget(targetDir, prefix string, entries []os.DirEntry) {
	for _, e := range entries {
		// DirEntry reports the entry itself, so a symlink to a directory is not IsDir.
		if e.IsDir() && strings.HasSuffix(e.Name(), ".dist-info") {
			p.addRecord(filepath.Join(targetDir, e.Name(), "RECORD"), prefix)
		}
	}
}

func (p *installedPackages) addRecord(recordPath, prefix string) {
	info, err := os.Lstat(recordPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() > recordMaxSize {
		return
	}
	f, err := os.Open(recordPath) //nolint:gosec // path is a known directory + constant filename
	if err != nil {
		return
	}
	defer f.Close()

	// RECORD is CSV: path,hash,size. Paths that contain commas are quoted.
	r := csv.NewReader(io.LimitReader(f, recordMaxSize))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	for {
		rec, err := r.Read()
		if err != nil {
			// io.EOF ends a clean read; anything else means a damaged file, so keep
			// what was read so far and stop.
			return
		}
		if len(rec) > 0 {
			p.add(prefix, rec[0])
		}
	}
}

func (p *installedPackages) add(prefix, recordEntry string) {
	rel := path.Clean(recordEntry)
	if rel == "." || rel == ".." || path.IsAbs(rel) || strings.HasPrefix(rel, "../") {
		return // outside the target directory
	}
	// pip install -t puts console scripts in <target>/bin/. They are generated for the
	// build machine and are not package content, so they keep being excluded.
	if strings.HasPrefix(rel, "bin/") {
		return
	}

	rel = path.Join(prefix, rel)
	p.files[rel] = struct{}{}
	for dir := path.Dir(rel); dir != "."; dir = path.Dir(dir) {
		if _, seen := p.dirs[dir]; seen {
			break // its parents were added with it
		}
		p.dirs[dir] = struct{}{}
	}
}
