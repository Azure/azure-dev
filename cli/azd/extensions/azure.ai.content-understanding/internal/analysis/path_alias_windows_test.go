// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package analysis

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/localio"
	"azure.ai.content-understanding/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func ntfsShortPath(t *testing.T, path string) string {
	t.Helper()
	long, err := windows.UTF16PtrFromString(path)
	require.NoError(t, err)
	const size uint32 = windows.MAX_LONG_PATH
	buffer := make([]uint16, size)
	n, err := windows.GetShortPathName(long, &buffer[0], size)
	require.NoError(t, err)
	short := windows.UTF16ToString(buffer[:n])
	if filepath.Base(short) == filepath.Base(path) {
		t.Skipf("the volume does not provide an 8.3 name for %q", path)
	}
	return short
}

// R1-01 on real NTFS: a reserved result name replaced by a directory blocks a
// result directory selected through that directory's 8.3 name.
func TestURLAllocationRejectsNTFSShortNameOfReservedDirectory(t *testing.T) {
	workDir := testutil.TempDir(t)
	index := newURLIndex(workDir, testutil.TempDir(t))
	first, err := describeURL("https://example.com/first.pdf")
	require.NoError(t, err)
	second, err := describeURL("https://example.com/second.pdf")
	require.NoError(t, err)
	reserved := filepath.Join(workDir, "D", "reserved-result.json")
	_, err = index.claim(t.Context(), first, "file:"+pathKey(reserved), fixedURLEntry(first, "", reserved), false)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(reserved, 0o700))
	alias := ntfsShortPath(t, reserved)
	t.Logf("reserved %s; selected through %s", reserved, alias)
	require.False(t, pathComponentsOverlap(reserved, alias, true, true, localio.DirectoryNameSemantics),
		"the selected spelling must be a real non-lexical alias")

	state, key, err := index.load()
	require.NoError(t, err)
	scope := "dir:" + pathKey(alias)
	_, err = chooseURLEntry(t.Context(), state.Entries, urlEntryID(key, second, scope), second, alias, "", nil)
	require.ErrorContains(t, err, "blocks URL result allocation")

	before, err := localio.Read(index.path)
	require.NoError(t, err)
	_, err = index.claim(t.Context(), second, scope,
		urlEntry{Path: filepath.Join(alias, "example_com_second.pdf.result.json"), Name: "example_com_second.pdf"},
		true)
	require.ErrorContains(t, err, "blocks URL result allocation")
	after, err := localio.Read(index.path)
	require.NoError(t, err)
	assert.Equal(t, before, after)
	entries, err := os.ReadDir(reserved)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing is written beneath the reservation")
}

// R1-03: an indexed invoice.json selected again as --output json --output-file
// INVOICE.json is one shared destination through planning and execution.
func TestSharedJSONOutputAcceptsIndexedCaseAlias(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	t.Setenv("APPDATA", filepath.Join(workDir, "config"))
	inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/invoice.pdf"}})
	require.NoError(t, err)
	saved := strings.Replace(terminal, `"result":{`, `"result":{"analyzerId":"prebuilt-invoice",`, 1)
	var calls atomic.Int32
	countingClient := func(*atomic.Int32) fakeAnalysisClient {
		return fakeAnalysisClient{analyze: func(
			context.Context, cuclient.AnalyzeRequest,
		) (cuclient.AnalyzeResponse, error) {
			calls.Add(1)
			return cuclient.AnalyzeResponse{JSON: json.RawMessage(saved)}, nil
		}}
	}

	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		Existing: "error", File: "invoice.json",
	})
	require.NoError(t, err)
	_, err = Execute(t.Context(), countingClient(&calls), plan, runOptions())
	require.NoError(t, err)
	require.Equal(t, int32(1), calls.Load())
	if _, err := os.Stat("INVOICE.json"); err != nil {
		t.Skipf("the test directory is case-sensitive: %v", err)
	}
	stored := filepath.Join(workDir, "invoice.json")
	before, err := os.Stat(stored)
	require.NoError(t, err)
	time.Sleep(20 * time.Millisecond)

	t.Run("reuse", func(t *testing.T) {
		plan, err := PlanResults(t.Context(), inputs, ResultOptions{
			Existing: "reuse", File: "INVOICE.json",
			ExplicitPolicy: true,
		})
		require.NoError(t, err)
		require.NoError(t, plan.targets[0].err)
		require.NoError(t, plan.CheckDestinations())
		preview, err := plan.PreviewResults(runOptions().Analyzer)
		require.NoError(t, err)
		assert.Equal(t, "reused", preview.Outputs[0].Status)

		calls.Store(0)
		execution, err := Execute(t.Context(), countingClient(&calls), plan, runOptions())
		require.NoError(t, err)
		assert.Zero(t, calls.Load())
		assert.Equal(t, "reused", execution.Records[0].Status)
		after, err := os.Stat(stored)
		require.NoError(t, err)
		assert.Equal(t, before.ModTime(), after.ModTime(), "reuse leaves the shared destination untouched")
	})
	t.Run("reanalyze", func(t *testing.T) {
		plan, err := PlanResults(t.Context(), inputs, ResultOptions{
			Existing: "reanalyze", File: "INVOICE.json",
		})
		require.NoError(t, err)
		require.NoError(t, plan.targets[0].err)
		require.NoError(t, plan.CheckDestinations())
		calls.Store(0)
		execution, err := Execute(t.Context(), countingClient(&calls), plan, runOptions())
		require.NoError(t, err)
		assert.Equal(t, int32(1), calls.Load())
		assert.Equal(t, "analyzed", execution.Records[0].Status)
		body, err := localio.Read(stored)
		require.NoError(t, err)
		assert.JSONEq(t, saved, string(body))
		names, err := os.ReadDir(workDir)
		require.NoError(t, err)
		var json []string
		for _, entry := range names {
			if filepath.Ext(entry.Name()) == ".json" {
				json = append(json, entry.Name())
			}
		}
		assert.Equal(t, []string{"invoice.json"}, json, "one destination, written once under the indexed name")
	})
}

