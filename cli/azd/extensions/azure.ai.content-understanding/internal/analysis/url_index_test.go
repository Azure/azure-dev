// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package analysis

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"azure.ai.content-understanding/internal/localio"
	"azure.ai.content-understanding/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestURLNamingAndIdentity(t *testing.T) {
	first, err := describeURL("https://example.com/invoice.pdf?id=A#unused")
	require.NoError(t, err)
	second, err := describeURL("https://example.com/invoice.pdf?id=B")
	require.NoError(t, err)
	same, err := describeURL("https://example.com/invoice.pdf?id=A#other")
	require.NoError(t, err)
	assert.Equal(t, "example_com_invoice.pdf", first.basename)
	assert.Equal(t, "example.com/invoice.pdf", first.label)
	assert.Equal(t, first, same)
	assert.NotEqual(t, first.identity, second.identity)

	const blob = "https://contosostorage.blob.core.windows.net/invoices/2026/december/invoice-001.pdf"
	initial, err := describeURL(blob + "?sv=2024-11-04&sig=first")
	require.NoError(t, err)
	rotated, err := describeURL(blob + "?sig=second&sv=2024-11-04")
	require.NoError(t, err)
	assert.Equal(t, initial, rotated)
	assert.Equal(t, filepath.Join("contosostorage", "invoices", "2026", "december", "invoice-001.pdf"),
		initial.blobPath)
	version, err := describeURL(blob + "?versionid=2026-12-10T09:00:00.0000000Z&sig=second")
	require.NoError(t, err)
	snapshot, err := describeURL(blob + "?snapshot=2026-12-10T09:00:00.0000000Z")
	require.NoError(t, err)
	assert.Contains(t, version.blobPath, "@v-2026-12-10T09-00-00.0000000Z")
	assert.Contains(t, snapshot.blobPath, "@s-2026-12-10T09-00-00.0000000Z")
	assert.NotEqual(t, version.identity, snapshot.identity)
	for _, query := range []string{"?id=other", "?snapshot=invalid", "?sig=one&sig=two"} {
		fallback, err := describeURL(blob + query)
		require.NoError(t, err)
		assert.Empty(t, fallback.blobPath)
	}
}

func TestChooseURLEntryMatchesCaseFoldedStoredPaths(t *testing.T) {
	workDir := testutil.TempDir(t)
	source, err := describeURL("https://example.com/invoice.pdf")
	require.NoError(t, err)
	key := []byte("test URL index key")

	for _, test := range []struct {
		name      string
		directory string
		exact     string
	}{
		{
			name:      "exact destination",
			directory: filepath.Join(workDir, "Results"),
			exact:     filepath.Join(workDir, "Results", "Invoice.json"),
		},
		{
			name:      "generated destination",
			directory: filepath.Join(workDir, "Results"),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			name := source.basename
			path := test.exact
			if path == "" {
				path = filepath.Join(test.directory, name) + resultJSONSuffix
			}
			entry := urlEntry{Path: strings.ToLower(path), Name: name}
			scope := "dir:" + pathKey(test.directory, workDir)
			if test.exact != "" {
				scope = "file:" + pathKey(test.exact, workDir)
			}
			id := urlEntryID(key, source, scope)
			selected, err := chooseURLEntry(map[string]urlEntry{id: entry}, id, source, test.directory,
				test.exact, nil)
			require.NoError(t, err)
			assert.Equal(t, entry, selected)
		})
	}
}

