// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build mage

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/template"
)

const (
	scaffoldModule = "contoso.scaffold"
	azdSDKModule   = "github.com/azure/azure-dev/cli/azd"
)

// UpdateGoScaffold refreshes the Go project shipped by azd x init against the latest stable azd SDK.
func UpdateGoScaffold() error {
	azdDir, cleanup, err := mageInit()
	if err != nil {
		return err
	}
	defer cleanup()

	core, err := loadGoModFile(filepath.Join(azdDir, "go.mod"))
	if err != nil {
		return fmt.Errorf("reading core go.mod: %w", err)
	}
	dir, err := os.MkdirTemp("", "azd-go-scaffold-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	src, err := os.OpenRoot(filepath.Join(
		azdDir, "extensions", "microsoft.azd.extensions", "internal", "resources", "languages", "go",
	))
	if err != nil {
		return err
	}
	defer src.Close()
	if err := renderGoScaffold(src.FS(), dir); err != nil {
		return fmt.Errorf("rendering Go scaffold: %w", err)
	}

	cmd := exec.Command("go", "list", "-m", "-f", "{{.Version}}", azdSDKModule+"@latest")
	cmd.Dir = dir
	cmd.Stderr = os.Stderr
	output, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("resolving the latest azd SDK: %w", err)
	}
	version := strings.TrimSpace(string(output))
	fmt.Printf("Refreshing the Go scaffold with azd SDK %s\n", version)
	if err := pinGoScaffoldDependencies(dir, core, version, os.Stdout); err != nil {
		return err
	}
	if err := runDependencyGoCommand(dir, os.Stdout, "mod", "tidy"); err != nil {
		return err
	}
	if err := checkGoScaffoldDependencies(dir, core, version); err != nil {
		return err
	}
	if err := runDependencyGoCommand(dir, os.Stdout, "build", "-mod=readonly", "./..."); err != nil {
		return err
	}

	mod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return err
	}
	sum, err := os.ReadFile(filepath.Join(dir, "go.sum"))
	if err != nil {
		return err
	}
	rest, ok := bytes.CutPrefix(mod, []byte("module "+scaffoldModule+"\n"))
	if !ok {
		return errors.New("unexpected module directive in generated go.mod")
	}
	mod = append([]byte("module {{.Metadata.Id}}\n"), rest...)
	if err := src.WriteFile("go.mod.tmpl", mod, 0o600); err != nil {
		return err
	}
	return src.WriteFile("go.sum", sum, 0o600)
}

func pinGoScaffoldDependencies(dir string, core *goModFile, version string, w io.Writer) error {
	if !regexp.MustCompile(`^v\d+\.\d+\.\d+$`).MatchString(version) {
		return fmt.Errorf("expected a stable azd SDK release, got %q", version)
	}
	mod, err := loadGoModFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return err
	}
	if len(mod.Replace) != 0 {
		return errors.New("the Go scaffold must not contain replace directives")
	}

	versions := core.directVersions()
	args := []string{"mod", "edit", "-go=" + core.Go, "-toolchain=none", "-require=" + azdSDKModule + "@" + version}
	for _, dep := range mod.Require {
		if target, ok := versions[dep.Path]; ok && !dep.Indirect && dep.Version != target {
			args = append(args, "-require="+dep.Path+"@"+target)
		}
	}
	return runDependencyGoCommand(dir, w, args...)
}

// Minimal version selection can raise a shared dependency above the version requested by core.
func checkGoScaffoldDependencies(dir string, core *goModFile, version string) error {
	mod, err := loadGoModFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return err
	}
	if mod.Go != core.Go || mod.Toolchain != "" {
		return fmt.Errorf("after go mod tidy, expected Go %s without a toolchain directive", core.Go)
	}
	direct := mod.directVersions()
	if direct[azdSDKModule] != version {
		return fmt.Errorf("expected a direct azd SDK requirement at %s after go mod tidy", version)
	}
	versions := core.directVersions()
	for path, found := range direct {
		if want, ok := versions[path]; ok && found != want {
			return fmt.Errorf("after go mod tidy the scaffold requires %s %s, expected %s", path, found, want)
		}
	}
	return nil
}

// Mage cannot import the extension's internal renderer. Only render the module and Go sources needed by Go tooling.
func renderGoScaffold(files fs.FS, dir string) error {
	data := map[string]any{
		"Metadata":      map[string]string{"Id": scaffoldModule, "Description": "Example extension"},
		"LeafNamespace": "scaffold",
	}
	return fs.WalkDir(files, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(path, ".tmpl")
		if entry.IsDir() || (name != "go.mod" && name != "go.sum" && !strings.HasSuffix(name, ".go")) {
			return nil
		}
		dest := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return err
		}
		content, err := fs.ReadFile(files, path)
		if err != nil {
			return err
		}
		if path != name {
			tmpl, err := template.New(name).Option("missingkey=error").
				Funcs(template.FuncMap{"strconvQuote": strconv.Quote}).Parse(string(content))
			if err != nil {
				return err
			}
			var rendered bytes.Buffer
			if err := tmpl.Execute(&rendered, data); err != nil {
				return err
			}
			content = rendered.Bytes()
		}
		return os.WriteFile(dest, content, 0o600)
	})
}
