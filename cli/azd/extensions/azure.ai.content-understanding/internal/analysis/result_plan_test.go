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

func TestPlanResultsRejectsDestinationsAliasingInput(t *testing.T) {
	inputs := discoverFiles(t, "input.pdf")
	for _, test := range []struct {
		name    string
		options ResultOptions
	}{
		{
			name: "output",
			options: ResultOptions{
				OutputOptions: OutputOptions{
					Existing: "reanalyze", File: inputs[0].Path,
				},
				NoResult: true,
			},
		},
		{
			name: "saved result",
			options: ResultOptions{
				OutputOptions: OutputOptions{Existing: "error"},
				ResultFile:    inputs[0].Path,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, err := PlanResults(t.Context(), inputs, test.options)
			require.NoError(t, err)
			require.Len(t, plan.targets, 1)
			require.ErrorContains(t, plan.targets[0].err, "aliases an input")
			assert.NoFileExists(t, inputs[0].Path+".result.json")
		})
	}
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

func TestURLReservationPublicationFailurePreventsAnalysis(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(workDir, "config"))
	inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/input.pdf"}})
	require.NoError(t, err)
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		OutputOptions: OutputOptions{Existing: "error", Directory: filepath.Join(workDir, "out")},
	})
	require.NoError(t, err)
	require.NotNil(t, plan.targets[0].remote)

	index := plan.targets[0].remote.index
	index.writeFile = func(string, []byte, bool) error {
		return errors.New("injected reservation publication failure")
	}
	plan.targets[0].remote.index = index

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
	require.Len(t, result.Records, 1)
	assert.Equal(t, "failed", result.Records[0].Status)
	assert.Contains(t, result.Records[0].Error, "injected reservation publication failure")
	assert.NoFileExists(t, *plan.targets[0].resultPath)
}

func TestURLReservationConflictPreventsAnalysis(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/second.pdf"}})
	require.NoError(t, err)
	path := filepath.Join(workDir, "shared.json")
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		OutputOptions: OutputOptions{Existing: "error"},
		ResultFile:    path,
	})
	require.NoError(t, err)
	require.NotNil(t, plan.targets[0].remote)

	first, err := describeURL("https://example.com/first.pdf")
	require.NoError(t, err)
	_, err = plan.targets[0].remote.index.claim(t.Context(), first, plan.targets[0].remote.scope,
		urlEntry{Path: path, Name: "shared"}, false)
	require.NoError(t, err)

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
	require.Len(t, result.Records, 1)
	assert.Equal(t, "failed", result.Records[0].Status)
	assert.Contains(t, result.Records[0].Error, "reserved by another URL")
	assert.NoFileExists(t, path)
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

func TestFixedURLPlanningRechecksIndexWhenResultAppearsAfterSnapshot(t *testing.T) {
	for _, test := range []struct {
		name, source string
		exact        bool
	}{
		{name: "blob", source: "https://contosostorage.blob.core.windows.net/container/input.pdf"},
		{name: "exact", source: "https://example.com/input.pdf", exact: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			workDir := testutil.TempDir(t)
			t.Chdir(workDir)
			dir := filepath.Join(workDir, urlResultDirectory)
			options := ResultOptions{OutputOptions: OutputOptions{Existing: "error"}}
			if test.exact {
				options.ResultFile = filepath.Join(dir, "saved.json")
			}
			inputs, err := Discover(ctx, InputOptions{URLs: []string{test.source}})
			require.NoError(t, err)
			first, err := PlanResults(ctx, inputs, options)
			require.NoError(t, err)
			remote := first.targets[0].remote
			require.NotNil(t, remote)
			require.NotNil(t, first.targets[0].resultPath)
			stale, key, err := remote.index.load()
			require.NoError(t, err)
			require.Empty(t, stale.Entries)
			id := urlEntryID(key, remote.source, remote.scope)

			path := *first.targets[0].resultPath
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(terminal), 0o600))
			_, err = remote.index.planEntry(ctx, stale.Entries, id, remote.source, remote.scope,
				dir, options.ResultFile, nil, false)
			require.ErrorIs(t, err, errURLDestinationOccupied, "an unindexed file must remain a conflict")
			require.NoError(t, os.Remove(path))

			calls := 0
			client := fakeAnalysisClient{analyze: func(context.Context, cuclient.AnalyzeRequest) (
				cuclient.AnalyzeResponse, error,
			) {
				calls++
				return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
			}}
			_, err = Execute(ctx, client, first, runOptions())
			require.NoError(t, err)
			// Planning has read the old index, but does not check the file until after publication.
			entry, err := remote.index.planEntry(ctx, stale.Entries, id, remote.source, remote.scope,
				dir, options.ResultFile, nil, false)
			require.NoError(t, err)
			require.Equal(t, *first.targets[0].resultPath, entry.Path)
			assert.NotEmpty(t, entry.Digest)

			second, err := PlanResults(ctx, inputs, options)
			require.NoError(t, err)
			result, err := Execute(ctx, client, second, runOptions())
			require.NoError(t, err)
			require.Len(t, result.Records, 1)
			assert.Equal(t, "skipped", result.Records[0].Status)
			assert.Equal(t, 1, calls)
		})
	}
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