func TestURLIndexAllocatesStablePrivateMappings(t *testing.T) {
	workDir := testutil.TempDir(t)
	dir := filepath.Join(workDir, urlResultDirectory)
	index := newURLIndex(workDir, testutil.TempDir(t))
	a, err := describeURL("https://example.com/invoice.pdf?sig=private-A")
	require.NoError(t, err)
	b, err := describeURL("https://example.com/invoice.pdf?sig=private-B")
	require.NoError(t, err)
	occupied := filepath.Join(dir, a.basename+resultJSONSuffix)
	require.NoError(t, localio.Write(occupied, []byte("unindexed"), false))
	key := []byte("test URL index key")
	entries := map[string]urlEntry{}
	claimed := map[string]bool{}
	scope := "dir:" + pathKey(dir, workDir)
	idA := urlEntryID(key, a, scope)
	one, err := chooseURLEntry(entries, idA, a, dir, "", claimed)
	require.NoError(t, err)
	assert.Equal(t, "example_com_invoice_1.pdf", one.Name)
	entries[idA] = one
	claimed[pathKey(one.Path, dir)] = true
	idB := urlEntryID(key, b, scope)
	two, err := chooseURLEntry(entries, idB, b, dir, "", claimed)
	require.NoError(t, err)
	assert.Equal(t, "example_com_invoice_2.pdf", two.Name)
	entries[idB] = two
	again, err := chooseURLEntry(entries, idB, b, dir, "", claimed)
	require.NoError(t, err)
	assert.Equal(t, two, again)

	first, err := index.claim(t.Context(), a, scope, one, true)
	require.NoError(t, err)
	second, err := index.claim(t.Context(), b, scope, two, true)
	require.NoError(t, err)
	repeated, err := index.claim(t.Context(), b, scope, two, true)
	require.NoError(t, err)
	assert.Equal(t, first.entry, one)
	assert.Equal(t, second.entry, two)
	assert.Equal(t, second, repeated)
	body, err := localio.Read(index.path)
	require.NoError(t, err)
	assert.NotContains(t, string(body), "private-")
	assert.NotContains(t, string(body), "https://")
}

