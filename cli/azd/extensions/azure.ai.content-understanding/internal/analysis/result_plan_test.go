// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package analysis

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/localio"
	"azure.ai.content-understanding/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPlanResultsUsesRelativePathsAndRejectsConflictingDestinations(t *testing.T) {
	inputs := discoverFiles(t, "one/a.pdf", "two/a.pdf")
	inputs[0].Relative = filepath.Join("one", "a.pdf")
	inputs[1].Relative = filepath.Join("two", "a.pdf")
	directory := filepath.Join(testutil.TempDir(t), "not-created")
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		OutputOptions: OutputOptions{Existing: "error", Directory: directory},
	})
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(directory, "one", "a.pdf.result.json"), *plan.Outputs[0].Path)
	assert.Equal(t, filepath.Join(directory, "one", "a.pdf.result.json"), *plan.targets[0].resultPath)
	assert.Equal(t, filepath.Join(directory, "two", "a.pdf.result.json"), *plan.Outputs[1].Path)
	assert.Equal(t, filepath.Join(directory, "two", "a.pdf.result.json"), *plan.targets[1].resultPath)

	inputs[1].Relative = inputs[0].Relative
	plan, err = PlanResults(t.Context(), inputs, ResultOptions{
		OutputOptions: OutputOptions{Existing: "error", Directory: directory},
	})
	require.NoError(t, err)
	require.ErrorContains(t, plan.targets[0].err, "conflict")
	require.ErrorContains(t, plan.targets[1].err, "conflict")
	_, err = os.Stat(directory)
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestNoResultJSONPreservesStableLocalOutputCollisionNames(t *testing.T) {
	for _, test := range []struct {
		name     string
		llmInput bool
		suffix   string
	}{
		{name: "json", suffix: resultJSONSuffix},
		{name: "markdown", llmInput: true, suffix: ".result.md"},
	} {
		t.Run(test.name, func(t *testing.T) {
			inputs := discoverFiles(t, filepath.Join("north", "invoice.pdf"), filepath.Join("south", "invoice.pdf"))
			directory := filepath.Join(testutil.TempDir(t), "out")
			expected := make(map[string]string, len(inputs))
			for _, input := range inputs {
				digest := sha256.Sum256([]byte(input.Reference))
				expected[input.Reference] = filepath.Join(directory,
					"invoice.pdf."+hex.EncodeToString(digest[:])[:8]+test.suffix)
			}
			options := ResultOptions{
				OutputOptions: OutputOptions{
					Existing: "error", Directory: directory, LLMInput: test.llmInput,
				},
				NoResult: true,
			}
			plan, err := PlanResults(t.Context(), inputs, options)
			require.NoError(t, err)
			assertNoResultOutputNames(t, plan, expected)

			reversed := []Input{inputs[1], inputs[0]}
			plan, err = PlanResults(t.Context(), reversed, options)
			require.NoError(t, err)
			assertNoResultOutputNames(t, plan, expected)
			assert.NoDirExists(t, directory, "planning must not create output files")
		})
	}
}

func TestNoResultJSONDoesNotRenameURLOutputCollisions(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	inputs, err := Discover(t.Context(), InputOptions{URLs: []string{
		"https://example.com/north/invoice.pdf",
		"https://example.org/south/invoice.pdf",
	}})
	require.NoError(t, err)
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		OutputOptions: OutputOptions{
			Existing: "error", Directory: filepath.Join(workDir, "out"), LLMInput: true,
		},
		NoResult: true,
	})
	require.NoError(t, err)
	for _, target := range plan.targets {
		require.ErrorContains(t, target.err, "conflict")
	}
	assert.Equal(t, *plan.Outputs[0].Path, *plan.Outputs[1].Path)
}

func assertNoResultOutputNames(t *testing.T, plan Plan, expected map[string]string) {
	t.Helper()
	require.Len(t, plan.Outputs, len(expected))
	for index, output := range plan.Outputs {
		require.NotNil(t, output.Path)
		assert.Equal(t, expected[output.Input.Reference], *output.Path)
		assert.Nil(t, plan.targets[index].resultPath)
		assert.NoError(t, plan.targets[index].err)
	}
}

