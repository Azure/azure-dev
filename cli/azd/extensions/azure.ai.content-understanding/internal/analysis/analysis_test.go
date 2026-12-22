// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/localio"
	"azure.ai.content-understanding/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const terminal = `{"status":"Succeeded","result":{"contents":[{"kind":"document","mimeType":"application/pdf",` +
	`"startPageNumber":2,"endPageNumber":2,"markdown":"Invoice","fields":{"Count":{"type":"integer",` +
	`"valueInteger":9007199254740993}}}],"warnings":[{"code":"Warning","message":"Review this result."}]},` +
	`"usage":{"documentPagesStandard":0,"tokens":{"model":4},"future":9007199254740993},"future":true}`

func writeInput(t *testing.T, directory, name string) string {
	t.Helper()
	path := filepath.Join(directory, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(name), 0o600))
	return path
}

func discoverFiles(t *testing.T, names ...string) []Input {
	t.Helper()
	directory := testutil.TempDir(t)
	var paths []string
	for _, name := range names {
		paths = append(paths, writeInput(t, directory, name))
	}
	inputs, err := Discover(t.Context(), InputOptions{Files: paths})
	require.NoError(t, err)
	return inputs
}

func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	domain, ok := errors.AsType[*cuclient.Error](err)
	require.True(t, ok, "expected domain error, got %v", err)
	assert.Equal(t, code, domain.Code)
}

func TestDiscoveryDeterministicPatternsAndRecursion(t *testing.T) {
	directory := testutil.TempDir(t)
	for _, name := range []string{
		"a/nested.pdf", "a.pdf", "b.pdf", "c.txt", ".hidden.pdf", ".hidden-dir/x.pdf",
		"a/result.result.json", "output.result.md", "a/.secret.pdf", "a/cu-analyze-report-test.json",
		"cu-results/.cu-url-index.json", "cu-results/.cu-url-index.json.lock", "cu-results/.cu-url-locks/entry",
	} {
		writeInput(t, directory, name)
	}
	inputs, err := Discover(t.Context(), InputOptions{Sources: []string{directory}, Recursive: true, Pattern: new("*.pdf")})
	require.NoError(t, err)
	var names []string
	for _, input := range inputs {
		names = append(names, filepath.ToSlash(input.Relative))
		assert.True(t, filepath.IsAbs(input.Path))
	}
	assert.Equal(t, []string{"a.pdf", "a/nested.pdf", "b.pdf"}, names)
	inputs, err = Discover(t.Context(), InputOptions{Sources: []string{directory}, Recursive: true})
	require.NoError(t, err)
	var unfiltered []string
	for _, input := range inputs {
		unfiltered = append(unfiltered, filepath.ToSlash(input.Relative))
	}
	assert.Equal(t, []string{"a.pdf", "a/nested.pdf", "b.pdf", "c.txt"}, unfiltered)
	inputs, err = Discover(t.Context(), InputOptions{Sources: []string{directory}})
	require.NoError(t, err)
	require.Len(t, inputs, 3)
	for _, input := range inputs {
		assert.NotContains(t, input.Relative, string(filepath.Separator))
	}
	_, err = Discover(t.Context(), InputOptions{Sources: []string{directory}, Pattern: new("*.missing")})
	requireCode(t, err, "empty_inputs")
}