func TestURLIndexRejectsIncompleteCorruptAndUnprivateState(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*testing.T, urlIndex)
		want string
	}{
		{
			name: "missing key",
			edit: func(t *testing.T, index urlIndex) {
				require.NoError(t, os.Remove(index.keyPath))
			},
			want: "URL index and key must both be accessible",
		},
		{
			name: "missing index",
			edit: func(t *testing.T, index urlIndex) {
				require.NoError(t, os.Remove(index.path))
			},
			want: "URL index and key must both be accessible",
		},
		{
			name: "corrupt index",
			edit: func(t *testing.T, index urlIndex) {
				require.NoError(t, localio.Write(index.path, []byte("{"), true))
			},
			want: "invalid URL index",
		},
		{
			name: "invalid key",
			edit: func(t *testing.T, index urlIndex) {
				require.NoError(t, localio.Write(index.keyPath, []byte("invalid"), true))
			},
			want: "invalid URL index key",
		},
		{
			name: "unprivate index",
			edit: func(t *testing.T, index urlIndex) {
				if runtime.GOOS == "windows" {
					t.Skip("POSIX permission bits are not enforced on Windows")
				}
				require.NoError(t, os.Chmod(index.path, 0o644))
			},
			want: "private permissions",
		},
		{
			name: "unprivate key",
			edit: func(t *testing.T, index urlIndex) {
				if runtime.GOOS == "windows" {
					t.Skip("POSIX permission bits are not enforced on Windows")
				}
				require.NoError(t, os.Chmod(index.keyPath, 0o644))
			},
			want: "private permissions",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			index := newURLIndex(testutil.TempDir(t), testutil.TempDir(t))
			key := make([]byte, sha256.Size)
			key[0] = 1
			state := urlIndexState{
				Schema: urlIndexSchema, KeyID: resultDigest(key), Entries: map[string]urlEntry{},
			}
			body, err := json.Marshal(state)
			require.NoError(t, err)
			require.NoError(t, localio.Write(index.keyPath, []byte(hex.EncodeToString(key)), false))
			require.NoError(t, localio.Write(index.path, body, false))

			test.edit(t, index)
			_, _, err = index.load()
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestURLPendingRecoveryRequiresExpectedResult(t *testing.T) {
	ctx := t.Context()
	firstIndex := newURLIndex(testutil.TempDir(t), testutil.TempDir(t))
	secondIndex := newURLIndex(testutil.TempDir(t), testutil.TempDir(t))
	dir := testutil.TempDir(t)
	a, err := describeURL("https://example.com/invoice.pdf?id=A")
	require.NoError(t, err)
	b, err := describeURL("https://example.com/invoice.pdf?id=B")
	require.NoError(t, err)
	first, err := firstIndex.claim(ctx, a, "test-scope", urlEntry{
		Path: filepath.Join(dir, a.basename) + resultJSONSuffix, Name: a.basename,
	}, false)
	require.NoError(t, err)
	second, err := secondIndex.claim(ctx, b, "test-scope", urlEntry{
		Path: filepath.Join(dir, b.basename) + resultJSONSuffix, Name: b.basename,
	}, false)
	require.NoError(t, err)
	require.Equal(t, first.entry.Path, second.entry.Path)

	firstResult := []byte(`{"result":{"analyzerId":"prebuilt-invoice","contents":[],"id":"A"}}`)
	secondResult := []byte(`{"result":{"analyzerId":"prebuilt-invoice","contents":[],"id":"B"}}`)
	_, err = first.publishResult(ctx, firstResult, false)
	require.NoError(t, err)
	_, err = second.publishResult(ctx, secondResult, false)
	require.ErrorIs(t, err, fs.ErrExist)

	saved, err := localio.Read(first.entry.Path)
	require.NoError(t, err)
	assert.Equal(t, firstResult, saved)
	state, _, err := secondIndex.load()
	require.NoError(t, err)
	pending := state.Entries[second.id]
	_, err = readSavedResult(ctx, first.entry.Path, Input{}, "prebuilt-invoice", &second)
	require.ErrorContains(t, err, "does not match the indexed result")
	_, err = (urlEntry{}).verifyResult(saved)
	require.Error(t, err)

	// Simulate publication success followed by an interrupted index completion.
	require.NoError(t, localio.Write(second.entry.Path, secondResult, true))
	_, err = readSavedResult(ctx, second.entry.Path, Input{}, "wrong-analyzer", &second)
	require.ErrorContains(t, err, "different analyzer")
	state, _, err = secondIndex.load()
	require.NoError(t, err)
	assert.Equal(t, pending, state.Entries[second.id])
	loaded, err := readSavedResult(ctx, second.entry.Path, Input{}, "prebuilt-invoice", &second)
	require.NoError(t, err)
	assert.Equal(t, secondResult, []byte(loaded.raw))
	state, _, err = secondIndex.load()
	require.NoError(t, err)
	assert.Empty(t, state.Entries[second.id].Expected)
	assert.Equal(t, resultDigest(secondResult), state.Entries[second.id].Digest)
}

func TestURLIndexEntryLockWaitsAndCancels(t *testing.T) {
	ctx := t.Context()
	dir := testutil.TempDir(t)
	index := newURLIndex(dir, testutil.TempDir(t))
	source, err := describeURL("https://example.com/input.pdf")
	require.NoError(t, err)
	_, err = index.claim(ctx, source, "test-scope", urlEntry{
		Path: filepath.Join(dir, source.basename) + resultJSONSuffix, Name: source.basename,
	}, false)
	require.NoError(t, err)
	lock, err := index.lockEntry(ctx, source, dir)
	require.NoError(t, err)
	first := lock
	t.Cleanup(func() { _ = first.Close() })
	wait, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	_, err = index.lockEntry(wait, source, dir)
	require.True(t, errors.Is(err, context.DeadlineExceeded), "got %v", err)
	require.NoError(t, lock.Close())
	lock, err = index.lockEntry(ctx, source, dir)
	require.NoError(t, err)
	require.NoError(t, lock.Close())
}

func TestURLIndexSerialAllocationRejectsIndexedAncestorPath(t *testing.T) {
	workDir := testutil.TempDir(t)
	index := newURLIndex(workDir, testutil.TempDir(t))
	directory := filepath.Join(workDir, urlResultDirectory)
	first, err := describeURL("https://example.com/first.pdf?id=A")
	require.NoError(t, err)
	second, err := describeURL("https://example.com/second.pdf?id=B")
	require.NoError(t, err)
	const scope = "test-scope"
	err = index.update(t.Context(), true, func(state *urlIndexState, key []byte) error {
		state.Entries[urlEntryID(key, first, scope)] = urlEntry{Path: directory, Name: "reserved"}
		return nil
	})
	require.NoError(t, err)

	_, err = index.claim(t.Context(), second, scope, urlEntry{
		Path: filepath.Join(directory, second.basename) + resultJSONSuffix,
		Name: second.basename,
	}, true)
	require.ErrorContains(t, err, "blocks URL result allocation")
	require.ErrorContains(t, err, "different result directory")
}

func TestURLIndexLoadWaitsForFirstInitialization(t *testing.T) {
	ctx := t.Context()
	index := newURLIndex(testutil.TempDir(t), testutil.TempDir(t))
	lock, err := localio.Lock(ctx, index.path+".lock")
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Close() })

	key := make([]byte, sha256.Size)
	key[0] = 1
	require.NoError(t, localio.Write(index.keyPath, []byte(hex.EncodeToString(key)), false))
	type loadResult struct {
		state urlIndexState
		key   []byte
		err   error
	}
	loaded := make(chan loadResult, 1)
	go func() {
		state, key, err := index.loadConsistent(ctx)
		loaded <- loadResult{state, key, err}
	}()

	select {
	case result := <-loaded:
		require.FailNow(t, "load returned before first initialization completed", "%v", result.err)
	case <-time.After(75 * time.Millisecond):
	}

	body, err := json.Marshal(urlIndexState{
		Schema: urlIndexSchema, KeyID: resultDigest(key), Entries: map[string]urlEntry{},
	})
	require.NoError(t, err)
	require.NoError(t, localio.Write(index.path, body, false))
	require.NoError(t, lock.Close())

	select {
	case result := <-loaded:
		require.NoError(t, result.err)
		assert.Equal(t, key, result.key)
		assert.Equal(t, urlIndexSchema, result.state.Schema)
	case <-time.After(time.Second):
		t.Fatal("load did not continue after first initialization completed")
	}
}

