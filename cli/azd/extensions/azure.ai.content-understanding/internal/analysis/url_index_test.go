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
	normalized, err := describeURL("https://EXAMPLE.COM:443/invoice.pdf?id=A")
	require.NoError(t, err)
	assert.Equal(t, "example_com_invoice.pdf", first.basename)
	assert.Equal(t, "example.com/invoice.pdf", first.label)
	assert.Equal(t, first, same)
	assert.Equal(t, first.identity, normalized.identity)
	assert.Equal(t, first.basename, normalized.basename)
	assert.NotEqual(t, first.identity, second.identity)
	differentPath, err := describeURL("https://example.com/other.pdf?id=A")
	require.NoError(t, err)
	differentPort, err := describeURL("https://example.com:8443/invoice.pdf?id=A")
	require.NoError(t, err)
	assert.NotEqual(t, first.identity, differentPath.identity)
	assert.NotEqual(t, first.identity, differentPort.identity)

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

func TestGenericURLIdentityNormalizationReusesIndexEntry(t *testing.T) {
	dir := testutil.TempDir(t)
	index := newURLIndex(dir, testutil.TempDir(t))
	first, err := describeURL("https://EXAMPLE.com:443/invoice.pdf?version=1")
	require.NoError(t, err)
	second, err := describeURL("https://example.COM/invoice.pdf?version=1")
	require.NoError(t, err)
	scope := "dir:" + pathKey(dir)

	one, err := index.claim(t.Context(), first, scope, urlEntry{
		Path: filepath.Join(dir, first.basename) + resultJSONSuffix, Name: first.basename,
	}, true)
	require.NoError(t, err)
	two, err := index.claim(t.Context(), second, scope, urlEntry{
		Path: filepath.Join(dir, second.basename) + resultJSONSuffix, Name: second.basename,
	}, true)
	require.NoError(t, err)
	assert.Equal(t, one.id, two.id)
	assert.Equal(t, one.entry, two.entry)
}

func TestURLDestinationNormalizationAgreesAtPlanAndReservation(t *testing.T) {
	dir := testutil.TempDir(t)
	index := newURLIndex(dir, testutil.TempDir(t))
	first, err := describeURL("https://example.com/first.pdf")
	require.NoError(t, err)
	second, err := describeURL("https://example.com/second.pdf")
	require.NoError(t, err)
	one, two := filepath.Join(dir, "café.json"), filepath.Join(dir, "cafe\u0301.json")
	r, err := index.claim(t.Context(), first, "file:"+pathKey(one), fixedURLEntry(first, "", one), false)
	require.NoError(t, err)
	require.Equal(t, one, r.entry.Path)
	before, err := localio.Read(index.path)
	require.NoError(t, err)
	state, key, err := index.load()
	require.NoError(t, err)

	scope := "file:" + pathKey(two)
	planned, planErr := chooseURLEntry(
		t.Context(), state.Entries, urlEntryID(key, second, scope), second, "", two, nil,
	)
	assert.Equal(t, two, planned.Path)
	reserved, reserveErr := index.claim(t.Context(), second, scope, fixedURLEntry(second, "", two), false)
	if localio.DirectoryNameSemantics(dir).NormalizationDistinct {
		require.NoError(t, planErr)
		require.NoError(t, reserveErr)
		assert.Equal(t, two, reserved.entry.Path, "the validator must not rewrite exact destinations")
	} else {
		require.ErrorIs(t, planErr, errURLDestinationOccupied)
		require.ErrorContains(t, reserveErr, "reserved by another URL")
		after, err := localio.Read(index.path)
		require.NoError(t, err)
		assert.Equal(t, before, after)
	}
	assert.NoFileExists(t, one)
	assert.NoFileExists(t, two)
}

func TestChooseURLEntryKeepsSelectedPathsAndExactOutputName(t *testing.T) {
	workDir := testutil.TempDir(t)
	source, err := describeURL("https://example.com/invoice.pdf")
	require.NoError(t, err)
	dir := filepath.Join(workDir, "Results")
	exact := filepath.Join(dir, "Invoice.json")
	const id = "test entry"
	stored := urlEntry{Path: filepath.Join(dir, "invoice.json"), Name: "different"}
	_, err = chooseURLEntry(t.Context(), map[string]urlEntry{id: stored}, id, source, "", exact, nil)
	require.ErrorContains(t, err, "does not match the selected destination")

	stored.Path = exact
	selected, err := chooseURLEntry(t.Context(), map[string]urlEntry{id: stored}, id, source, "", exact, nil)
	require.NoError(t, err)
	assert.Equal(t, urlEntry{Path: exact, Name: "example_com_invoice.pdf"}, selected)

	stored = urlEntry{Path: filepath.Join(workDir, "results", "example_com_invoice.pdf.result.json"),
		Name: "example_com_invoice.pdf"}
	_, err = chooseURLEntry(t.Context(), map[string]urlEntry{id: stored}, id, source, dir, "", nil)
	require.ErrorContains(t, err, "does not match the selected destination")
}