func TestStaleGenericURLPlansReserveTheirSerialBeforeExistingPolicy(t *testing.T) {
	for _, policy := range []string{"error", "skip"} {
		t.Run(policy, func(t *testing.T) {
			workDir := testutil.TempDir(t)
			t.Chdir(workDir)
			options := ResultOptions{
				OutputOptions: OutputOptions{
					Existing: policy, Directory: filepath.Join(workDir, "out"),
				},
			}
			inputsA, err := Discover(t.Context(), InputOptions{URLs: []string{
				"https://example.com/input.pdf?id=A",
			}})
			require.NoError(t, err)
			inputsB, err := Discover(t.Context(), InputOptions{URLs: []string{
				"https://example.com/input.pdf?id=B",
			}})
			require.NoError(t, err)
			planA, err := PlanResults(t.Context(), inputsA, options)
			require.NoError(t, err)
			planB, err := PlanResults(t.Context(), inputsB, options)
			require.NoError(t, err)
			require.Equal(t, *planA.targets[0].resultPath, *planB.targets[0].resultPath,
				"both plans should begin with the same unreserved path")

			calls := 0
			client := fakeAnalysisClient{analyze: func(
				context.Context, cuclient.AnalyzeRequest,
			) (cuclient.AnalyzeResponse, error) {
				calls++
				return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
			}}
			first, err := Execute(t.Context(), client, planA, runOptions())
			require.NoError(t, err)
			require.Equal(t, "analyzed", first.Records[0].Status)

			second, err := Execute(t.Context(), client, planB, runOptions())
			require.NoError(t, err)
			require.Equal(t, "analyzed", second.Records[0].Status)
			require.Equal(t, 2, calls)
			require.NotNil(t, second.Records[0].ResultPath)
			require.NotNil(t, second.Records[0].Output)
			expected := filepath.Join(options.Directory, "example_com_input_1.pdf.result.json")
			assert.Equal(t, expected, *second.Records[0].ResultPath)
			assert.Equal(t, expected, *second.Records[0].Output)
			assert.FileExists(t, expected)
		})
	}
}

func TestURLExistingResultNoticesOnlySuggestReuseForIndexedResults(t *testing.T) {
	resultPath := filepath.Join(testutil.TempDir(t), "saved.json")
	require.NoError(t, os.WriteFile(resultPath, []byte(terminal), 0o600))

	for _, test := range []struct {
		name        string
		policy      string
		completed   bool
		recoverable bool
		want        string
		unwant      string
	}{
		{
			name:   "error on unverified reservation",
			policy: "error",
			want:   "-f/--force or --on-existing reanalyze",
			unwant: "-u",
		},
		{
			name:   "error on completed result",
			policy: "error", completed: true,
			want: "-u or --on-existing reuse",
		},
		{
			name:   "error on recoverable reservation",
			policy: "error", recoverable: true,
			want: "use -u or --on-existing reuse to finish index recovery if the saved bytes match",
		},
		{
			name:   "skip on unverified reservation",
			policy: "skip",
			want:   "result JSON already exists at",
			unwant: "-u",
		},
		{
			name:   "skip on completed result",
			policy: "skip", completed: true,
			want: "-u or --on-existing reuse to reuse it",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan := &Plan{Existing: test.policy}
			target := resultTarget{
				resultPath: &resultPath,
				remote:     &remoteTarget{recoverable: test.recoverable},
				completed:  test.completed,
			}
			status, reason, _, err := outcomeFor(plan, Output{}, target)
			require.NoError(t, err)
			assert.Equal(t, "skipped", status)
			assert.Contains(t, reason, test.want)
			if test.unwant != "" {
				assert.NotContains(t, reason, test.unwant)
			}
		})
	}
}

