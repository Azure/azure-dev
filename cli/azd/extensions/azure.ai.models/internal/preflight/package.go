// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore spiece

package preflight

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"mime/multipart"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxRequestBytes   = 64 * 1024 * 1024
	maxManifestBytes  = 16 * 1024 * 1024
	maxInventoryFiles = 250_000
	maxEvidenceParts  = 1_024
	maxPathLength     = 4_096
	configName        = "config.json"
	checkpointName    = "model.safetensors"
	indexName         = "model.safetensors.index.json"
)

var tokenizerFiles = []string{
	"added_tokens.json",
	"merges.txt",
	"special_tokens_map.json",
	"spiece.model",
	"tokenizer.json",
	"tokenizer.model",
	"tokenizer_config.json",
	"vocab.json",
	"vocab.txt",
}

// Package holds the inventory and restricts all evidence reads to the source directory.
type Package struct {
	root       *os.Root
	inventory  []inventoryItem
	files      map[string]fs.FileInfo
	totalBytes int64
}

// OpenPackage inventories a local directory without following symbolic links or junctions.
func OpenPackage(ctx context.Context, source string) (*Package, error) {
	abs, err := filepath.Abs(source)
	if err != nil {
		return nil, fmt.Errorf("resolve source folder: %w", err)
	}
	// Comparing paths before and after EvalSymlinks also detects ordinary Windows
	// short-name expansion. Inspect the entries themselves to detect actual links.
	var sourceInfo fs.FileInfo
	for path := abs; ; path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if err != nil {
			return nil, fmt.Errorf("inspect source folder: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("--source must not traverse a symbolic link or junction")
		}
		if path == abs {
			if !info.IsDir() {
				return nil, errors.New("--source must be a local directory")
			}
			sourceInfo = info
		}
		if filepath.Dir(path) == path {
			break
		}
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("resolve source folder: %w", err)
	}
	root, err := os.OpenRoot(real)
	if err != nil {
		return nil, fmt.Errorf("open source folder: %w", err)
	}
	if opened, err := root.Stat("."); err != nil || !os.SameFile(sourceInfo, opened) {
		_ = root.Close() //nolint:gosec // best-effort cleanup; preserve the primary error
		return nil, errors.New("source folder changed while opening it")
	}
	p := &Package{root: root, files: make(map[string]fs.FileInfo), inventory: []inventoryItem{}}
	minimumManifest := 0
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == "." {
			return nil
		}
		if !safePackagePath(path) {
			return fmt.Errorf("unsupported package path %q", path)
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%q is not a regular file; symbolic links, junctions and special files are not supported", path)
		}
		minimumManifest += len(path)
		if len(p.inventory) == maxInventoryFiles || minimumManifest > maxManifestBytes {
			return errors.New("source inventory exceeds the Assess manifest limits")
		}
		if info.Size() < 0 || info.Size() > math.MaxInt64-p.totalBytes {
			return errors.New("source inventory exceeds the supported total file size")
		}
		p.files[path] = info
		p.inventory = append(p.inventory, inventoryItem{Path: path, SizeBytes: info.Size()})
		p.totalBytes += info.Size()
		return nil
	})
	if err != nil {
		_ = root.Close() //nolint:gosec // best-effort cleanup; preserve the inventory error
		return nil, fmt.Errorf("inventory source folder: %w", err)
	}
	return p, nil
}

// Close releases the source directory handle.
func (p *Package) Close() error { return p.root.Close() }

// FileCount returns the number of inventoried files.
func (p *Package) FileCount() int { return len(p.inventory) }

// TotalBytes returns the combined sizes of all inventoried files.
func (p *Package) TotalBytes() int64 { return p.totalBytes }

// AvailableTokenizerFiles lists recognized tokenizer files at the root of the package.
func (p *Package) AvailableTokenizerFiles() []string {
	names := []string{}
	for _, path := range tokenizerFiles {
		if _, ok := p.files[path]; ok {
			names = append(names, path)
		}
	}
	return names
}

// Payload holds the exact multipart body, including framing, sent to Assess.
type Payload struct {
	Body        []byte
	ContentType string
	ShardCount  int
}