// R1-03 guard: the 8.3 name of the indexed exact path is not matched for reuse;
// it is rejected as an occupied alias instead of being overwritten or adopted.
func TestURLReuseRejectsNTFSShortNameOfIndexedResult(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	t.Setenv("APPDATA", filepath.Join(workDir, "config"))
	inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/invoice.pdf"}})
	require.NoError(t, err)
	stored := filepath.Join(workDir, "SavedInvoiceResult.json")
	var calls atomic.Int32
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		Existing: "error", ResultFile: stored,
	})
	require.NoError(t, err)
	_, err = Execute(t.Context(), countingClient(&calls), plan, runOptions())
	require.NoError(t, err)
	before, err := localio.Read(stored)
	require.NoError(t, err)
	// Atomic publication can leave the file without a short name. Restore
	// the same bytes via a direct NTFS creation before looking up its alias.
	require.NoError(t, os.Remove(stored))
	require.NoError(t, os.WriteFile(stored, before, 0o600))
	short := ntfsShortPath(t, stored)

	calls.Store(0)
	plan, err = PlanResults(t.Context(), inputs, ResultOptions{
		Existing: "reuse", ResultFile: short, ExplicitPolicy: true,
	})
	require.NoError(t, err)
	require.ErrorIs(t, plan.targets[0].err, errURLDestinationOccupied)
	_, err = Execute(t.Context(), countingClient(&calls), plan, runOptions())
	require.ErrorContains(t, err, "choose a different destination or move the file")
	assert.NotContains(t, err.Error(), "--force")
	assert.Zero(t, calls.Load())
	after, err := localio.Read(stored)
	require.NoError(t, err)
	assert.Equal(t, before, after, "the indexed result is untouched")
}

// R1-03 guard: a result directory selected through its 8.3 name misses the
// index: -u reports no indexed result, and --force allocates a new numbered
// result beside the indexed one instead of overwriting it.
func TestURLResultDirectoryThroughNTFSShortNameMissesIndex(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	t.Setenv("APPDATA", filepath.Join(workDir, "config"))
	inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/invoice.pdf"}})
	require.NoError(t, err)
	resultDir := filepath.Join(workDir, "SavedResultsDirectory")
	require.NoError(t, os.Mkdir(resultDir, 0o700))
	short := ntfsShortPath(t, resultDir)
	stored := filepath.Join(resultDir, "example_com_invoice.pdf.result.json")
	var calls atomic.Int32
	run := func(dir, existing string) error {
		t.Helper()
		plan, err := PlanResults(t.Context(), inputs, ResultOptions{
			Existing: existing, ResultDirectory: dir, ExplicitPolicy: true,
		})
		require.NoError(t, err)
		if plan.targets[0].err != nil {
			return plan.targets[0].err
		}
		_, err = Execute(t.Context(), countingClient(&calls), plan, runOptions())
		return err
	}
	require.NoError(t, run(resultDir, "error"))
	before, err := localio.Read(stored)
	require.NoError(t, err)

	calls.Store(0)
	require.ErrorContains(t, run(short, "reuse"), "no indexed URL result")
	assert.Zero(t, calls.Load(), "the short spelling is not matched for reuse")

	require.NoError(t, run(short, "reanalyze"))
	assert.Equal(t, int32(1), calls.Load())
	assert.FileExists(t, filepath.Join(resultDir, "example_com_invoice_1.pdf.result.json"))
	after, err := localio.Read(stored)
	require.NoError(t, err)
	assert.Equal(t, before, after, "the indexed result is untouched")
}

// R1-03 guard: the 8.3 name of a distinct hard link is not the indexed entry.
func TestChooseURLEntryRejectsNTFSShortNameOfHardLink(t *testing.T) {
	dir := testutil.TempDir(t)
	source, err := describeURL("https://example.com/invoice.pdf")
	require.NoError(t, err)
	// NTFS gives a new hard link no 8.3 name: alias the original entry and
	// index the hard link added afterward.
	original := filepath.Join(dir, "original-result.json")
	require.NoError(t, os.WriteFile(original, []byte("saved"), 0o600))
	originalShort := ntfsShortPath(t, original)
	stored := filepath.Join(dir, "stored-result.json")
	require.NoError(t, os.Link(original, stored))
	const id = "test entry"

	entries := map[string]urlEntry{id: {Path: stored, Name: "stored"}}
	_, err = chooseURLEntry(t.Context(), entries, id, source, "", originalShort, nil)
	require.ErrorContains(t, err, "does not match the selected destination")

	entries = map[string]urlEntry{id: {Path: original, Name: "original"}}
	selected, err := chooseURLEntry(t.Context(), entries, id, source, "", originalShort, nil)
	require.NoError(t, err)
	assert.Equal(t, original, selected.Path, "the 8.3 name of the indexed entry keeps the indexed spelling")
}