func TestDiscoveryInputModesAndValidation(t *testing.T) {
	directory := testutil.TempDir(t)
	file := writeInput(t, directory, "a.pdf")
	for _, test := range []struct {
		name string
		opts InputOptions
		code string
	}{
		{"none", InputOptions{}, "invalid_input_mode"},
		{"mixed", InputOptions{Positional: []string{file}, Files: []string{file}}, "invalid_input_mode"},
		{"named mixed", InputOptions{Files: []string{file}, URLs: []string{"https://example.com/a"}}, "invalid_input_mode"},
		{"duplicate", InputOptions{Files: []string{file, file}}, "duplicate_input"},
		{"pattern without source", InputOptions{Files: []string{file}, Pattern: new("*")}, "invalid_pattern"},
		{"empty pattern", InputOptions{Sources: []string{directory}, Pattern: new("")}, "invalid_pattern"},
		{"recursive file", InputOptions{Files: []string{file}, Recursive: true}, "invalid_recursion"},
		{"file directory", InputOptions{Files: []string{directory}}, "invalid_input_file"},
		{"source file", InputOptions{Sources: []string{file}}, "invalid_source"},
		{"missing", InputOptions{Files: []string{file + ".missing"}}, "invalid_input_path"},
		{"wildcard", InputOptions{Positional: []string{directory + "/*.pdf"}}, "input_wildcard"},
		{"url file", InputOptions{Files: []string{"https://example.com/a"}}, "invalid_input_mode"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := Discover(t.Context(), test.opts)
			requireCode(t, err, test.code)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := Discover(ctx, InputOptions{Files: []string{file}})
	require.ErrorIs(t, err, context.Canceled)
}

func TestDiscoveryDeduplicatesPhysicalOverlapAndDoesNotFollowDirectoryLinks(t *testing.T) {
	directory := testutil.TempDir(t)
	file := writeInput(t, directory, "file.pdf")
	writeInput(t, directory, "cu-analyze-report-fixture.json")
	require.NoError(t, os.Link(file, filepath.Join(directory, "hardlink.pdf")))
	inputs, err := Discover(t.Context(), InputOptions{Positional: []string{file, directory}})
	require.NoError(t, err)
	require.Len(t, inputs, 1)
	outside := testutil.TempDir(t)
	writeInput(t, outside, "outside.pdf")
	if err := os.Symlink(outside, filepath.Join(directory, "linked-directory")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.NoError(t, os.Symlink(file, filepath.Join(directory, "link.pdf")))
	inputs, err = Discover(t.Context(), InputOptions{Sources: []string{directory}, Recursive: true})
	require.NoError(t, err)
	require.Len(t, inputs, 1)
}

func TestRemoteInputValidationRedactionAndNames(t *testing.T) {
	raw := "https://example.com/a%20b.pdf?sig=private&x=2#private"
	inputs, err := Discover(t.Context(), InputOptions{URLs: []string{raw}})
	require.NoError(t, err)
	assert.Equal(t, raw, inputs[0].URL)
	assert.Equal(t, "https://example.com/a%20b.pdf?REDACTED", inputs[0].Reference)
	assert.Equal(t, "a%20b.pdf", inputs[0].Relative)
	for _, invalid := range []string{
		"http://example.com/a", "https://user:secret@example.com/a", "https:///a", "https://example.com:65536/a",
		"https://example.com/a b", "https://example.com/%gg", "https://example.com/" + strings.Repeat("a", 8192),
		"file:///secret", "https://example.com:\n80/a",
	} {
		_, err := Discover(t.Context(), InputOptions{URLs: []string{invalid}})
		requireCode(t, err, "invalid_input_url")
		assert.NotContains(t, err.Error(), "secret")
	}
	for _, test := range []struct{ raw, name string }{
		{"https://example.com/", "remote-input"}, {"https://example.com/NUL.pdf", "_NUL.pdf"},
		{"https://example.com/COM9.txt", "_COM9.txt"}, {"https://example.com/a:b", "a_b"},
		{"https://example.com/甲乙.pdf?sig=private", "甲乙.pdf"},
	} {
		input, err := remoteInput(test.raw)
		require.NoError(t, err)
		assert.Equal(t, test.name, input.Relative)
	}
	limit := "https://example.com/" + strings.Repeat("a", 8192-len("https://example.com/"))
	_, err = remoteInput(limit)
	require.NoError(t, err)
	_, err = remoteInput(limit + "a")
	requireCode(t, err, "invalid_input_url")
}

func TestFnmatchPatterns(t *testing.T) {
	for _, test := range []struct {
		pattern, name string
		match         bool
	}{
		{"*.pdf", "sub/a.pdf", true}, {"a?.pdf", "ab.pdf", true},
		{"[!ab].pdf", "c.pdf", true}, {"[!ab].pdf", "a.pdf", false},
		{"[^a].pdf", "^.pdf", true}, {"[^a].pdf", "b.pdf", false},
		{"[[]x", "[x", true}, {"[]a].pdf", "].pdf", true}, {"[abc", "[abc", true},
		{"*.pdf", "a.txt", false},
	} {
		t.Run(test.pattern+"/"+test.name, func(t *testing.T) {
			match, err := globPattern(test.pattern)
			require.NoError(t, err)
			assert.Equal(t, test.match, match.MatchString(test.name))
		})
	}
}

type fakeAnalysisClient struct {
	cuclient.Client
	analyze func(context.Context, cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error)
}

func (f fakeAnalysisClient) Analyze(ctx context.Context, request cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
	return f.analyze(ctx, request)
}

func planWithoutSavedResult(t *testing.T, inputs []Input, options OutputOptions) Plan {
	t.Helper()
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		OutputOptions: options,
		NoResult:      true,
	})
	require.NoError(t, err)
	return plan
}

func runOptions() RunOptions {
	return RunOptions{
		Analyzer: "prebuilt-invoice", APIVersion: cuclient.DefaultAPIVersion, Mode: cuclient.AnalysisModeAsync,
		Concurrency: 4, Usage: true,
	}
}

func successfulClient() fakeAnalysisClient {
	return fakeAnalysisClient{analyze: func(context.Context, cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
	}}
}

func TestExecutionStreamingFileOutputUsageAndReportGolden(t *testing.T) {
	inputs := discoverFiles(t, "a.pdf")
	directory := testutil.TempDir(t)
	streamPlan := planWithoutSavedResult(t, inputs, OutputOptions{Existing: "error"})
	var err error
	result, err := Execute(t.Context(), successfulClient(), streamPlan, runOptions())
	require.NoError(t, err)
	encoded, err := json.Marshal(result.Stream)
	require.NoError(t, err)
	assert.JSONEq(t, `{"result":`+terminal+`,"usage":`+
		`{"documentPagesStandard":0,"tokens":{"model":4},"future":9007199254740993}}`, string(encoded))
	assert.Contains(t, string(encoded), "9007199254740993")
	reportPath := filepath.Join(directory, "report.json")
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		Existing: "error", Directory: directory, Report: reportPath,
	})
	require.NoError(t, err)
	result, err = Execute(t.Context(), successfulClient(), plan, runOptions())
	require.NoError(t, err)
	require.Nil(t, result.Stream)
	// #nosec G304 -- The result path was planned inside this test's temporary directory.
	body, err := os.ReadFile(*plan.Outputs[0].Path)
	require.NoError(t, err)
	assert.JSONEq(t, terminal, string(body))
	assert.Contains(t, string(body), "9007199254740993")
	// #nosec G304 -- Reads only this test's private temporary report.
	body, err = os.ReadFile(reportPath)
	require.NoError(t, err)
	inputJSON, err := json.Marshal(inputs[0].Reference)
	require.NoError(t, err)
	outputJSON, err := json.Marshal(*plan.Outputs[0].Path)
	require.NoError(t, err)
	normalized := strings.ReplaceAll(string(body), string(inputJSON), `"<input>"`)
	normalized = strings.ReplaceAll(normalized, string(outputJSON), `"<output>"`)
	golden, err := os.ReadFile("testdata/report.json")
	require.NoError(t, err)
	assert.JSONEq(t, string(golden), normalized)
	assert.NotContains(t, string(body), "analyzerId")
}

