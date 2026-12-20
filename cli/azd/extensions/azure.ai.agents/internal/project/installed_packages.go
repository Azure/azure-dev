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
// Keys are the pattern text exactly as the matcher reports it.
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

func isForeignEcosystemPattern(pattern string) bool {
	_, ok := foreignEcosystemPatterns[strings.TrimSpace(pattern)]
	return ok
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

// loadInstalledPackages reads the RECORD file of every top-level *.dist-info directory
// in srcDir. It returns nil when there are none, or when none can be read. Reading is
// best effort: an unreadable or malformed RECORD only means that package's files get
// no special treatment, which is the behavior before this existed.
func loadInstalledPackages(srcDir string) *installedPackages {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return nil
	}

	result := &installedPackages{
		files: map[string]struct{}{},
		dirs:  map[string]struct{}{},
	}
	for _, e := range entries {
		// DirEntry reports the entry itself, so a symlink to a directory is not IsDir.
		if !e.IsDir() || !strings.HasSuffix(e.Name(), ".dist-info") {
			continue
		}
		result.addRecord(filepath.Join(srcDir, e.Name(), "RECORD"))
	}

	if len(result.files) == 0 {
		return nil
	}
	return result
}

func (p *installedPackages) addRecord(recordPath string) {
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
			p.add(rec[0])
		}
	}
}

func (p *installedPackages) add(recordEntry string) {
	rel := path.Clean(recordEntry)
	if rel == "." || rel == ".." || path.IsAbs(rel) || strings.HasPrefix(rel, "../") {
		return // outside the target directory
	}
	// pip install -t puts console scripts in <target>/bin/. They are generated for the
	// build machine and are not package content, so they keep being excluded.
	if strings.HasPrefix(rel, "bin/") {
		return
	}

	p.files[rel] = struct{}{}
	for dir := path.Dir(rel); dir != "."; dir = path.Dir(dir) {
		if _, seen := p.dirs[dir]; seen {
			break // its parents were added with it
		}
		p.dirs[dir] = struct{}{}
	}
}