func TestURLReservationFailurePreventsAnalysis(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/input.pdf"}})
	require.NoError(t, err)
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		OutputOptions: OutputOptions{Existing: "error", Directory: filepath.Join(workDir, "out")},
	})
	require.NoError(t, err)
	plan.targets[0].remote.index.path = workDir

	var calls atomic.Int32
	client := fakeAnalysisClient{analyze: func(
		context.Context, cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		calls.Add(1)
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
	}}
	result, err := Execute(t.Context(), client, plan, runOptions())
	requireCode(t, err, "analysis_failed")
	assert.Zero(t, calls.Load())
	require.Equal(t, "failed", result.Records[0].Status)
	assert.NoFileExists(t, *plan.targets[0].resultPath)
}

func TestDuplicateURLIdentitiesFailBeforeAnalysis(t *testing.T) {
	tests := []struct {
		name string
		urls []string
	}{
		{
			name: "fragment",
			urls: []string{
				"https://example.com/input.pdf#first",
				"https://example.com/input.pdf#second",
			},
		},
		{
			name: "blob SAS",
			urls: []string{
				"https://contosostorage.blob.core.windows.net/container/input.pdf?sv=2024-11-04&sig=first",
				"https://contosostorage.blob.core.windows.net/container/input.pdf?sig=second&sv=2024-11-04",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			workDir := testutil.TempDir(t)
			t.Chdir(workDir)
			inputs, err := Discover(t.Context(), InputOptions{URLs: test.urls})
			require.NoError(t, err)
			plan, err := PlanResults(t.Context(), inputs, ResultOptions{
				OutputOptions: OutputOptions{
					Existing: "reanalyze", Directory: filepath.Join(workDir, "out"),
				},
			})
			require.NoError(t, err)
			require.Len(t, plan.targets, 2)
			for _, target := range plan.targets {
				require.ErrorContains(t, target.err, "same URL identity")
			}

			var calls atomic.Int32
			client := fakeAnalysisClient{analyze: func(
				context.Context, cuclient.AnalyzeRequest,
			) (cuclient.AnalyzeResponse, error) {
				calls.Add(1)
				return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
			}}
			result, err := Execute(t.Context(), client, plan, runOptions())
			requireCode(t, err, "analysis_failed")
			require.Len(t, result.Records, 2)
			assert.Equal(t, "failed", result.Records[0].Status)
			assert.Equal(t, "failed", result.Records[1].Status)
			assert.Zero(t, calls.Load())
		})
	}
}

func TestBlobPathsRejectCaseFoldedBatchCollisions(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	inputs, err := Discover(t.Context(), InputOptions{URLs: []string{
		"https://contosostorage.blob.core.windows.net/container/Invoice.pdf",
		"https://contosostorage.blob.core.windows.net/container/invoice.pdf",
	}})
	require.NoError(t, err)
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		OutputOptions: OutputOptions{Existing: "reanalyze", Directory: filepath.Join(workDir, "out")},
	})
	require.NoError(t, err)
	require.Len(t, plan.targets, 2)
	for _, target := range plan.targets {
		require.ErrorContains(t, target.err, "conflict")
	}

	var calls atomic.Int32
	client := fakeAnalysisClient{analyze: func(
		context.Context, cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		calls.Add(1)
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
	}}
	result, err := Execute(t.Context(), client, plan, runOptions())
	requireCode(t, err, "analysis_failed")
	require.Len(t, result.Records, 2)
	assert.Zero(t, calls.Load())
}

func TestURLConcurrentDefaultRunsShareReservationAndAnalysis(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/input.pdf"}})
	require.NoError(t, err)
	options := ResultOptions{
		OutputOptions: OutputOptions{Existing: "error", Directory: filepath.Join(workDir, "out")},
	}
	first, err := PlanResults(t.Context(), inputs, options)
	require.NoError(t, err)
	second, err := PlanResults(t.Context(), inputs, options)
	require.NoError(t, err)

	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	client := fakeAnalysisClient{analyze: func(
		ctx context.Context, _ cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		select {
		case <-release:
			return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
		case <-ctx.Done():
			return cuclient.AnalyzeResponse{}, ctx.Err()
		}
	}}
	type outcome struct {
		result Execution
		err    error
	}
	firstDone, secondDone := make(chan outcome, 1), make(chan outcome, 1)
	go func() {
		result, err := Execute(t.Context(), client, first, runOptions())
		firstDone <- outcome{result, err}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first run did not start analysis")
	}
	go func() {
		result, err := Execute(t.Context(), client, second, runOptions())
		secondDone <- outcome{result, err}
	}()
	select {
	case result := <-secondDone:
		t.Fatalf("concurrent run finished before the first publication: %v", result.err)
	case <-time.After(100 * time.Millisecond):
	}
	assert.EqualValues(t, 1, calls.Load())
	close(release)
	firstResult := <-firstDone
	secondResult := <-secondDone
	require.NoError(t, firstResult.err)
	require.NoError(t, secondResult.err)
	assert.Equal(t, "analyzed", firstResult.result.Records[0].Status)
	assert.Equal(t, "skipped", secondResult.result.Records[0].Status)
	assert.EqualValues(t, 1, calls.Load())
}

