// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	gitignore "github.com/denormal/go-gitignore"
)

const (
	agentIgnoreFileName = ".agentignore"
	agentIgnoreMaxSize  = 1 << 20 // 1 MB
)

// defaultExclusionsContent is used as the matcher when no .agentignore file exists.
// Generated from DefaultAgentIgnoreContent() to maintain a single source of truth.
var defaultExclusionsContent = DefaultAgentIgnoreContent()

const azdManagedExclusionsContent = `# azd-managed resource definitions
connection.yaml
connection.yml
toolbox.yaml
toolbox.yml

# azd-generated Teams app artifacts
appPackage.zip
.appPackage.zip.azd-generated
TEAMS_APP_SETUP.md
`

// sensitiveExclusionsContent lists paths that commonly hold secrets or local state:
// .env files, azd environment values under .azure/, and git history. Unlike the other
// defaults, they also apply when the project has its own .agentignore, so a file written
// for an unrelated reason can't silently ship them. Because later gitignore patterns win,
// that file can still re-include one with an explicit negation.
const sensitiveExclusionsContent = `# Security / secrets. Excluded even when removed from this file;
# re-include one only if the agent must deploy it, for example: !.env
.env
.env.*
.azure/
.git/
`

// sensitiveMatcher matches only sensitiveExclusionsContent. Relative matching ignores
// the base directory, so one matcher serves every source directory.
var sensitiveMatcher = gitignore.New(strings.NewReader(sensitiveExclusionsContent), "", nil)

// utf8BOM is the byte order mark that some Windows editors prepend to UTF-8 files.
var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// agentIgnoreMatcher provides path matching for agent code deploy packaging.
type agentIgnoreMatcher struct {
	ignore        gitignore.GitIgnore // from .agentignore file or defaults
	hasUserIgnore bool
	// installed holds files that pip installed into srcDir. Nil when there are none.
	installed *installedPackages
	// packageIgnore is used for installed paths. It is ignore without the generated
	// .NET and Node rules, so every other rule keeps its original order.
	packageIgnore gitignore.GitIgnore
}

// newAgentIgnoreMatcher creates a matcher by reading .agentignore from srcDir.
// If no .agentignore exists, defaults are used. A user file replaces the defaults
// except for the sensitive and azd-managed exclusions, which still apply unless the
// file re-includes a path with a negation.
func newAgentIgnoreMatcher(ctx context.Context, srcDir string) (*agentIgnoreMatcher, error) {
	_ = ctx // reserved for future cancellation support
	m := &agentIgnoreMatcher{}

	// Try to load user's .agentignore
	ig, packageIg, err := loadAgentIgnore(ctx, srcDir)
	if err != nil {
		return nil, err
	}

	if ig != nil {
		m.ignore = ig
		m.packageIgnore = packageIg
		m.hasUserIgnore = true
	} else {
		// No .agentignore file — use defaults
		m.ignore = gitignore.New(
			strings.NewReader(defaultExclusionsContent),
			srcDir,
			nil,
		)
		m.packageIgnore = gitignore.New(
			strings.NewReader(withoutForeignEcosystemRules(defaultExclusionsContent)),
			srcDir,
			nil,
		)
	}

	m.installed = loadInstalledPackages(srcDir)

	return m, nil
}

// ShouldExclude returns true if the given path should be excluded from the ZIP.
// relPath is the path relative to srcDir using forward slashes.
// isDir indicates whether the path is a directory.
//
// The generated .NET and Node rules (bin/, obj/, node_modules/, Dockerfile and so on)
// have no leading slash, so they also match inside installed Python packages. Paths
// that a package's RECORD lists are matched without those rules. Unlisted paths keep
// the normal behavior, including exclusions inherited from a parent directory.
func (m *agentIgnoreMatcher) ShouldExclude(relPath string, isDir bool) bool {
	if m.installed.contains(relPath, isDir) {
		return matches(m.packageIgnore, relPath, isDir)
	}
	// The walk may have entered an excluded directory to reach installed files.
	for i, r := range relPath {
		if r == '/' && matches(m.ignore, relPath[:i], true) {
			return true
		}
	}
	return matches(m.ignore, relPath, isDir)
}

func matches(ignore gitignore.GitIgnore, relPath string, isDir bool) bool {
	match := ignore.Relative(relPath, isDir)
	return match != nil && match.Ignore()
}