func TestBatchExecutionDoesNotStreamSingleResult(t *testing.T) {
	inputs := discoverFiles(t, "a.pdf", "b.pdf")
	plan := Plan{
		Existing: "error",
		Outputs:  []Output{{Input: inputs[0]}, {Input: inputs[1]}},
		targets:  make([]resultTarget, len(inputs)),
	}

	result, err := Execute(t.Context(), successfulClient(), plan, runOptions())
	require.NoError(t, err)
	require.Len(t, result.Records, len(inputs))
	assert.Nil(t, result.Stream)
	for _, record := range result.Records {
		assert.Equal(t, "analyzed", record.Status)
	}
}

func TestExecutionRechecksReportDestinationBeforeAnalysis(t *testing.T) {
	inputs := discoverFiles(t, "a.pdf", "b.pdf")
	report := filepath.Join(testutil.TempDir(t), "report.json")
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		Existing: "error", Report: report,
	})
	require.NoError(t, err)
	require.NoError(t, plan.CheckDestinations())
	require.NoError(t, os.WriteFile(report, []byte("occupied before analysis"), 0o600))

	_, err = Execute(t.Context(), fakeAnalysisClient{analyze: func(
		context.Context, cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		t.Error("must not analyze after the report destination becomes occupied")
		return cuclient.AnalyzeResponse{}, errors.New("unexpected analysis")
	}}, plan, runOptions())
	require.ErrorContains(t, err, "report file already exists")
	assert.Equal(t, report, ReportFailurePath(err))
	body, err := localio.Read(report)
	require.NoError(t, err)
	assert.Equal(t, "occupied before analysis", string(body))
	for _, input := range inputs {
		assert.NoFileExists(t, input.Path+resultJSONSuffix)
	}
}