func TestChooseURLEntryRejectsDistinctHardLink(t *testing.T) {
	dir := testutil.TempDir(t)
	source, err := describeURL("https://example.com/invoice.pdf")
	require.NoError(t, err)
	storedPath := filepath.Join(dir, "stored.json")
	selectedPath := filepath.Join(dir, "alias.json")
	require.NoError(t, os.WriteFile(storedPath, []byte("saved result"), 0o600))
	if err := os.Link(storedPath, selectedPath); err != nil {
		t.Skipf("hard links are unavailable: %v", err)
	}

	const id = "test entry"
	stored := urlEntry{Path: storedPath, Name: "stored"}
	_, err = chooseURLEntry(t.Context(), map[string]urlEntry{id: stored}, id, source, "", selectedPath, nil)
	require.ErrorContains(t, err, "does not match the selected destination",
		"a distinct hard link is another directory entry, not a spelling of the indexed one")
}

func TestChooseURLEntryRejectsDistinctCaseSensitiveFiles(t *testing.T) {
	dir := testutil.TempDir(t)
	storedPath := filepath.Join(dir, "invoice.json")
	selectedPath := filepath.Join(dir, "INVOICE.json")
	require.NoError(t, os.WriteFile(storedPath, []byte("first result"), 0o600))
	require.NoError(t, os.WriteFile(selectedPath, []byte("other result"), 0o600))
	storedInfo, err := os.Stat(storedPath)
	require.NoError(t, err)
	selectedInfo, err := os.Stat(selectedPath)
	require.NoError(t, err)
	if os.SameFile(storedInfo, selectedInfo) {
		t.Skip("the filesystem does not distinguish case-only file names")
	}

	source, err := describeURL("https://example.com/invoice.pdf")
	require.NoError(t, err)
	const id = "test entry"
	_, err = chooseURLEntry(
		t.Context(), map[string]urlEntry{id: {Path: storedPath, Name: "stored"}},
		id, source, "", selectedPath, nil,
	)
	require.ErrorContains(t, err, "does not match the selected destination")
}

func TestChooseURLEntryFailsOnUninspectableIndexedPath(t *testing.T) {
	root := testutil.TempDir(t)
	unreadable := filepath.Join(root, "unreadable")
	candidateDir := filepath.Join(root, "results")
	require.NoError(t, os.MkdirAll(unreadable, 0o700))
	require.NoError(t, os.MkdirAll(candidateDir, 0o700))
	oldPath := filepath.Join(unreadable, "prior.json")
	source, err := describeURL("https://example.com/invoice.pdf")
	require.NoError(t, err)

	stat := func(path string) (os.FileInfo, error) {
		if filepath.Clean(path) == oldPath || filepath.Clean(path) == unreadable {
			return nil, fs.ErrPermission
		}
		return os.Stat(path)
	}
	_, err = chooseURLEntryWithStat(
		t.Context(), map[string]urlEntry{"other": {Path: oldPath, Name: "prior"}},
		"current", source, candidateDir, "", nil, stat,
	)
	var check *destinationCheckError
	require.ErrorAs(t, err, &check)
	assert.Equal(t, unreadable, check.path)
	assert.Equal(t, "save-result-json", check.stage)
}

