// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build mage

package main

import (
	"bytes"
	"encoding/json"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testSharedDependency = "example.com/shared"

func TestDependencyVersionAligned(t *testing.T) {
	azdDir := newDependencyVersionTestRepo(t, "v1.2.0", "v1.2.0", nil)

	report, err := analyzeDependencyVersions(azdDir)
	if err != nil {
		t.Fatalf("analyze dependency versions: %v", err)
	}
	if len(report.Mismatches) != 0 {
		t.Fatalf("expected no mismatches, got %#v", report.Mismatches)
	}
	if len(report.StaleOverrides) != 0 {
		t.Fatalf("expected no stale overrides, got %#v", report.StaleOverrides)
	}
}

func TestDependencyVersionIgnoresIndirectRequirements(t *testing.T) {
	azdDir := newDependencyVersionTestRepo(t, "v1.2.0", "v1.1.0", nil)
	writeTestFile(t, filepath.Join(azdDir, "extensions", "test.extension", "go.mod"), `module example.com/extension

go 1.26.0

require example.com/shared v1.1.0 // indirect
`)

	report, err := analyzeDependencyVersions(azdDir)
	if err != nil {
		t.Fatalf("analyze dependency versions: %v", err)
	}
	if len(report.Mismatches) != 0 {
		t.Fatalf("expected indirect requirement to be ignored, got %#v", report.Mismatches)
	}
}

func TestDependencyVersionReportsMismatch(t *testing.T) {
	azdDir := newDependencyVersionTestRepo(t, "v1.2.0", "v1.1.0", nil)

	var output bytes.Buffer
	err := checkDependencyVersions(azdDir, &output)
	if err == nil {
		t.Fatal("expected dependency version validation to fail")
	}
	if !strings.Contains(output.String(), "example.com/shared uses v1.1.0, but azd core requires v1.2.0") {
		t.Fatalf("unexpected output:\n%s", output.String())
	}
}

func TestDependencyVersionAllowsExactOverride(t *testing.T) {
	override := dependencyVersionOverride{
		Module:     "extensions/test.extension",
		Dependency: testSharedDependency,
		Version:    "v1.1.0",
		Reason:     "The extension temporarily requires the older API.",
		Issue:      "https://github.com/Azure/azure-dev/issues/9297",
	}
	azdDir := newDependencyVersionTestRepo(t, "v1.2.0", "v1.1.0", []dependencyVersionOverride{override})

	report, err := analyzeDependencyVersions(azdDir)
	if err != nil {
		t.Fatalf("analyze dependency versions: %v", err)
	}
	if len(report.Mismatches) != 0 || len(report.StaleOverrides) != 0 {
		t.Fatalf("expected override to allow mismatch, got %#v", report)
	}
}

func TestDependencyVersionReportsStaleOverride(t *testing.T) {
	override := dependencyVersionOverride{
		Module:     "extensions/test.extension",
		Dependency: testSharedDependency,
		Version:    "v1.1.0",
		Reason:     "The extension temporarily requires the older API.",
		Issue:      "https://github.com/Azure/azure-dev/issues/9297",
	}
	azdDir := newDependencyVersionTestRepo(t, "v1.2.0", "v1.2.0", []dependencyVersionOverride{override})

	report, err := analyzeDependencyVersions(azdDir)
	if err != nil {
		t.Fatalf("analyze dependency versions: %v", err)
	}
	if len(report.StaleOverrides) != 1 {
		t.Fatalf("expected one stale override, got %#v", report.StaleOverrides)
	}
}

func TestDependencyVersionRejectsInvalidOverrideIssue(t *testing.T) {
	override := dependencyVersionOverride{
		Module:     "extensions/test.extension",
		Dependency: testSharedDependency,
		Version:    "v1.1.0",
		Reason:     "The extension temporarily requires the older API.",
		Issue:      "https://example.com/issues/1",
	}
	azdDir := newDependencyVersionTestRepo(t, "v1.2.0", "v1.1.0", []dependencyVersionOverride{override})

	_, err := analyzeDependencyVersions(azdDir)
	if err == nil || !strings.Contains(err.Error(), "must link to an Azure/azure-dev issue") {
		t.Fatalf("expected invalid issue error, got %v", err)
	}
}

func TestDependencyVersionRejectsTrailingConfigContent(t *testing.T) {
	azdDir := newDependencyVersionTestRepo(t, "v1.2.0", "v1.2.0", nil)
	writeTestFile(
		t,
		filepath.Join(azdDir, dependencyVersionConfigFile),
		`{"overrides": []} {"overrides": []}`,
	)

	_, err := analyzeDependencyVersions(azdDir)
	if err == nil || !strings.Contains(err.Error(), "unexpected trailing content") {
		t.Fatalf("expected trailing content error, got %v", err)
	}
}

func TestDependencyVersionSyncsMismatch(t *testing.T) {
	azdDir := newDependencyVersionTestRepo(t, "v1.2.0", "v1.1.0", nil)
	sharedDir := filepath.Join(filepath.Dir(azdDir), "shared")
	writeTestFile(t, filepath.Join(sharedDir, "go.mod"), `module example.com/shared

go 1.26.0
`)
	writeTestFile(t, filepath.Join(sharedDir, "shared.go"), "package shared\n")

	extensionDir := filepath.Join(azdDir, "extensions", "test.extension")
	writeTestFile(t, filepath.Join(extensionDir, "main.go"), `package extension

import _ "example.com/shared"
`)
	writeTestFile(t, filepath.Join(extensionDir, "go.mod"), `module example.com/extension

go 1.26.0

require example.com/shared v1.1.0

replace example.com/shared => ../../../shared
`)

	var output bytes.Buffer
	if err := syncDependencyVersions(azdDir, &output); err != nil {
		t.Fatalf("sync dependency versions: %v\n%s", err, output.String())
	}

	mod, err := loadGoModFile(filepath.Join(extensionDir, "go.mod"))
	if err != nil {
		t.Fatalf("load synchronized go.mod: %v", err)
	}
	if len(mod.Require) != 1 || mod.Require[0].Version != "v1.2.0" {
		t.Fatalf("expected synchronized v1.2.0 requirement, got %#v", mod.Require)
	}
}

func TestRenderGoScaffold(t *testing.T) {
	src := filepath.Join("extensions", "microsoft.azd.extensions", "internal", "resources", "languages", "go")
	dir := t.TempDir()
	if err := renderGoScaffold(os.DirFS(src), dir); err != nil {
		t.Fatal(err)
	}
	mod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(mod, []byte("module "+scaffoldModule+"\n")) {
		t.Fatal("rendered module does not match the scaffold extension ID")
	}
	for _, path := range []string{"main.go", filepath.Join("internal", "cmd", "root.go")} {
		file := filepath.Join(dir, path)
		if _, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGoScaffoldDependencyRefresh(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "go.mod"), `module contoso.scaffold

go 1.26.0

require (
	github.com/azure/azure-dev/cli/azd v1.30.0
	example.com/shared v1.0.0
	example.com/other v1.0.0
)
`)
	core := &goModFile{Go: "1.27.0", Require: []goModRequirement{
		{Path: testSharedDependency, Version: "v1.2.0"},
		{Path: "example.com/other", Version: "v1.3.0", Indirect: true},
	}}
	var output bytes.Buffer
	if err := pinGoScaffoldDependencies(dir, core, "v1.41.0", &output); err != nil {
		t.Fatalf("pin scaffold dependencies: %v\n%s", err, output.String())
	}
	if err := checkGoScaffoldDependencies(dir, core, "v1.41.0"); err != nil {
		t.Fatal(err)
	}
	mod, err := loadGoModFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	got := mod.directVersions()
	if got[azdSDKModule] != "v1.41.0" || got[testSharedDependency] != "v1.2.0" || got["example.com/other"] != "v1.0.0" {
		t.Fatalf("unexpected scaffold dependencies: %v", got)
	}
}

func TestGoScaffoldRejectsDependencyDrift(t *testing.T) {
	core := &goModFile{Go: "1.27.0", Require: []goModRequirement{
		{Path: testSharedDependency, Version: "v1.2.0"},
	}}
	const sdk = "require github.com/azure/azure-dev/cli/azd v1.41.0"
	for _, tt := range []struct {
		name    string
		goMod   string
		wantErr string
	}{
		{"Go version", "go 1.26.0\n" + sdk, "Go 1.27.0"},
		{"toolchain directive", "go 1.27.0\ntoolchain go1.27.5\n" + sdk, "toolchain directive"},
		{"missing SDK", "go 1.27.0", "direct azd SDK"},
		{"indirect SDK", "go 1.27.0\n" + sdk + " // indirect", "direct azd SDK"},
		{"SDK version", "go 1.27.0\nrequire github.com/azure/azure-dev/cli/azd v1.40.0", "direct azd SDK"},
		{"shared dependency", "go 1.27.0\n" + sdk + "\nrequire example.com/shared v1.3.0", "example.com/shared"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeTestFile(t, filepath.Join(dir, "go.mod"), "module contoso.scaffold\n\n"+tt.goMod+"\n")
			err := checkGoScaffoldDependencies(dir, core, "v1.41.0")
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestGoScaffoldRejectsPrereleaseSDK(t *testing.T) {
	err := pinGoScaffoldDependencies(t.TempDir(), &goModFile{}, "v1.42.0-beta.1", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "stable azd SDK") {
		t.Fatalf("expected an unstable SDK error, got %v", err)
	}
}

func newDependencyVersionTestRepo(
	t *testing.T,
	coreVersion string,
	extensionVersion string,
	overrides []dependencyVersionOverride,
) string {
	t.Helper()
	azdDir := filepath.Join(t.TempDir(), "cli", "azd")
	writeTestFile(t, filepath.Join(azdDir, "go.mod"), `module example.com/core

go 1.26.0

require example.com/shared `+coreVersion+`
`)
	writeTestFile(t, filepath.Join(azdDir, "extensions", "test.extension", "go.mod"), `module example.com/extension

go 1.26.0

require example.com/shared `+extensionVersion+`
`)

	config, err := json.Marshal(dependencyVersionConfig{Overrides: overrides})
	if err != nil {
		t.Fatalf("marshal dependency version config: %v", err)
	}
	writeTestFile(t, filepath.Join(azdDir, dependencyVersionConfigFile), string(config))
	return azdDir
}

func writeTestFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create directory for %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
