// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore doccheck docgen goldmark yuin

// doccheck validates local documentation links and reachability from the documentation hub.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
	"golang.org/x/net/html"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

type page struct {
	links   []link
	anchors map[string]bool
}

type link struct {
	destination string
	navigable   bool
}

type checker struct {
	root  string
	pages map[string]*page
}

func main() {
	root := flag.String("root", ".", "repository root")
	strict := flag.Bool("strict-reachability", false, "fail when documentation pages are unreachable")
	flag.Parse()
	if err := run(*root, *strict, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(root string, strict bool, out io.Writer) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	c := &checker{root: root, pages: map[string]*page{}}
	var scoped []string
	// docgen.go writes the generated CLI reference to this ignored directory.
	generated := filepath.Join(root, "cli", "azd", "docs", "md")
	for _, dir := range []string{"docs", filepath.Join("cli", "azd", "docs")} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() && path == generated {
				return filepath.SkipDir
			}
			if !entry.IsDir() && strings.EqualFold(filepath.Ext(path), ".md") {
				scoped = append(scoped, path)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	var failures []string
	for _, name := range scoped {
		p, err := c.read(name)
		if err != nil {
			return err
		}
		for _, link := range p.links {
			if _, err := c.resolve(name, link.destination); err != nil {
				failures = append(failures, fmt.Sprintf("%s: %s: %v", c.relative(name), link.destination, err))
			}
		}
	}
	sort.Strings(failures)
	for _, failure := range failures {
		fmt.Fprintln(out, failure)
	}

	visited := map[string]bool{}
	queue := []string{filepath.Join(root, "docs", "README.md")}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if visited[name] {
			continue
		}
		visited[name] = true
		p, err := c.read(name)
		if err != nil {
			return err
		}
		for _, link := range p.links {
			if !link.navigable {
				continue
			}
			target, err := c.resolve(name, link.destination)
			if err == nil && target != "" && strings.EqualFold(filepath.Ext(target), ".md") && !visited[target] {
				queue = append(queue, target)
			}
		}
	}
	var unreachable []string
	for _, name := range scoped {
		if !visited[name] {
			unreachable = append(unreachable, c.relative(name))
		}
	}
	sort.Strings(unreachable)
	for _, name := range unreachable {
		fmt.Fprintf(out, "unreachable: %s\n", name)
	}
	fmt.Fprintf(out, "Checked %d documentation pages; %d broken links, %d unreachable pages.\n",
		len(scoped), len(failures), len(unreachable))
	if len(failures) > 0 || (strict && len(unreachable) > 0) {
		return errors.New("documentation validation failed")
	}
	return nil
}

func (c *checker) relative(path string) string {
	rel, err := filepath.Rel(c.root, path)
	if err != nil {
		return path
	}
	return filepath.ToSlash(rel)
}

func (c *checker) read(name string) (*page, error) {
	if p, ok := c.pages[name]; ok {
		return p, nil
	}
	if err := c.checkPath(name); err != nil {
		return nil, err
	}
	source, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	p := &page{anchors: map[string]bool{}}
	md := goldmark.New(
		goldmark.WithExtensions(extension.GFM),
	)
	doc := md.Parser().Parse(text.NewReader(source))
	headingIDs := map[string]bool{}
	err = ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := node.(type) {
		case *ast.Link:
			destination := string(util.URLEscape(n.Destination, true))
			p.links = append(p.links, link{destination: destination, navigable: true})
		case *ast.Image:
			destination := string(util.URLEscape(n.Destination, true))
			p.links = append(p.links, link{destination: destination})
		case *ast.Heading:
			id, err := headingID(md, n, source, headingIDs)
			if err != nil {
				return ast.WalkStop, err
			}
			p.anchors[id] = true
		case *ast.RawHTML:
			var content []byte
			for i := 0; i < n.Segments.Len(); i++ {
				segment := n.Segments.At(i)
				content = append(content, segment.Value(source)...)
			}
			parseHTML(content, p)
		case *ast.HTMLBlock:
			var content []byte
			for i := 0; i < n.Lines().Len(); i++ {
				segment := n.Lines().At(i)
				content = append(content, segment.Value(source)...)
			}
			if n.HasClosure() {
				content = append(content, n.ClosureLine.Value(source)...)
			}
			parseHTML(content, p)
		}
		return ast.WalkContinue, nil
	})
	if err != nil {
		return nil, err
	}
	c.pages[name] = p
	return p, nil
}

