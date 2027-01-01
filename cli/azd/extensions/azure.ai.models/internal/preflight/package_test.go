// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package preflight

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestBuildPayloadSelectsShardsAndPreparedTokenizer(t *testing.T) {
	dir := t.TempDir()
	index := []byte(`{"weight_map":{"a":"shards/customer.safetensors","b":"missing.safetensors"}}`)
	header := `{"a":{"dtype":"U8","shape":[11],"data_offsets":[0,11]}}`
	weights := []byte("TENSOR-DATA")
	included := binary.LittleEndian.AppendUint64(nil, uint64(len(header)))
	included = append(included, header...)
	writeFixture(t, dir, configName, []byte(`{"model_type":"llama"}`))
	writeFixture(t, dir, indexName, index)
	writeFixture(t, dir, "shards/customer.safetensors", append(bytes.Clone(included), weights...))
	writeFixture(t, dir, "shards/unused.safetensors", []byte("must not be read"))
	writeFixture(t, dir, ".hidden", []byte("never send this"))
	writeFixture(t, dir, "spiece.model", []byte{0x01, 0x00, 0xff})
	writeFixture(t, dir, "tokenizer.json", []byte("never send this either"))
	p, err := OpenPackage(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if got := p.AvailableTokenizerFiles(); !reflect.DeepEqual(got, []string{"spiece.model", "tokenizer.json"}) {
		t.Fatalf("available tokenizer files = %v", got)
	}
	resolved := "azureml://registries/azureml/models/base/versions/2"
	payload, err := p.BuildPayload(t.Context(), PrepareResponse{
		ResolvedBase: resolved,
		TokenizerEvidence: []EvidenceInstruction{
			{Path: "spiece.model", Capture: fullCapture},
			{Path: "tokenizer_config.json", Capture: fullCapture}, // missing is not an extraction error
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	m, parts := decodePayload(t, payload)
	if payload.ShardCount != 1 || m.ResolvedBase != resolved || len(m.Inventory) != 7 || len(m.Evidence) != 4 {
		t.Fatalf("unexpected payload summary: %d shards, %+v", payload.ShardCount, m)
	}
	for _, file := range m.Inventory {
		if file.Path == "shards/customer.safetensors" && file.SizeBytes != int64(len(included)+len(weights)) {
			t.Fatalf("inventory reports evidence size instead of full file size: %+v", file)
		}
	}
	for _, evidence := range m.Evidence {
		got := parts[evidence.Part]
		switch evidence.Path {
		case "shards/customer.safetensors":
			if evidence.Capture != headerCapture || !bytes.Equal(included, got) {
				t.Fatal("shard evidence is not exactly the length prefix and original header")
			}
		case "spiece.model":
			if evidence.Capture != fullCapture || !bytes.Equal(got, []byte{0x01, 0x00, 0xff}) {
				t.Fatal("binary tokenizer bytes were not preserved")
			}
		case indexName:
			if evidence.Capture != fullCapture || !bytes.Equal(got, index) {
				t.Fatal("original checkpoint index was not preserved")
			}
		case configName:
			if evidence.Capture != fullCapture || string(got) != `{"model_type":"llama"}` {
				t.Fatal("original config was not preserved")
			}
		default:
			t.Fatalf("unexpected evidence for %q", evidence.Path)
		}
	}
	if bytes.Contains(payload.Body, weights) {
		t.Fatal("tensor bytes are in the multipart body")
	}
}

func TestBuildPayloadRejectsChangedSourcesAndUnexpectedTokenizerInstructions(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, dir, configName, []byte("{}"))
	p, err := OpenPackage(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	_, err = p.BuildPayload(t.Context(), PrepareResponse{
		TokenizerEvidence: []EvidenceInstruction{{Path: "../outside", Capture: fullCapture}},
	})
	if err == nil || !strings.Contains(err.Error(), "invalid tokenizer evidence instruction") {
		t.Fatalf("unexpected error: %v", err)
	}
	writeFixture(t, dir, configName, []byte(`{"changed":true}`))
	if _, err := p.BuildPayload(t.Context(), PrepareResponse{}); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("expected changed-file error, got %v", err)
	}
}

func TestOpenPackageRejectsSymbolicLinkTraversal(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	link := filepath.Join(root, "linked")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	for _, path := range []string{root, link} {
		if p, err := OpenPackage(t.Context(), path); err == nil {
			_ = p.Close() //nolint:gosec // best-effort cleanup in a rejection test
			t.Fatalf("accepted source %q with a symlink", path)
		}
	}
}

func TestOpenPackageAcceptsSymbolicLinkAncestor(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, dir, "model/config.json", []byte("{}"))
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, link); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	source := filepath.Join(link, "model")
	p, err := OpenPackage(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if p.FileCount() != 1 {
		t.Fatalf("want one file, got %d", p.FileCount())
	}
	payload, err := p.BuildPayload(t.Context(), PrepareResponse{})
	if err != nil {
		t.Fatal(err)
	}
	_, parts := decodePayload(t, payload)
	if string(parts["file0"]) != "{}" {
		t.Fatalf("unexpected config evidence: %q", parts["file0"])
	}
	if _, err := p.PayloadDestination(filepath.Join(source, "evidence")); err == nil {
		t.Fatal("accepted save path inside the aliased source")
	}
}

func TestEncodeMultipartRejectsMismatchedEvidenceParts(t *testing.T) {
	_, err := encodeMultipart(manifest{
		Evidence: []evidenceItem{{Part: "file0"}},
	}, nil, maxRequestBytes)
	if err == nil {
		t.Fatal("accepted evidence metadata without a matching part")
	}
}

func TestReadSafeTensorsHeaderRejectsUnsafeLengthsAndStructures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		length uint64
		header string
	}{
		{name: "invalid length", length: ^uint64(0)},
		{name: "truncated JSON", header: `{"a":`},
		{name: "overclaimed prefix includes tensor bytes", header: `{"a":{"dtype":"U8","shape":[2],"data_offsets":[0,2]}}AA`},
		{name: "invalid tensor offsets", header: `{"a":{"dtype":"U8","shape":[2],"data_offsets":[1,99]}}`},
		{name: "duplicate data offsets", header: `{"a":{"dtype":"U8","shape":[],"data_offsets":[0,2],"data_offsets":[0,2]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.length == 0 {
				tc.length = uint64(len(tc.header))
			}
			data := append(binary.LittleEndian.AppendUint64(nil, tc.length), tc.header+"AA"...)
			if _, err := readSafeTensorsHeader(bytes.NewReader(data), int64(len(data)), 4096); err == nil {
				t.Fatal("unsafe evidence accepted")
			}
		})
	}
}

func TestValidateSafeTensorsHeaderChecksTensorSize(t *testing.T) {
	for _, tc := range []struct {
		name        string
		header      string
		tensorBytes int64
		valid       bool
	}{
		{"wrong span", `{"a":{"dtype":"U8","shape":[8],"data_offsets":[0,4]}}`, 4, false},
		{"unknown dtype", `{"a":{"dtype":"unknown","shape":[1],"data_offsets":[0,1]}}`, 1, false},
		{"overflow", `{"a":{"dtype":"U8","shape":[1152921504606846976,2],"data_offsets":[0,0]}}`, 0, false},
		{"scalar", `{"a":{"dtype":"F32","shape":[],"data_offsets":[0,4]}}`, 4, true},
		{"empty tensor", `{"a":{"dtype":"F32","shape":[9223372036854775807,0],"data_offsets":[0,0]}}`, 0, true},
		{"packed tensor", `{"a":{"dtype":"F6_E2M3","shape":[4],"data_offsets":[0,3]}}`, 3, true},
		{"partial byte", `{"a":{"dtype":"F4","shape":[3],"data_offsets":[0,2]}}`, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateSafeTensorsHeader([]byte(tc.header), tc.tensorBytes); (err == nil) != tc.valid {
				t.Fatalf("expected valid=%t, got %v", tc.valid, err)
			}
		})
	}
}

func TestMultipartLimitIncludesFraming(t *testing.T) {
	m := manifest{Inventory: []inventoryItem{}, Evidence: []evidenceItem{{Part: "file0"}}}
	empty, err := encodeMultipart(m, [][]byte{nil}, maxRequestBytes)
	if err != nil {
		t.Fatal(err)
	}
	capacity := maxRequestBytes - len(empty.Body)
	data := make([]byte, capacity+1)
	atLimit, err := encodeMultipart(m, [][]byte{data[:capacity]}, maxRequestBytes)
	if err != nil || len(atLimit.Body) != maxRequestBytes {
		t.Fatalf("body at the 64 MiB cap rejected or had wrong size: %d bytes (%v)", len(atLimit.Body), err)
	}
	if _, err := encodeMultipart(m, [][]byte{data}, maxRequestBytes); err == nil {
		t.Fatal("body above the cap accepted")
	}
}

func TestSavePayloadRejectsInsideSourceAndDoesNotOverwrite(t *testing.T) {
	parent := t.TempDir()
	source := filepath.Join(parent, "model")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	p, err := OpenPackage(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if _, err := p.PayloadDestination(filepath.Join(source, "evidence")); err == nil {
		t.Fatal("accepted save path inside source")
	}
	file := filepath.Join(parent, "evidence")
	want := []byte("the body only")
	if err := p.SavePayload(file, want); err != nil {
		t.Fatal(err)
	}
	if err := p.SavePayload(file, []byte("overwrite")); err == nil {
		t.Fatal("overwrote payload dump")
	}
	//nolint:gosec // file is created in the test's temporary directory
	if got, err := os.ReadFile(file); err != nil || !bytes.Equal(want, got) {
		t.Fatalf("unexpected payload dump: %q, %v", got, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(file)
		if err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Fatal("payload dump is accessible to other users")
		}
	}
}

func writeFixture(t *testing.T, root, name string, data []byte) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func decodePayload(t *testing.T, payload Payload) (manifest, map[string][]byte) {
	t.Helper()
	_, params, err := mime.ParseMediaType(payload.ContentType)
	if err != nil {
		t.Fatal(err)
	}
	reader := multipart.NewReader(bytes.NewReader(payload.Body), params["boundary"])
	first, err := reader.NextPart()
	if err != nil || first.FormName() != "manifest" || first.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("missing JSON manifest as first part: %v", err)
	}
	var m manifest
	if err := json.NewDecoder(first).Decode(&m); err != nil {
		t.Fatal(err)
	}
	parts := make(map[string][]byte)
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(part)
		if err != nil {
			t.Fatal(err)
		}
		parts[part.FormName()] = data
	}
	return m, parts
}
