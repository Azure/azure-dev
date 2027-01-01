// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFixture(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeFixture(t, root, "docs/README.md", `# Hub

[Guide][guide]
[Details](../cli/azd/docs/)
[External](https://example.com/missing.md)

`+"```md\n[Example](missing.md)\n```\n"+`
[guide]: guide.md#hello-world
`)
	writeFixture(t, root, "docs/guide.md", "# Hello world\n\n<a id=\"custom\"></a>\n")
	writeFixture(t, root, "cli/azd/docs/README.md", "# Implementation\n\n[Custom](../../../docs/guide.md#custom)\n")
	return root
}

func TestValidLinksAndReachability(t *testing.T) {
	root := fixture(t)
	var output bytes.Buffer
	if err := run(root, true, &output); err != nil {
		t.Fatalf("run: %v\n%s", err, output.String())
	}
}

func TestBrokenLocalLinkAndAnchor(t *testing.T) {
	root := fixture(t)
	writeFixture(t, root, "docs/broken.md", "[Missing](missing.md)\n[Anchor](guide.md#missing)\n")
	var output bytes.Buffer
	if err := run(root, false, &output); err == nil {
		t.Fatal("expected broken links to fail")
	}
	for _, want := range []string{
		"missing.md: target does not exist",
		"guide.md#missing: fragment #missing does not exist",
	} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("missing diagnostic %q in %s", want, output.String())
		}
	}
}

func TestMarkdownDestinationsResolveEscapesAndEntities(t *testing.T) {
	root := fixture(t)
	writeFixture(t, root, "docs/a_b.md", "# Notes\n")
	writeFixture(t, root, "docs/c_d.png", "fixture")
	writeFixture(t, root, "docs/README.md", "# Hub\n\n[Guide](guide.md)\n"+
		"[Details](../cli/azd/docs/)\n[Notes](a&#95;b.md)\n\n![Image](c\\_d.png)\n")
	var output bytes.Buffer
	if err := run(root, true, &output); err != nil {
		t.Fatalf("escaped Markdown destinations failed: %v\n%s", err, output.String())
	}
}

func TestReachabilityWarningAndStrictMode(t *testing.T) {
	root := fixture(t)
	writeFixture(t, root, "docs/unreachable.md", "# Unreachable\n")
	var output bytes.Buffer
	if err := run(root, false, &output); err != nil {
		t.Fatalf("warning mode failed: %v", err)
	}

	if !strings.Contains(output.String(), "unreachable: docs/unreachable.md") {
		t.Fatalf("missing warning: %s", output.String())
	}
	if err := run(root, true, &output); err == nil {
		t.Fatal("strict mode must fail for unreachable pages")
	}
}

func TestSkipsGeneratedCLIReference(t *testing.T) {
	root := fixture(t)
	writeFixture(t, root, "cli/azd/docs/md/azd.md", "# Generated\n\n[Missing](missing.md)\n")
	var output bytes.Buffer
	if err := run(root, true, &output); err != nil {
		t.Fatalf("generated reference was checked: %v\n%s", err, output.String())
	}
}

func TestRejectsLinksOutsideRepository(t *testing.T) {
	root := fixture(t)
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, []byte("# Outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(root, "docs", "outside.md")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	c := &checker{root: root, pages: map[string]*page{}}
	if _, err := c.resolve(filepath.Join(root, "docs", "README.md"), "outside.md"); err == nil {
		t.Fatal("expected a symlink outside the repository to be rejected")
	}
}

func TestImagesDoNotMakePagesReachable(t *testing.T) {
	root := fixture(t)
	writeFixture(t, root, "docs/guide.md", "# Hello world\n\n<a id=\"custom\"></a>\n\n![Image](isolated.md)\n")
	writeFixture(t, root, "docs/isolated.md", "# Isolated\n")
	var output bytes.Buffer
	if err := run(root, false, &output); err != nil {
		t.Fatalf("warning mode failed: %v\n%s", err, output.String())
	}
	if !strings.Contains(output.String(), "unreachable: docs/isolated.md") {
		t.Fatalf("image incorrectly made a page reachable: %s", output.String())
	}
}

func TestGitHubHeadingAnchors(t *testing.T) {
	root := fixture(t)
	writeFixture(t, root, "docs/guide.md", `# Hello world

<a id="custom"></a>

## Example Test_Cli_Extension_Capabilities
## [Build](README.md) & `+"`API`"+`
## Example Test_Cli_Extension_Capabilities
## Café
## İstanbul
## ΟΣ
## Circled ⓐ
## Compatibility A²

[First](#example-test_cli_extension_capabilities)
[Rendered heading](#build--api)
[Duplicate](#example-test_cli_extension_capabilities-1)
[Unicode](#caf%C3%A9)
[Unicode lowercase](#i%CC%87stanbul)
[Final sigma](#%CE%BF%CF%82)
[Circled](#circled-%E2%93%90)
[Superscript](#compatibility-a)
`)
	var output bytes.Buffer
	if err := run(root, true, &output); err != nil {
		t.Fatalf("valid GitHub anchors failed: %v\n%s", err, output.String())
	}
	writeFixture(t, root, "docs/invalid.md", "[Wrong](guide.md#example-test-cli-extension-capabilities)\n")
	output.Reset()
	if err := run(root, false, &output); err == nil ||
		!strings.Contains(output.String(), "fragment #example-test-cli-extension-capabilities does not exist") {
		t.Fatalf("expected the non-GitHub anchor to fail: %s", output.String())
	}
}

func TestHTMLLinksAndImages(t *testing.T) {
	root := fixture(t)
	writeFixture(t, root, "docs/guide.md", `# Hello world

<a id="custom"></a>
<div>
<a href="/docs/README.md#hub">Back</a>
<a href="/docs/missing.md">Missing</a>
<img src="/docs/missing.png">
</div>
`)
	var output bytes.Buffer
	if err := run(root, false, &output); err == nil {
		t.Fatal("expected broken HTML targets to fail")
	}
	for _, want := range []string{
		"/docs/missing.md: target does not exist",
		"/docs/missing.png: target does not exist",
	} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("missing diagnostic %q in %s", want, output.String())
		}
	}
	writeFixture(t, root, "docs/missing.png", "fixture")
	writeFixture(t, root, "docs/missing.md", "# Missing\n")
	output.Reset()
	if err := run(root, true, &output); err != nil {
		t.Fatalf("valid HTML links failed: %v\n%s", err, output.String())
	}
}