func TestURLSkipWithExistingOutputDoesNotSuggestPendingResultRecovery(t *testing.T) {
	dir := testutil.TempDir(t)
	output := filepath.Join(dir, "output.md")
	result := filepath.Join(dir, "result.json")
	require.NoError(t, os.WriteFile(output, []byte("existing output"), 0o600))
	require.NoError(t, os.WriteFile(result, []byte(terminal), 0o600))

	status, reason, exists, err := outcomeFor(&Plan{Existing: "skip", LLMInput: true},
		Output{Path: &output}, resultTarget{resultPath: &result, remote: &remoteTarget{recoverable: true}})
	require.NoError(t, err)
	assert.Equal(t, "skipped", status)
	assert.True(t, exists)
	assert.Contains(t, reason, "requested output already exists")
	assert.NotContains(t, reason, "use -u")
	assert.NotContains(t, reason, "--on-existing reuse")
}

func TestRuntimeURLSerialReportCollisionFailsBeforeAnalysisAndKeepsPaths(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	directory := filepath.Join(workDir, "out")
	options := ResultOptions{OutputOptions: OutputOptions{
		Existing: "error", Directory: directory,
	}}
	inputsA, err := Discover(t.Context(), InputOptions{URLs: []string{
		"https://example.com/input.pdf?id=A",
	}})
	require.NoError(t, err)
	inputsB, err := Discover(t.Context(), InputOptions{URLs: []string{
		"https://example.com/input.pdf?id=B",
	}})
	require.NoError(t, err)
	planA, err := PlanResults(t.Context(), inputsA, options)
	require.NoError(t, err)
	report := filepath.Join(directory, "example_com_input_1.pdf.result.json")
	options.Report = report
	planB, err := PlanResults(t.Context(), inputsB, options)
	require.NoError(t, err)
	require.NotEqual(t, report, *planB.targets[0].resultPath)

	calls := 0
	client := fakeAnalysisClient{analyze: func(
		context.Context, cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		calls++
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
	}}
	_, err = Execute(t.Context(), client, planA, runOptions())
	require.NoError(t, err)

	result, err := Execute(t.Context(), client, planB, runOptions())
	require.ErrorContains(t, err, "report path conflicts")
	require.Len(t, result.Records, 1)
	record := result.Records[0]
	assert.Equal(t, "failed", record.Status)
	assert.Empty(t, record.Stage)
	recordJSON, err := json.Marshal(record)
	require.NoError(t, err)
	assert.NotContains(t, string(recordJSON), `"stage"`)
	require.NotNil(t, record.ResultPath)
	require.NotNil(t, record.Output)
	assert.Equal(t, report, *record.ResultPath)
	assert.Equal(t, report, *record.Output)
	assert.Equal(t, 1, calls, "the colliding URL must not be analyzed")
	assert.NoFileExists(t, report, "the report must not overwrite the reserved result path")
}