// loadAgentIgnore reads an .agentignore file from srcDir.
// It returns the matcher for project paths and the one for installed package paths,
// or all nils if no file exists.
func loadAgentIgnore(
	ctx context.Context,
	srcDir string,
) (gitignore.GitIgnore, gitignore.GitIgnore, error) {
	_ = ctx // reserved for future cancellation support
	path := filepath.Join(srcDir, agentIgnoreFileName)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("reading %s: %w", agentIgnoreFileName, err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s must be a regular file", agentIgnoreFileName)
	}
	if info.Size() > agentIgnoreMaxSize {
		return nil, nil, fmt.Errorf("%s exceeds maximum size (%d bytes)", agentIgnoreFileName, agentIgnoreMaxSize)
	}

	f, err := os.Open(path) //nolint:gosec // path is constructed from a known directory + constant filename
	if err != nil {
		return nil, nil, fmt.Errorf("reading %s: %w", agentIgnoreFileName, err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, agentIgnoreMaxSize+1))
	if err != nil {
		return nil, nil, fmt.Errorf("reading %s: %w", agentIgnoreFileName, err)
	}
	if int64(len(data)) > agentIgnoreMaxSize {
		return nil, nil, fmt.Errorf("%s exceeds maximum size (%d bytes)", agentIgnoreFileName, agentIgnoreMaxSize)
	}

	// Strip UTF-8 BOM
	data = bytes.TrimPrefix(data, utf8BOM)

	// Only a file that azd generated has its .NET and Node rules relaxed for installed
	// packages. Rules in a hand-written file are authoritative.
	packageData := data
	firstLine, _, _ := bytes.Cut(data, []byte("\n"))
	if string(bytes.TrimRight(firstLine, "\r")) == generatedAgentIgnoreHeader {
		packageData = []byte(withoutForeignEcosystemRules(string(data)))
	}

	// Always-applied exclusions go first. gitignore lets later patterns win, so they hold
	// unless the user's file explicitly re-includes a path with a negation.
	prefix := sensitiveExclusionsContent + "\n" + azdManagedExclusionsContent + "\n"
	build := func(content []byte) gitignore.GitIgnore {
		return gitignore.New(strings.NewReader(prefix+string(content)), srcDir, nil)
	}

	return build(data), build(packageData), nil
}

// walkCodePackageFiles calls visit for every file that code deploy packages from srcDir:
// regular files the matcher doesn't exclude, outside excluded directories. relPath is
// relative to srcDir and uses forward slashes.
func walkCodePackageFiles(
	srcDir string,
	matcher *agentIgnoreMatcher,
	visit func(path, relPath string) error,
) error {
	return filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		// Get relative path
		relPath, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}

		// Skip root
		if relPath == "." {
			return nil
		}

		// Normalize to forward slashes for ZIP
		relPath = filepath.ToSlash(relPath)

		// Skip symlinked directories to avoid traversing outside the project root
		if d.IsDir() && d.Type()&fs.ModeSymlink != 0 {
			return filepath.SkipDir
		}

		// Check directory exclusions
		if d.IsDir() {
			if matcher.ShouldExclude(relPath, true) {
				return filepath.SkipDir
			}
			return nil
		}

		// Skip symlinks to avoid including files outside the agent directory
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}

		// Check file exclusions
		if matcher.ShouldExclude(relPath, false) {
			return nil
		}

		return visit(path, relPath)
	})
}

// sensitivePathRoot returns the shortest prefix of relPath, a packaged file path relative
// to the source directory, that sensitiveExclusionsContent matches, or "" when none does.
// A matching directory prefix keeps its trailing slash.
func sensitivePathRoot(relPath string) string {
	for i, r := range relPath {
		if r == '/' && matchesSensitivePath(relPath[:i], true) {
			return relPath[:i+1]
		}
	}
	if matchesSensitivePath(relPath, false) {
		return relPath
	}
	return ""
}

func matchesSensitivePath(relPath string, isDir bool) bool {
	match := sensitiveMatcher.Relative(relPath, isDir)
	return match != nil && match.Ignore()
}

// generatedAgentIgnoreHeader is the first line of the file azd generates.
const generatedAgentIgnoreHeader = "# Files excluded from agent code deployment packaging."

// DefaultAgentIgnoreContent returns the default .agentignore file content
// that should be generated during `azd ai agent init`.
func DefaultAgentIgnoreContent() string {
	return generatedAgentIgnoreHeader + `
# Uses .gitignore syntax.
# Note: only the root .agentignore is read; subdirectory files are not supported.
#
# To include a file that is excluded by default, use negation: !filename

# azd tooling files
agent.yaml
agent.manifest.yaml
azure.yaml
connection.yaml
connection.yml
toolbox.yaml
toolbox.yml
.agentignore
appPackage.zip
.appPackage.zip.azd-generated
TEAMS_APP_SETUP.md

` + sensitiveExclusionsContent + `
# Python
__pycache__/
.venv/
venv/
*.pyc
*.pyo
.mypy_cache/
.pytest_cache/

# .NET
bin/
obj/
*.user
*.suo
.vs/

# Node
node_modules/

# Docker (not used in code deploy)
Dockerfile
.dockerignore
`
}