func TestChooseURLEntryHonorsCancellationDuringAllocation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dir := testutil.TempDir(t)
	source, err := describeURL("https://example.com/invoice.pdf")
	require.NoError(t, err)

	_, err = chooseURLEntry(ctx, nil, "current", source, dir, "", nil)
	require.ErrorIs(t, err, context.Canceled)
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
	var claimed []string
	scope := "dir:" + pathKey(dir)
	idA := urlEntryID(key, a, scope)
	one, err := chooseURLEntry(t.Context(), entries, idA, a, dir, "", claimed)
	require.NoError(t, err)
	assert.Equal(t, "example_com_invoice_1.pdf", one.Name)
	entries[idA] = one
	claimed = append(claimed, one.Path)
	idB := urlEntryID(key, b, scope)
	two, err := chooseURLEntry(t.Context(), entries, idB, b, dir, "", claimed)
	require.NoError(t, err)
	assert.Equal(t, "example_com_invoice_2.pdf", two.Name)
	entries[idB] = two
	again, err := chooseURLEntry(t.Context(), entries, idB, b, dir, "", claimed)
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
			want: "URL index key is missing while the index still exists; restore the matching index and key " +
				"from backups for the original working directory, or use a new working directory",
		},
		{
			name: "missing index",
			edit: func(t *testing.T, index urlIndex) {
				require.NoError(t, os.Remove(index.path))
			},
			want: "URL index is missing while its private key still exists; restore the matching index and key " +
				"from backups for the original working directory, or use a new working directory",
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
				require.NoError(t, os.Chmod(index.path, 0o644)) // #nosec G302 -- Test rejects non-private index files.
			},
			want: "private permissions",
		},
		{
			name: "unprivate key",
			edit: func(t *testing.T, index urlIndex) {
				if runtime.GOOS == "windows" {
					t.Skip("POSIX permission bits are not enforced on Windows")
				}
				require.NoError(t, os.Chmod(index.keyPath, 0o644)) // #nosec G302 -- Test rejects non-private key files.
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

	firstResult := []byte(`{"status":"Succeeded","result":{"analyzerId":"prebuilt-invoice",` +
		`"apiVersion":"2025-11-01","contents":[],"id":"A"}}`)
	secondResult := []byte(`{"status":"Succeeded","result":{"analyzerId":"prebuilt-invoice",` +
		`"apiVersion":"2025-11-01","contents":[],"id":"B"}}`)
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
	_, _, err = reuseSavedResult(ctx, first.entry.Path, Input{}, "prebuilt-invoice", "2025-11-01", &second, false, false)
	require.ErrorContains(t, err, "does not match the indexed result")
	_, err = (urlEntry{}).verifyResult(saved)
	require.Error(t, err)

	// Simulate publication success followed by an interrupted index completion.
	require.NoError(t, localio.Write(second.entry.Path, secondResult, true))
	_, _, err = reuseSavedResult(ctx, second.entry.Path, Input{}, "wrong-analyzer", "2025-11-01", &second, false, false)
	require.ErrorContains(t, err, "different analyzer")
	state, _, err = secondIndex.load()
	require.NoError(t, err)
	assert.Equal(t, pending, state.Entries[second.id])
	loaded, _, err := reuseSavedResult(
		ctx, second.entry.Path, Input{}, "prebuilt-invoice", "2025-11-01", &second, false, false,
	)
	require.NoError(t, err)
	raw, ok := loaded.(json.RawMessage)
	require.True(t, ok)
	assert.Equal(t, secondResult, []byte(raw))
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
	key, err := index.entryKey(ctx, false)
	require.NoError(t, err)
	require.NotEmpty(t, key)
	lock, err := index.lockEntry(ctx, key, source, dir)
	require.NoError(t, err)
	first := lock
	t.Cleanup(func() { _ = first.Close() })
	wait, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	_, err = index.lockEntry(wait, key, source, dir)
	require.True(t, errors.Is(err, context.DeadlineExceeded), "got %v", err)
	require.NoError(t, lock.Close())
	lock, err = index.lockEntry(ctx, key, source, dir)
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

func TestURLIndexStrictReuseWaitsBeforeFirstFileIsPublished(t *testing.T) {
	ctx := t.Context()
	index := newURLIndex(testutil.TempDir(t), testutil.TempDir(t))
	lock, err := localio.Lock(ctx, index.path+".lock")
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Close() })

	type loadResult struct {
		key []byte
		err error
	}
	loaded := make(chan loadResult, 1)
	go func() {
		_, key, err := index.loadForReuseOnly(ctx)
		loaded <- loadResult{key: key, err: err}
	}()
	select {
	case result := <-loaded:
		require.FailNow(t, "strict reuse returned before initialization completed", "%v", result.err)
	case <-time.After(75 * time.Millisecond):
	}

	key := make([]byte, sha256.Size)
	key[0] = 1
	body, err := json.Marshal(urlIndexState{
		Schema: urlIndexSchema, KeyID: resultDigest(key), Entries: map[string]urlEntry{},
	})
	require.NoError(t, err)
	require.NoError(t, localio.Write(index.keyPath, []byte(hex.EncodeToString(key)), false))
	require.NoError(t, localio.Write(index.path, body, false))
	require.NoError(t, lock.Close())
	select {
	case result := <-loaded:
		require.NoError(t, result.err)
		assert.Equal(t, key, result.key)
	case <-time.After(time.Second):
		t.Fatal("strict reuse did not continue after initialization completed")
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
	remote := remoteTarget{
		index: index, source: source, scope: scope, exact: filepath.Join(workDir, "input.pdf") + resultJSONSuffix,
	}

	for _, test := range []struct {
		name string
		read func() error
	}{
		{
			name: "entry key for reuse",
			read: func() error {
				_, err := index.entryKey(ctx, false)
				return err
			},
		},
		{
			name: "entry key for analysis",
			read: func() error {
				_, err := index.entryKey(ctx, true)
				return err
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
		Existing: "error", LLMInput: true,
		DryRun: true,
	})
	require.NoError(t, err)
	assert.NoDirExists(t, filepath.Join(workDir, urlResultDirectory))
}