func TestFailedURLReportUsesRuntimeAllocatedPaths(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	options := ResultOptions{OutputOptions: OutputOptions{
		Existing: "error", Directory: filepath.Join(workDir, "out"),
	}}
	inputsA, err := Discover(t.Context(), InputOptions{URLs: []string{
		"https://example.com/input.pdf?id=A",
	}})
	require.NoError(t, err)
	inputsB, err := Discover(t.Context(), InputOptions{URLs: []string{
		"https://example.com/input.pdf?id=B",
	}})
	require.NoError(t, err)
	planA, err := PlanResults(t.Context(), inputsA, options)
	require.NoError(t, err)
	report := filepath.Join(workDir, "report.json")
	options.Report = report
	planB, err := PlanResults(t.Context(), inputsB, options)
	require.NoError(t, err)

	_, err = Execute(t.Context(), successfulClient(), planA, runOptions())
	require.NoError(t, err)
	failureClient := fakeAnalysisClient{analyze: func(
		context.Context, cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		return cuclient.AnalyzeResponse{}, errors.New("analysis unavailable")
	}}
	result, err := Execute(t.Context(), failureClient, planB, runOptions())
	require.ErrorContains(t, err, "analysis input(s) failed")
	require.Len(t, result.Records, 1)
	record := result.Records[0]
	assert.Equal(t, "failed", record.Status)
	require.NotNil(t, record.ResultPath)
	require.NotNil(t, record.Output)
	expected := filepath.Join(options.Directory, "example_com_input_1.pdf.result.json")
	assert.Equal(t, expected, *record.ResultPath)
	assert.Equal(t, expected, *record.Output)

	body, err := os.ReadFile(report)
	require.NoError(t, err)
	var summary resultReport
	require.NoError(t, json.Unmarshal(body, &summary))
	require.Len(t, summary.Results, 1)
	assert.Equal(t, expected, *summary.Results[0].ResultPath)
	assert.Equal(t, expected, *summary.Results[0].Output)
}

func TestDestinationInspectionFailureIncludesStagePathAndAlternateDestination(t *testing.T) {
	for _, test := range []struct {
		name     string
		llmInput bool
		stage    string
		hint     string
	}{
		{
			name:  "saved result JSON",
			stage: "save-result-json",
			hint:  "--result-json-dir",
		},
		{
			name:     "presentation output",
			llmInput: true,
			stage:    "write-output",
			hint:     "--output-dir",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			workDir := testutil.TempDir(t)
			blocker := filepath.Join(workDir, "not-a-directory")
			require.NoError(t, os.WriteFile(blocker, []byte("block"), 0o600))
			inputs := discoverFiles(t, "invoice.pdf")
			options := ResultOptions{OutputOptions: OutputOptions{
				Existing: "error", Directory: filepath.Join(blocker, "out"), LLMInput: test.llmInput,
				Report: filepath.Join(workDir, "report.json"),
			}}
			plan, err := PlanResults(t.Context(), inputs, options)
			require.NoError(t, err)

			earlyCheck := plan
			earlyCheck.Report = ""
			err = earlyCheck.CheckDestinations()
			require.ErrorContains(t, err, test.hint)

			calls := 0
			client := fakeAnalysisClient{analyze: func(
				context.Context, cuclient.AnalyzeRequest,
			) (cuclient.AnalyzeResponse, error) {
				calls++
				return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
			}}
			result, err := Execute(t.Context(), client, plan, runOptions())
			requireCode(t, err, "analysis_failed")
			require.Len(t, result.Records, 1)
			record := result.Records[0]
			assert.Equal(t, "failed", record.Status)
			assert.Equal(t, test.stage, record.Stage)
			assert.Contains(t, record.Error, test.hint)
			assert.Contains(t, record.Error, "output parent must be a directory")
			assert.Equal(t, 0, calls, "destination inspection must fail before analysis")
			require.NotNil(t, record.Output)
			if test.stage == "save-result-json" {
				require.NotNil(t, record.ResultPath)
				assert.Contains(t, record.Error, *record.ResultPath)
			}
			assert.Contains(t, record.Error, *record.Output)
		})
	}
}