func TestURLIndexReadersWaitForAtomicUpdates(t *testing.T) {
	ctx := t.Context()
	workDir := testutil.TempDir(t)
	index := newURLIndex(workDir, testutil.TempDir(t))
	source, err := describeURL("https://example.com/input.pdf")
	require.NoError(t, err)
	const scope = "test-scope"
	_, err = index.claim(ctx, source, scope, urlEntry{
		Path: filepath.Join(workDir, "input.pdf") + resultJSONSuffix,
		Name: "input.pdf",
	}, false)
	require.NoError(t, err)
	remote := remoteTarget{index: index, source: source, scope: scope}

	for _, test := range []struct {
		name string
		read func() error
	}{
		{
			name: "entry lock",
			read: func() error {
				lock, err := index.lockEntry(ctx, source, scope)
				if err != nil {
					return err
				}
				return lock.Close()
			},
		},
		{
			name: "entry lookup",
			read: func() error {
				_, found, err := remote.lookupEntry(ctx)
				if err == nil && !found {
					return errors.New("expected URL index entry")
				}
				return err
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			indexLock, err := localio.Lock(ctx, index.path+".lock")
			require.NoError(t, err)
			t.Cleanup(func() { _ = indexLock.Close() })
			readDone := make(chan error, 1)
			go func() { readDone <- test.read() }()
			select {
			case err := <-readDone:
				require.FailNow(t, "index read returned during an atomic update", "%v", err)
			case <-time.After(50 * time.Millisecond):
			}
			require.NoError(t, indexLock.Close())
			select {
			case err := <-readDone:
				require.NoError(t, err)
			case <-time.After(time.Second):
				t.Fatal("index read did not continue after the update completed")
			}
		})
	}
}

func TestURLDryRunDoesNotCreateIndexLockFiles(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	inputs := []Input{{
		Reference: "https://example.com/invoice.pdf",
		URL:       "https://example.com/invoice.pdf",
		Relative:  "invoice.pdf",
	}}
	_, err := PlanResults(t.Context(), inputs, ResultOptions{
		OutputOptions: OutputOptions{Existing: "error", LLMInput: true},
		DryRun:        true,
	})
	require.NoError(t, err)
	assert.NoDirExists(t, filepath.Join(workDir, urlResultDirectory))
}