func TestExecutionRejectsSharedJSONOutputAliasingInput(t *testing.T) {
	inputs := discoverFiles(t, "input.pdf")
	original, err := localio.Read(inputs[0].Path)
	require.NoError(t, err)
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		Existing: "reanalyze", File: inputs[0].Path,
	})
	require.NoError(t, err)

	var calls int
	execution, err := Execute(t.Context(), fakeAnalysisClient{analyze: func(
		context.Context, cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		calls++
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
	}}, plan, runOptions())
	require.ErrorContains(t, err, "aliases an input")
	require.Len(t, execution.Records, 1)
	assert.Equal(t, "failed", execution.Records[0].Status)
	assert.Zero(t, calls)
	after, err := localio.Read(inputs[0].Path)
	require.NoError(t, err)
	assert.Equal(t, original, after)
}

func TestExecutionBoundedConcurrencyBodyLifetimeAndStableOrder(t *testing.T) {
	inputs := discoverFiles(t, "a.pdf", "b.pdf", "c.pdf", "d.pdf", "e.pdf")
	plan := planWithoutSavedResult(t, inputs, OutputOptions{Existing: "error", Directory: testutil.TempDir(t)})
	var running, maximum, calls atomic.Int32
	var mutex sync.Mutex
	var readers []io.ReadSeeker
	arrivals := make(chan struct{}, 2)
	release := make(chan struct{})
	client := fakeAnalysisClient{analyze: func(
		ctx context.Context, request cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		count := running.Add(1)
		defer running.Add(-1)
		for current := maximum.Load(); count > current; current = maximum.Load() {
			if maximum.CompareAndSwap(current, count) {
				break
			}
		}
		call := calls.Add(1)
		require.Equal(t, "application/octet-stream", request.Input.ContentType)
		require.Equal(t, cuclient.AnalysisModeAsync, request.Mode)
		body, err := io.ReadAll(request.Input.Body)
		require.NoError(t, err)
		require.NotEmpty(t, body)
		_, err = request.Input.Body.Seek(0, io.SeekStart)
		require.NoError(t, err)
		mutex.Lock()
		readers = append(readers, request.Input.Body)
		mutex.Unlock()
		if call <= 2 {
			arrivals <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return cuclient.AnalyzeResponse{}, ctx.Err()
			}
		}
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
	}}
	options := runOptions()
	options.Concurrency = 2
	type executionResult struct {
		execution Execution
		err       error
	}
	done := make(chan executionResult, 1)
	go func() {
		result, err := Execute(t.Context(), client, plan, options)
		done <- executionResult{result, err}
	}()
	for range 2 {
		select {
		case <-arrivals:
		case <-time.After(5 * time.Second):
			t.Fatal("workers did not reach the concurrency limit")
		}
	}
	assert.EqualValues(t, 2, calls.Load())
	close(release)
	finished := <-done
	require.NoError(t, finished.err)
	for index, record := range finished.execution.Records {
		assert.Equal(t, inputs[index].Reference, record.Input)
	}
	assert.EqualValues(t, 2, maximum.Load())
	assert.EqualValues(t, len(inputs), calls.Load())
	for _, reader := range readers {
		_, err := reader.Read(make([]byte, 1))
		require.Error(t, err, "caller-owned binary reader must close after Analyze")
	}
}