func headingID(md goldmark.Markdown, heading *ast.Heading, source []byte, used map[string]bool) (string, error) {
	var rendered bytes.Buffer
	if err := md.Renderer().Render(&rendered, source, heading); err != nil {
		return "", err
	}
	var title strings.Builder
	tokenizer := html.NewTokenizer(&rendered)
	for {
		kind := tokenizer.Next()
		if kind == html.ErrorToken {
			if err := tokenizer.Err(); !errors.Is(err, io.EOF) {
				return "", err
			}
			break
		}
		if kind == html.TextToken {
			title.Write(tokenizer.Text())
		}
	}
	var slug strings.Builder
	for _, r := range cases.Lower(language.Und).String(title.String()) {
		switch {
		case r == ' ':
			slug.WriteByte('-')
		// GitHub preserves connector punctuation and enclosed letters but removes other symbols.
		case unicode.IsLetter(r), unicode.IsDigit(r), unicode.Is(unicode.Nl, r), unicode.IsMark(r),
			unicode.Is(unicode.Pc, r), r == '-', r >= 'ⓐ' && r <= 'ⓩ', r >= '🄰' && r <= '🅉':
			slug.WriteRune(r)
		}
	}
	base := slug.String()
	id := base
	for i := 1; used[id]; i++ {
		id = fmt.Sprintf("%s-%d", base, i)
	}
	used[id] = true
	return id, nil
}

func parseHTML(content []byte, p *page) {
	tokenizer := html.NewTokenizer(bytes.NewReader(content))
	for {
		kind := tokenizer.Next()
		if kind == html.ErrorToken {
			return
		}
		if kind != html.StartTagToken && kind != html.SelfClosingTagToken {
			continue
		}
		token := tokenizer.Token()
		for _, attr := range token.Attr {
			switch {
			case attr.Key == "id" || (token.Data == "a" && attr.Key == "name"):
				p.anchors[attr.Val] = true
			case token.Data == "a" && attr.Key == "href":
				p.links = append(p.links, link{destination: attr.Val, navigable: true})
			case token.Data == "img" && attr.Key == "src":
				p.links = append(p.links, link{destination: attr.Val})
			}
		}
	}
}

func (c *checker) resolve(from, link string) (string, error) {
	u, err := url.Parse(link)
	if err != nil {
		return "", err
	}
	if u.IsAbs() || u.Host != "" {
		return "", nil
	}
	name := from
	if u.Path != "" {
		if after, ok := strings.CutPrefix(u.Path, "/"); ok {
			name = filepath.Join(c.root, filepath.FromSlash(after))
		} else {
			name = filepath.Join(filepath.Dir(from), filepath.FromSlash(u.Path))
		}
	}
	info, err := os.Stat(name)
	if err != nil {
		return "", fmt.Errorf("target does not exist: %w", err)
	}
	if err := c.checkPath(name); err != nil {
		return "", err
	}
	if info.IsDir() {
		readme := filepath.Join(name, "README.md")
		if _, err := os.Stat(readme); err == nil {
			if err := c.checkPath(readme); err != nil {
				return "", err
			}
			name = readme
		} else if errors.Is(err, os.ErrNotExist) {
			return "", nil
		} else {
			return "", err
		}
	}
	if u.Fragment != "" && strings.EqualFold(filepath.Ext(name), ".md") {
		p, err := c.read(name)
		if err != nil {
			return "", err
		}
		if !p.anchors[u.Fragment] {
			return "", fmt.Errorf("fragment #%s does not exist", u.Fragment)
		}
	}
	return name, nil
}

func (c *checker) checkPath(name string) error {
	resolved, err := filepath.EvalSymlinks(name)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(c.root, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("target is outside the repository")
	}
	return nil
}