func TestURLDestinationInspectionFailurePreservesV2ReportPathsAndStage(t *testing.T) {
	for _, phase := range []string{"planning", "runtime serial allocation"} {
		t.Run(phase, func(t *testing.T) {
			workDir := testutil.TempDir(t)
			t.Chdir(workDir)
			inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/input.pdf"}})
			require.NoError(t, err)
			dir, report := filepath.Join(workDir, "out"), filepath.Join(workDir, "report.json")
			options := ResultOptions{OutputOptions: OutputOptions{Existing: "error", Directory: dir, Report: report}}
			wantResult := filepath.Join(dir, "example_com_input.pdf.result.json")
			if phase == "planning" {
				options.ResultFile = wantResult
				require.NoError(t, os.MkdirAll(wantResult, 0o700))
			}
			plan, err := PlanResults(t.Context(), inputs, options)
			require.NoError(t, err)
			if phase != "planning" {
				require.NotNil(t, plan.targets[0].resultPath)
				require.Equal(t, wantResult, *plan.targets[0].resultPath)
				require.NoError(t, os.MkdirAll(dir, 0o700))
				require.NoError(t, os.WriteFile(wantResult, []byte("occupied"), 0o600))
				wantResult = filepath.Join(dir, "example_com_input_1.pdf.result.json")
				require.NoError(t, os.Mkdir(wantResult, 0o700))
			}

			calls := 0
			client := fakeAnalysisClient{analyze: func(context.Context, cuclient.AnalyzeRequest) (
				cuclient.AnalyzeResponse, error,
			) {
				calls++
				return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
			}}
			_, err = Execute(t.Context(), client, plan, runOptions())
			requireCode(t, err, "analysis_failed")
			assert.Zero(t, calls)

			body, err := localio.Read(report)
			require.NoError(t, err)
			var summary resultReport
			require.NoError(t, json.Unmarshal(body, &summary))
			require.Equal(t, "cu-cli/analyze-report/v2", summary.Schema)
			require.Len(t, summary.Results, 1)
			record := summary.Results[0]
			assert.Equal(t, "failed", record.Status)
			assert.Equal(t, "save-result-json", record.Stage)
			assert.Equal(t, &wantResult, record.ResultPath)
			assert.Equal(t, &wantResult, record.Output)
			assert.Contains(t, record.Error, "output must be a regular file")
			assert.Contains(t, record.Error, "--result-json-dir")
		})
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

func TestURLCompletionFailureIsIncludedInReport(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(workDir, "config"))
	inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/input.pdf"}})
	require.NoError(t, err)
	report := filepath.Join(workDir, "report.json")
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		OutputOptions: OutputOptions{
			Existing: "error", Directory: filepath.Join(workDir, "out"), Report: report,
		},
	})
	require.NoError(t, err)
	require.NotNil(t, plan.targets[0].remote)
	index := plan.targets[0].remote.index
	index.writeFile = func(path string, body []byte, replace bool) error {
		var state urlIndexState
		if err := json.Unmarshal(body, &state); err != nil {
			return err
		}
		for _, entry := range state.Entries {
			if entry.Digest != "" {
				return errors.New("injected index completion failure")
			}
		}
		return localio.Write(path, body, replace)
	}
	plan.targets[0].remote.index = index

	var calls atomic.Int32
	client := fakeAnalysisClient{analyze: func(
		context.Context, cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		calls.Add(1)
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
	}}
	result, err := Execute(t.Context(), client, plan, runOptions())
	requireCode(t, err, "analysis_failed")
	assert.EqualValues(t, 1, calls.Load())
	require.Len(t, result.Records, 1)
	record := result.Records[0]
	assert.Equal(t, "failed", record.Status)
	assert.Equal(t, "save-result-json", record.Stage)
	require.NotNil(t, record.ResultPath)
	assert.Contains(t, record.Error, *record.ResultPath)
	assert.Contains(t, record.Error, "injected index completion failure")

	saved, err := os.ReadFile(*record.ResultPath) // #nosec G304 -- Reads the test's private result.
	require.NoError(t, err)
	assert.JSONEq(t, terminal, string(saved))
	body, err := os.ReadFile(report) // #nosec G304 -- Reads the test's private report.
	require.NoError(t, err)
	assert.Contains(t, string(body), `"failed": 1`)
	assert.Contains(t, string(body), `"stage": "save-result-json"`)
	assert.Contains(t, string(body), *record.ResultPath)
	assert.Contains(t, string(body), "injected index completion failure")
}