func TestConcurrentGenericURLsAllocateDistinctSerials(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	options := ResultOptions{
		OutputOptions: OutputOptions{Existing: "error", Directory: filepath.Join(workDir, "out")},
	}
	inputsA, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/input.pdf?id=A"}})
	require.NoError(t, err)
	inputsB, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/input.pdf?id=B"}})
	require.NoError(t, err)
	first, err := PlanResults(t.Context(), inputsA, options)
	require.NoError(t, err)
	second, err := PlanResults(t.Context(), inputsB, options)
	require.NoError(t, err)
	assert.Equal(t, *first.targets[0].resultPath, *second.targets[0].resultPath,
		"both plans start from the same unreserved snapshot")

	var calls atomic.Int32
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	client := fakeAnalysisClient{analyze: func(
		context.Context, cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		calls.Add(1)
		started <- struct{}{}
		<-release
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
	}}
	type outcome struct {
		result Execution
		err    error
	}
	firstDone, secondDone := make(chan outcome, 1), make(chan outcome, 1)
	go func() {
		result, err := Execute(t.Context(), client, first, runOptions())
		firstDone <- outcome{result, err}
	}()
	go func() {
		result, err := Execute(t.Context(), client, second, runOptions())
		secondDone <- outcome{result, err}
	}()
	for range 2 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatalf("both URL analyses did not reach the service; calls=%d", calls.Load())
		}
	}
	close(release)
	firstResult, secondResult := <-firstDone, <-secondDone
	require.NoError(t, firstResult.err)
	require.NoError(t, secondResult.err)
	assert.EqualValues(t, 2, calls.Load())
	firstRecord, secondRecord := firstResult.result.Records[0], secondResult.result.Records[0]
	require.NotNil(t, firstRecord.ResultPath)
	require.NotNil(t, secondRecord.ResultPath)
	require.NotNil(t, firstRecord.Output)
	require.NotNil(t, secondRecord.Output)
	assert.NotEqual(t, *firstRecord.ResultPath, *secondRecord.ResultPath)
	assert.NotEqual(t, *firstRecord.Output, *secondRecord.Output)
	for _, record := range []Record{firstRecord, secondRecord} {
		assert.Equal(t, "analyzed", record.Status)
		assert.FileExists(t, *record.ResultPath)
		assert.FileExists(t, *record.Output)
	}
}

func TestURLCompletionFailureKeepsPublishedResultAndPendingDigest(t *testing.T) {
	ctx := t.Context()
	workDir, privateDir := testutil.TempDir(t), testutil.TempDir(t)
	index := newURLIndex(workDir, privateDir)
	source, err := describeURL("https://example.com/input.pdf")
	require.NoError(t, err)
	directory := filepath.Join(workDir, urlResultDirectory)
	reservation, err := index.claim(ctx, source, "test-scope", urlEntry{
		Path: filepath.Join(directory, source.basename) + resultJSONSuffix, Name: source.basename,
	}, false)
	require.NoError(t, err)
	result := []byte(`{"result":{"analyzerId":"prebuilt-invoice","contents":[]}}`)

	expected := reservation.entry
	expected.Expected = resultDigest(result)
	require.NoError(t, reservation.setEntry(ctx, expected))
	require.NoError(t, localio.Write(reservation.entry.Path, result, false))

	reservation.index.path = workDir
	err = reservation.complete(ctx)
	require.Error(t, err)
	saved, readErr := localio.Read(reservation.entry.Path)
	require.NoError(t, readErr)
	assert.Equal(t, result, saved)
	state, _, loadErr := index.load()
	require.NoError(t, loadErr)
	assert.Equal(t, resultDigest(result), state.Entries[reservation.id].Expected)
	assert.Empty(t, state.Entries[reservation.id].Digest)
}