func TestExecutionCancellationStopsPendingJobsAndSavesReport(t *testing.T) {
	inputs := discoverFiles(t, "a.pdf", "b.pdf", "c.pdf")
	reportPath := filepath.Join(testutil.TempDir(t), "report.json")
	plan := planWithoutSavedResult(t, inputs, OutputOptions{
		Existing: "error", Directory: testutil.TempDir(t), Report: reportPath,
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	client := fakeAnalysisClient{analyze: func(
		ctx context.Context, _ cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		calls.Add(1)
		cancel()
		<-ctx.Done()
		return cuclient.AnalyzeResponse{}, ctx.Err()
	}}
	options := runOptions()
	options.Concurrency = 1
	result, err := Execute(ctx, client, plan, options)
	require.ErrorIs(t, err, context.Canceled)
	assert.EqualValues(t, 1, calls.Load())
	require.Len(t, result.Records, 3)
	for _, record := range result.Records {
		assert.Equal(t, "failed", record.Status)
		_, err := os.Stat(*record.Output)
		require.ErrorIs(t, err, fs.ErrNotExist)
	}
	// #nosec G304 -- Reads only this test's private temporary report.
	body, err := os.ReadFile(reportPath)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"failed": 3`)
}

func TestExecutionPartialFailureSkipAndReport(t *testing.T) {
	inputs := discoverFiles(t, "good.pdf", "bad.pdf", "skip.pdf")
	directory := testutil.TempDir(t)
	writeInput(t, directory, "skip.pdf.result.json")
	reportPath := filepath.Join(directory, "report.json")
	plan := planWithoutSavedResult(t, inputs, OutputOptions{
		Existing: "reuse", Directory: directory, Report: reportPath,
	})
	var calls atomic.Int32
	client := fakeAnalysisClient{analyze: func(
		_ context.Context, request cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		calls.Add(1)
		body, readErr := io.ReadAll(request.Input.Body)
		require.NoError(t, readErr)
		if string(body) == "bad.pdf" {
			return cuclient.AnalyzeResponse{}, &cuclient.Error{
				Kind: cuclient.ErrorService, Message: "Invalid document.",
			}
		}
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
	}}
	result, err := Execute(t.Context(), client, plan, runOptions())
	requireCode(t, err, "analysis_failed")
	assert.Contains(t, err.Error(), "1 analysis input(s) failed")
	assert.Contains(t, err.Error(), "Input 2:")
	assert.EqualValues(t, 2, calls.Load())
	require.Len(t, result.Records, 3)
	assert.Equal(t, "analyzed", result.Records[0].Status)
	assert.Equal(t, "failed", result.Records[1].Status)
	assert.Equal(t, "skipped", result.Records[2].Status)
	// #nosec G304 -- Reads only the successful output planned in this test's private directory.
	saved, readErr := os.ReadFile(*result.Records[0].Output)
	require.NoError(t, readErr)
	assert.JSONEq(t, terminal, string(saved))
	// #nosec G304 -- Reads only this test's private temporary report.
	body, err := os.ReadFile(reportPath)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"analyzed": 1`)
	assert.Contains(t, string(body), `"skipped": 1`)
}

func TestExecutionPublicationFailurePreservesTargetAndContinues(t *testing.T) {
	inputs := discoverFiles(t, "a.pdf", "b.pdf", "c.pdf")
	plan := planWithoutSavedResult(t, inputs, OutputOptions{Existing: "error", Directory: testutil.TempDir(t)})
	var calls atomic.Int32
	client := fakeAnalysisClient{analyze: func(
		context.Context, cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		call := calls.Add(1)
		if call <= 2 {
			require.NoError(t, os.WriteFile(*plan.Outputs[call-1].Path, []byte("other writer"), 0o600))
		}
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
	}}
	options := runOptions()
	options.Concurrency = 1
	result, err := Execute(t.Context(), client, plan, options)
	requireCode(t, err, "analysis_failed")
	assert.EqualValues(t, 3, calls.Load())
	assert.Equal(t, "failed", result.Records[0].Status)
	assert.Equal(t, "failed", result.Records[1].Status)
	assert.Equal(t, "write-output", result.Records[0].Stage)
	assert.Contains(t, result.Records[0].Error, localio.QuotePath(*plan.Outputs[0].Path))
	assert.Contains(t, result.Records[0].Error, "file already exists")
	assert.Contains(t, result.Records[0].Error, "--output-dir")
	assert.Equal(t, "write-output", result.Records[1].Stage)
	assert.Contains(t, result.Records[1].Error, localio.QuotePath(*plan.Outputs[1].Path))
	assert.Equal(t, "analyzed", result.Records[2].Status)
	// #nosec G304 -- The result path was planned inside this test's temporary directory.
	body, err := os.ReadFile(*plan.Outputs[0].Path)
	require.NoError(t, err)
	assert.Equal(t, "other writer", string(body))
	// #nosec G304 -- The result path was planned inside this test's private directory.
	body, err = os.ReadFile(*plan.Outputs[1].Path)
	require.NoError(t, err)
	assert.Equal(t, "other writer", string(body))
	// #nosec G304 -- Reads only the report planned inside this test's private directory.
	body, err = os.ReadFile(plan.Report)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"failed": 2`)
	assert.Contains(t, string(body), `"analyzed": 1`)
	reportPath := writeInput(t, testutil.TempDir(t), "report")
	plan = planWithoutSavedResult(t, inputs[:1], OutputOptions{Existing: "error"})
	plan.Report = reportPath
	_, err = Execute(t.Context(), successfulClient(), plan, runOptions())
	requireCode(t, err, "report_write_failed")
	// #nosec G304 -- Reads only this test's private temporary report.
	body, err = os.ReadFile(reportPath)
	require.NoError(t, err)
	assert.Equal(t, "report", string(body))
}

func TestExecutionInvalidResponsesUsageFallbackAndInputReplacement(t *testing.T) {
	inputs := discoverFiles(t, "a.pdf")
	plan := planWithoutSavedResult(t, inputs, OutputOptions{Existing: "error"})
	var err error
	for _, raw := range []string{"invalid", "null", `{}`, `{"result":null}`, `{"result":[]}`} {
		client := fakeAnalysisClient{analyze: func(
			context.Context, cuclient.AnalyzeRequest,
		) (cuclient.AnalyzeResponse, error) {
			return cuclient.AnalyzeResponse{JSON: json.RawMessage(raw)}, nil
		}}
		result, err := Execute(t.Context(), client, plan, runOptions())
		requireCode(t, err, "analysis_failed")
		assert.Contains(t, result.Records[0].Error, "invalid complete analysis response")
	}
	client := fakeAnalysisClient{analyze: func(context.Context, cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(`{"result":{}}`),
			Usage: &cuclient.Usage{AudioHours: new(0.0)}}, nil
	}}
	result, err := Execute(t.Context(), client, plan, runOptions())
	require.NoError(t, err)
	assert.JSONEq(t, `{"audioHours":0}`, string(result.Records[0].Usage))
	replacement := writeInput(t, filepath.Dir(inputs[0].Path), "replacement")
	require.NoError(t, os.Rename(replacement, inputs[0].Path))
	result, err = Execute(t.Context(), successfulClient(), plan, runOptions())
	requireCode(t, err, "analysis_failed")
	assert.Contains(t, result.Records[0].Error, "changed after discovery")
}

func TestExecutionLLMFileAndAbsentUsage(t *testing.T) {
	inputs := discoverFiles(t, "a.pdf")
	plan := planWithoutSavedResult(t, inputs, OutputOptions{
		Existing: "error", Directory: testutil.TempDir(t), LLMInput: true,
	})
	options := runOptions()
	options.Usage = false
	result, err := Execute(t.Context(), successfulClient(), plan, options)
	require.NoError(t, err)
	assert.Empty(t, result.Records[0].Usage)
	// #nosec G304 -- The result path was planned inside this test's temporary directory.
	body, err := os.ReadFile(*plan.Outputs[0].Path)
	require.NoError(t, err)
	golden, err := os.ReadFile("testdata/llm.txt")
	require.NoError(t, err)
	assert.Equal(t, strings.TrimSuffix(string(golden), "\n"), string(body))
}

func TestSafeDiagnostic(t *testing.T) {
	assert.Equal(t, "Analysis timed out.", safeDiagnostic(context.DeadlineExceeded))
	assert.NotContains(t, safeDiagnostic(fmt.Errorf("token secret")), "secret")
	assert.Equal(t, "[invalid URL]", RedactURL("https://["))
	assert.Equal(t, "https://example.com/甲乙?REDACTED",
		RedactURL("https://user:private@example.com/甲乙?sig=private#fragment"))
	assert.Equal(t, "https://example.com", RedactURL("https://user:private@example.com#fragment"))
	assert.Equal(t, "https://example.com/a", RedactURL("https://example.com/a?#fragment"))
}

func TestFilesystemDiagnosticPreservesWrappedPublicationContext(t *testing.T) {
	assert.Equal(t, "wrapped permission denied", fsDiagnostic(fmt.Errorf("wrapped %w", fs.ErrPermission)).Error())

	err := fmt.Errorf("saved result but index completion failed: %w", &fs.PathError{
		Op: "write", Path: "/private/index.json", Err: fs.ErrPermission,
	})
	message := fsDiagnostic(err).Error()
	assert.Contains(t, message, "saved result but index completion failed")
	assert.Contains(t, message, "permission denied")
	assert.NotContains(t, message, "/private/index.json")

	linkErr := fmt.Errorf("output publication failed: %w", &os.LinkError{
		Op: "link", Old: "/private/staging/result", New: "/private/output/result", Err: fs.ErrPermission,
	})
	message = fsDiagnostic(linkErr).Error()
	assert.Contains(t, message, "output publication failed")
	assert.Contains(t, message, "permission denied")
	assert.NotContains(t, message, "/private/staging/result")
	assert.NotContains(t, message, "/private/output/result")
}

func TestExecutionValidationAndPreview(t *testing.T) {
	inputs := discoverFiles(t, "a.pdf")
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		Existing: "error", NoResult: true, DryRun: true,
	})
	require.NoError(t, err)
	preview, err := plan.PreviewResults("analyzer")
	require.NoError(t, err)
	assert.Equal(t, DryRun{DryRun: true, Analyzer: "analyzer", Outputs: []DryRunOutput{
		{Input: inputs[0].Reference, Status: "analyzed"},
	}}, preview)
	for _, test := range []struct {
		name    string
		options RunOptions
		code    string
	}{
		{"analyzer", RunOptions{Concurrency: 1, Mode: cuclient.AnalysisModeAsync}, "invalid_analyzer_id"},
		{"concurrency", RunOptions{Analyzer: "valid", Mode: cuclient.AnalysisModeAsync}, "invalid_concurrency"},
		{"mode", RunOptions{Analyzer: "valid", Concurrency: 1}, "invalid_analysis_mode"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := Execute(t.Context(), successfulClient(), plan, test.options)
			requireCode(t, err, test.code)
		})
	}
	_, err = Execute(t.Context(), successfulClient(), Plan{}, runOptions())
	requireCode(t, err, "empty_inputs")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = Execute(ctx, successfulClient(), plan, runOptions())
	require.ErrorIs(t, err, context.Canceled)
	require.Error(t, savePayload(filepath.Join(testutil.TempDir(t), "out"), make(chan int), false))
	inputs[0].Path += ".missing"
	_, _, err = analyzeOne(t.Context(), successfulClient(), inputs[0], false, runOptions())
	requireCode(t, err, "input_read_failed")
	_, _, err = analyzeOne(ctx, successfulClient(), inputs[0], false, runOptions())
	require.ErrorIs(t, err, context.Canceled)
}

func TestDiscoverySpecialPathsAndInvalidGlob(t *testing.T) {
	assert.False(t, isURL(`C:\folder\file.pdf`))
	assert.False(t, isURL(`C:/folder/file.pdf`))
	assert.True(t, isURL("http:missing-file"))
	assert.True(t, isURL("https://example.com/a"))
	if runtime.GOOS != "windows" {
		path := writeInput(t, testutil.TempDir(t), "http:local-file.pdf")
		assert.False(t, isURL(path))
	}
	_, err := Discover(t.Context(), InputOptions{Files: []string{""}})
	requireCode(t, err, "empty_input")
	_, err = globPattern("[z-a]")
	requireCode(t, err, "invalid_pattern")
}