// BuildPayload collects only allowlisted metadata and constructs the bounded Assess request.
func (p *Package) BuildPayload(ctx context.Context, prepared PrepareResponse) (Payload, error) {
	m := manifest{Target: Target, WeightType: WeightType, ResolvedBase: prepared.ResolvedBase,
		Inventory: p.inventory, Evidence: []evidenceItem{}}
	var parts [][]byte
	var selected []string
	remaining := int64(maxRequestBytes)
	add := func(path, capture string) ([]byte, error) {
		if _, ok := p.files[path]; !ok {
			return nil, nil // Missing evidence is diagnosed by the service from the inventory.
		}
		if len(parts) == maxEvidenceParts {
			return nil, errors.New("source requires more than 1024 evidence parts")
		}
		data, err := p.readEvidence(ctx, path, capture, remaining)
		if err != nil {
			return nil, fmt.Errorf("collect evidence from %q: %w", path, err)
		}
		remaining -= int64(len(data))
		m.Evidence = append(m.Evidence, evidenceItem{Path: path, Part: fmt.Sprintf("file%d", len(parts)), Capture: capture})
		parts = append(parts, data)
		return data, nil
	}

	if _, err := add(configName, fullCapture); err != nil {
		return Payload{}, err
	}
	if _, ok := p.files[checkpointName]; ok {
		selected = []string{checkpointName}
	} else if index, err := add(indexName, fullCapture); err != nil {
		return Payload{}, err
	} else if index != nil {
		selected = indexShards(index)
	}
	shardCount := 0
	for _, path := range selected {
		header, err := add(path, headerCapture)
		if err != nil {
			return Payload{}, err
		}
		if header != nil {
			shardCount++
		}
	}
	seen := make(map[string]bool)
	for _, item := range prepared.TokenizerEvidence {
		if item.Capture != fullCapture || !slices.Contains(tokenizerFiles, item.Path) || seen[item.Path] {
			return Payload{}, errors.New("Prepare returned an invalid tokenizer evidence instruction")
		}
		seen[item.Path] = true
		if _, err := add(item.Path, fullCapture); err != nil {
			return Payload{}, err
		}
	}
	for _, item := range p.inventory {
		if err := ctx.Err(); err != nil {
			return Payload{}, err
		}
		current, err := p.root.Lstat(item.Path)
		if err != nil || !sameFileSnapshot(p.files[item.Path], current) {
			return Payload{}, fmt.Errorf("source file %q changed during metadata collection; retry with a stable folder", item.Path)
		}
	}
	payload, err := encodeMultipart(m, parts, maxRequestBytes)
	payload.ShardCount = shardCount
	return payload, err
}

func (p *Package) readEvidence(ctx context.Context, path, capture string, remaining int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := p.root.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	snapshot := p.files[path]
	before, err := file.Stat()
	if err != nil || !sameFileSnapshot(snapshot, before) {
		return nil, errors.New("source file changed since inventory")
	}
	var data []byte
	if capture == headerCapture {
		data, err = readSafeTensorsHeader(file, snapshot.Size(), remaining)
	} else {
		if snapshot.Size() > remaining {
			return nil, errors.New("metadata evidence exceeds the 64 MiB Assess request limit")
		}
		data = make([]byte, int(snapshot.Size()))
		_, err = io.ReadFull(file, data)
	}
	if err != nil {
		return nil, err
	}
	after, err := file.Stat()
	if err != nil || !sameFileSnapshot(snapshot, after) {
		return nil, errors.New("source file changed while reading evidence")
	}
	return data, ctx.Err()
}

func sameFileSnapshot(expected, actual fs.FileInfo) bool {
	return actual != nil && actual.Mode().IsRegular() && os.SameFile(expected, actual) &&
		expected.Size() == actual.Size() && expected.ModTime().Equal(actual.ModTime())
}

func safePackagePath(path string) bool {
	// Model Registry measures path length in UTF-16 code units.
	if !utf8.ValidString(path) || strings.ContainsAny(path, `\:`) || strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return false
	}
	length := 0
	for _, r := range path {
		length++
		if r > 0xffff {
			length++
		}
	}
	if length > maxPathLength {
		return false
	}
	for segment := range strings.SplitSeq(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

func indexShards(data []byte) []string {
	shards := make(map[string]struct{})
	// Send the original index even when malformed. Only read shards if its mapping is safe;
	// the service owns index diagnostics and determines whether the checkpoint matches.
	err := jsonObject(data, func(key string, value json.RawMessage) error {
		if key != "weight_map" {
			return nil
		}
		return jsonObject(value, func(_ string, value json.RawMessage) error {
			var path string
			if json.Unmarshal(value, &path) != nil || !safePackagePath(path) || !strings.HasSuffix(path, ".safetensors") {
				return errors.New("invalid shard path")
			}
			shards[path] = struct{}{}
			return nil
		})
	})
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(shards))
	for path := range shards {
		names = append(names, path)
	}
	slices.Sort(names)
	return names
}

type boundedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(data []byte) (int, error) {
	if len(data) > b.limit-b.Len() {
		return 0, errors.New("Assess multipart body exceeds the 64 MiB limit, including its manifest and framing")
	}
	return b.Buffer.Write(data)
}

func encodeMultipart(m manifest, parts [][]byte, limit int) (Payload, error) {
	if len(m.Evidence) != len(parts) {
		return Payload{}, errors.New("evidence metadata and parts do not match")
	}
	data, err := json.Marshal(m)
	if err != nil {
		return Payload{}, err
	}
	if len(data) > maxManifestBytes {
		return Payload{}, errors.New("source inventory exceeds the 16 MiB Assess manifest limit")
	}
	body := &boundedBuffer{limit: limit}
	writer := multipart.NewWriter(body)
	writePart := func(name, contentType string, data []byte) error {
		part, err := writer.CreatePart(textproto.MIMEHeader{
			"Content-Disposition": {fmt.Sprintf(`form-data; name="%s"`, name)},
			"Content-Type":        {contentType},
		})
		if err != nil {
			return err
		}
		_, err = part.Write(data)
		return err
	}
	if err := writePart("manifest", "application/json", data); err != nil {
		return Payload{}, err
	}
	for i, entry := range m.Evidence {
		//nolint:gosec // evidence and parts lengths are checked before the loop
		if err := writePart(entry.Part, "application/octet-stream", parts[i]); err != nil {
			return Payload{}, err
		}
	}
	if err := writer.Close(); err != nil {
		return Payload{}, err
	}
	return Payload{Body: body.Bytes(), ContentType: writer.FormDataContentType()}, nil
}
