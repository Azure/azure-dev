// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build unix

package analysis

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"azure.ai.content-understanding/internal/localio"
	"azure.ai.content-understanding/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lockDirectory removes all permissions from dir for the rest of the test and
// skips when the process can still traverse it (for example, as root).
func lockDirectory(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.Chmod(dir, 0))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) // #nosec G302 -- Restore a test directory for cleanup.
	if _, err := os.ReadDir(dir); err == nil {
		t.Skip("the process can traverse mode-000 directories")
	}
}

// R1-02: an uninspectable input destination is that input's staged failure,
// not a report collision; the independent v2 report is still written.
func TestUninspectableExactResultDoesNotBlockReport(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(workDir, "config"))
	blocked := filepath.Join(workDir, "blocked")
	require.NoError(t, os.MkdirAll(filepath.Join(blocked, "nested"), 0o700))
	lockDirectory(t, blocked)

	inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/input.pdf"}})
	require.NoError(t, err)
	resultFile := filepath.Join("blocked", "nested", "selected.json")
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		OutputOptions: OutputOptions{Existing: "error", Report: "report.json"},
		ResultFile:    resultFile,
	})
	require.NoError(t, err)
	require.NoError(t, plan.reportErr)

	preview, err := plan.PreviewResults(runOptions().Analyzer)
	require.NoError(t, err, "an input inspection failure is not a report collision")
	require.Len(t, preview.Outputs, 1)
	assert.Equal(t, "failed", preview.Outputs[0].Status)
	assert.Contains(t, preview.Outputs[0].Error, "permission denied")
	assert.NotContains(t, preview.Outputs[0].Error, "conflict")
	assert.NoFileExists(t, "report.json")

	var calls atomic.Int32
	execution, err := Execute(t.Context(), countingClient(&calls), plan, runOptions())
	requireCode(t, err, "analysis_failed")
	assert.Zero(t, calls.Load())
	require.Len(t, execution.Records, 1)
	assert.Equal(t, "save-result-json", execution.Records[0].Stage)
	assert.Contains(t, execution.Records[0].Error, "permission denied")
	assert.Contains(t, execution.Records[0].Error, "blocked")

	report := readResultReport(t, "report.json")
	require.Len(t, report.Results, 1)
	assert.Equal(t, "failed", report.Results[0].Status)
	assert.Equal(t, "save-result-json", report.Results[0].Stage)
	require.NotNil(t, report.Results[0].ResultPath)
	assert.Contains(t, *report.Results[0].ResultPath, resultFile)
}

// R1-02: a permission failure beneath one input's result directory fails only
// that input; an independent local peer is still analyzed and reported.
func TestUninspectableURLResultParentFailsOnlyThatInput(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(workDir, "config"))
	require.NoError(t, localio.Write("local.pdf", []byte("local"), false))
	storage := filepath.Join(workDir, "results", "contosostorage")
	require.NoError(t, os.MkdirAll(storage, 0o700))
	lockDirectory(t, storage)

	inputs, err := Discover(t.Context(), InputOptions{Positional: []string{
		"local.pdf", "https://contosostorage.blob.core.windows.net/invoices/input.pdf",
	}})
	require.NoError(t, err)
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		OutputOptions:   OutputOptions{Existing: "error", Directory: "out", Report: "report.json"},
		ResultDirectory: "results",
	})
	require.NoError(t, err)
	require.NoError(t, plan.reportErr)
	require.NoError(t, plan.targets[0].err, "the independent local peer is not implicated")
	require.Error(t, plan.targets[1].err)

	preview, err := plan.PreviewResults(runOptions().Analyzer)
	require.NoError(t, err)
	assert.Equal(t, "analyzed", preview.Outputs[0].Status)
	assert.Equal(t, "failed", preview.Outputs[1].Status)

	var calls atomic.Int32
	execution, err := Execute(t.Context(), countingClient(&calls), plan, runOptions())
	requireCode(t, err, "analysis_failed")
	assert.Equal(t, int32(1), calls.Load())
	require.Len(t, execution.Records, 2)
	assert.Equal(t, "analyzed", execution.Records[0].Status)
	assert.Equal(t, "failed", execution.Records[1].Status)
	assert.Equal(t, "save-result-json", execution.Records[1].Stage)
	assert.Contains(t, execution.Records[1].Error, "permission denied")
	assert.Contains(t, execution.Records[1].Error, storage)

	report := readResultReport(t, "report.json")
	assert.Equal(t, 1, report.Counts["analyzed"])
	assert.Equal(t, 1, report.Counts["failed"])
	assert.Equal(t, "save-result-json", report.Results[1].Stage)
}

// The independent-path control: an absent candidate beside an unreadable
// directory holding another reservation is proven separate without access.
func TestURLAllocationProvesSeparationFromUnreadableReservation(t *testing.T) {
	root := testutil.TempDir(t)
	blocked := filepath.Join(root, "blocked")
	require.NoError(t, os.MkdirAll(filepath.Join(blocked, "nested"), 0o700))
	results := filepath.Join(root, "results")
	require.NoError(t, os.Mkdir(results, 0o700))
	lockDirectory(t, blocked)
	source, err := describeURL("https://example.com/input.pdf")
	require.NoError(t, err)
	for _, prior := range []string{
		filepath.Join(blocked, "prior.json"), filepath.Join(blocked, "nested", "prior.json"),
	} {
		entry, err := chooseURLEntry(
			t.Context(), map[string]urlEntry{"other": {Path: prior, Name: "prior"}},
			"current", source, results, "", nil,
		)
		require.NoError(t, err, prior)
		assert.Equal(t, filepath.Join(results, "example_com_input.pdf.result.json"), entry.Path)
	}
}
