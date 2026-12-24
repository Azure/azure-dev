// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package analysis

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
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

func TestPlanResultsUsesRelativePathsAndRejectsConflictingDestinations(t *testing.T) {
	inputs := discoverFiles(t, "one/a.pdf", "two/a.pdf")
	inputs[0].Relative = filepath.Join("one", "a.pdf")
	inputs[1].Relative = filepath.Join("two", "a.pdf")
	directory := filepath.Join(testutil.TempDir(t), "not-created")
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		Existing: "error", Directory: directory,
	})
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(directory, "one", "a.pdf.result.json"), *plan.Outputs[0].Path)
	assert.Equal(t, filepath.Join(directory, "one", "a.pdf.result.json"), *plan.targets[0].resultPath)
	assert.Equal(t, filepath.Join(directory, "two", "a.pdf.result.json"), *plan.Outputs[1].Path)
	assert.Equal(t, filepath.Join(directory, "two", "a.pdf.result.json"), *plan.targets[1].resultPath)

	inputs[1].Relative = inputs[0].Relative
	plan, err = PlanResults(t.Context(), inputs, ResultOptions{
		Existing: "error", Directory: directory,
	})
	require.NoError(t, err)
	require.ErrorContains(t, plan.targets[0].err, "conflict")
	require.ErrorContains(t, plan.targets[1].err, "conflict")
	_, err = os.Stat(directory)
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestFoldedDestinationsUseTheirParentCaseSemantics(t *testing.T) {
	root := testutil.TempDir(t)
	for _, tc := range []struct {
		name, a, b          string
		caseSensitiveParent string
		want                bool
	}{
		{"absent filenames on insensitive storage", "same/result.json", "same/RESULT.json", "", true},
		{"absent filenames on sensitive storage", "same/result.json", "same/RESULT.json", "same", false},
		{"absent directories on insensitive storage", "dir/result.json", "DIR/result.json", "", true},
		{"missing component aliases an ancestor file", "dir/result.json", "DIR/RESULT.json/nested", "", true},
		{"case changes in mixed-volume paths", "dir/result.json", "DIR/RESULT.json", "dir", false},
		{"different leaf", "dir/result.json", "DIR/output.json", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := filepath.Join(root, filepath.FromSlash(tc.a)), filepath.Join(root, filepath.FromSlash(tc.b))
			got := pathComponentsOverlap(a, b, false, false, func(dir string) localio.NameSemantics {
				// Both spellings resolve to the same parent on the simulated
				// case-insensitive ancestor.
				return localio.NameSemantics{
					CaseDistinct: tc.caseSensitiveParent != "" &&
						strings.EqualFold(dir, filepath.Join(root, tc.caseSensitiveParent)),
				}
			})
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCaseFoldedAbsentLocalDestinations(t *testing.T) {
	// Obtain independent read-only evidence during planning: only the test setup
	// writes a witness file, then removes it before either of the actual checks.
	dir := testutil.TempDir(t)
	t.Chdir(dir)
	require.NoError(t, localio.Write("CaseWitness", []byte("test"), false))
	_, statErr := os.Stat("cASEwITNESS")
	require.True(t, statErr == nil || errors.Is(statErr, fs.ErrNotExist), "%v", statErr)
	require.NoError(t, os.Remove("CaseWitness"))
	sensitive := localio.DirectoryNameSemantics(dir).CaseDistinct
	t.Logf("case-distinct outputs supported in test directory: %t", sensitive)
	if sensitive {
		require.ErrorIs(t, statErr, fs.ErrNotExist)
	}
	input := discoverFiles(t, "input.pdf")
	opts := ResultOptions{
		Existing: "reanalyze", File: filepath.Join("missing", "RESULT.json"), LLMInput: true,
		ResultFile: filepath.Join("missing", "result.json"),
		DryRun:     true,
	}
	plan, err := PlanResults(t.Context(), input, opts)
	require.NoError(t, err)
	preview, err := plan.PreviewResults(runOptions().Analyzer)
	require.NoError(t, err)
	require.Len(t, preview.Outputs, 1)
	assert.NoDirExists(t, "missing")
	if sensitive {
		assert.Equal(t, "analyzed", preview.Outputs[0].Status)
	} else {
		assert.Equal(t, "failed", preview.Outputs[0].Status)
		assert.Contains(t, preview.Outputs[0].Error, "conflict")
	}

	opts.DryRun = false
	plan, err = PlanResults(t.Context(), input, opts)
	require.NoError(t, err)
	var calls int
	execution, err := Execute(t.Context(), fakeAnalysisClient{analyze: func(
		context.Context, cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		calls++
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
	}}, plan, runOptions())
	if !sensitive {
		require.ErrorContains(t, err, "conflict")
		assert.Zero(t, calls)
		assert.NoDirExists(t, "missing")
		return
	}
	require.NoError(t, err)
	require.Len(t, execution.Records, 1)
	assert.Equal(t, "analyzed", execution.Records[0].Status)
	assert.Equal(t, 1, calls)
	body, err := localio.Read(opts.ResultFile)
	require.NoError(t, err)
	assert.JSONEq(t, terminal, string(body))
	body, err = localio.Read(opts.File)
	require.NoError(t, err)
	assert.False(t, json.Valid(body), "case-distinct Markdown output must not overwrite saved JSON")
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
				Existing: "error", Directory: directory, LLMInput: test.llmInput,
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

func TestNoResultJSONCaseFoldedLocalOutputNames(t *testing.T) {
	inputs := discoverFiles(t, filepath.Join("north", "invoice.pdf"), filepath.Join("south", "INVOICE.pdf"))
	directory := filepath.Join(testutil.TempDir(t), "out")
	want := make(map[string]string, len(inputs))
	for _, input := range inputs {
		name := input.Relative
		if !localio.DirectoryNameSemantics(directory).CaseDistinct {
			digest := sha256.Sum256([]byte(input.Reference))
			name += "." + hex.EncodeToString(digest[:])[:8]
		}
		want[input.Reference] = filepath.Join(directory, name+resultJSONSuffix)
	}
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		Existing: "error", Directory: directory,
		NoResult: true,
		DryRun:   true,
	})
	require.NoError(t, err)
	assertNoResultOutputNames(t, plan, want)
	assert.NoDirExists(t, directory)
}

func TestNoResultJSONCollisionHashFallback(t *testing.T) {
	digest := sha256.Sum256([]byte("a"))
	hash := hex.EncodeToString(digest[:])
	for _, reserved := range []int{1, 7, 8} {
		t.Run(strconv.Itoa(reserved), func(t *testing.T) {
			directory := filepath.Join(testutil.TempDir(t), "out")
			inputs := []Input{
				{Path: "a", Reference: "a", Relative: "document.pdf"},
				{Path: "b", Reference: "b", Relative: "document.pdf"},
			}
			for n := range reserved {
				name := "reserved-" + strconv.Itoa(n)
				inputs = append(inputs, Input{Path: name, Reference: name, Relative: "document.pdf." + hash[:8*(n+1)]})
			}
			plan, err := PlanResults(t.Context(), inputs, ResultOptions{
				Existing: "error", Directory: directory,
				NoResult: true,
				DryRun:   true,
			})
			if reserved == 8 {
				requireCode(t, err, "output_collision")
			} else {
				require.NoError(t, err)
				require.NotNil(t, plan.Outputs[0].Path)
				assert.Equal(t, "document.pdf."+hash[:8*(reserved+1)]+resultJSONSuffix, filepath.Base(*plan.Outputs[0].Path))
				assert.NoError(t, plan.targets[0].err)
			}
			assert.NoDirExists(t, directory)
		})
	}
}

func TestNoResultJSONCollisionClipsUTF8Names(t *testing.T) {
	for _, suffix := range []string{resultJSONSuffix, ".result.md"} {
		t.Run(suffix, func(t *testing.T) {
			name := strings.Repeat("\u754c", 80)
			inputs := []Input{
				{Path: "a", Reference: "a", Relative: name},
				{Path: "b", Reference: "b", Relative: name},
			}
			directory := filepath.Join(testutil.TempDir(t), "out")
			plan, err := PlanResults(t.Context(), inputs, ResultOptions{
				Existing: "error", Directory: directory, LLMInput: suffix == ".result.md",
				NoResult: true,
				DryRun:   true,
			})
			require.NoError(t, err)
			want := make(map[string]string, len(inputs))
			for _, input := range inputs {
				digest := sha256.Sum256([]byte(input.Reference))
				tail := "." + hex.EncodeToString(digest[:])[:8] + suffix
				want[input.Reference] = filepath.Join(directory, strings.Repeat("\u754c", (240-len(tail))/3)+tail)
			}
			assertNoResultOutputNames(t, plan, want)
			assert.NoDirExists(t, directory)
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
		Existing: "error", Directory: filepath.Join(workDir, "out"), LLMInput: true,
		NoResult: true,
	})
	require.NoError(t, err)
	for _, target := range plan.targets {
		require.ErrorContains(t, target.err, "conflict")
	}
	assert.Equal(t, *plan.Outputs[0].Path, *plan.Outputs[1].Path)
}

func TestNoResultJSONURLOutputNameByteLimit(t *testing.T) {
	for _, test := range []struct {
		name     string
		llm      bool
		relative string
		wantErr  bool
	}{
		{name: "json at limit", relative: strings.Repeat("界", 76)},
		{name: "json over limit", relative: strings.Repeat("界", 76) + "n", wantErr: true},
		{name: "markdown at limit", llm: true, relative: strings.Repeat("界", 76) + "nn"},
		{name: "markdown over limit", llm: true, relative: strings.Repeat("界", 76) + "nnn", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := Input{
				URL: "https://example.com/input.pdf", Reference: "https://example.com/input.pdf",
				Relative: test.relative,
			}
			plan, err := PlanResults(t.Context(), []Input{input}, ResultOptions{
				Existing: "error", Directory: "out", LLMInput: test.llm,
				NoResult: true,
			})
			if test.wantErr {
				requireCode(t, plan.targets[0].err, "output_name_too_long")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, plan.Outputs[0].Path)
			assert.Len(t, filepath.Base(*plan.Outputs[0].Path), 240)
		})
	}

	t.Run("explicit file is not limited", func(t *testing.T) {
		input := Input{
			URL: "https://example.com/input.pdf", Reference: "https://example.com/input.pdf",
			Relative: strings.Repeat("n", 241),
		}
		plan, err := PlanResults(t.Context(), []Input{input}, ResultOptions{
			Existing: "error", File: "explicit.md",
			NoResult: true,
		})
		require.NoError(t, err)
		require.NotNil(t, plan.Outputs[0].Path)
		assert.Equal(t, "explicit.md", *plan.Outputs[0].Path)
	})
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
		Existing: "error", Directory: filepath.Join(workDir, "out"),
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
		Existing: "error", Directory: filepath.Join(workDir, "out"),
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
		Existing:   "error",
		ResultFile: path,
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
				Existing: "reanalyze", Directory: filepath.Join(workDir, "out"),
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
		Existing: "reanalyze", Directory: filepath.Join(workDir, "out"),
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

func TestConcurrentRunsRecheckResultBeforeAnalyzing(t *testing.T) {
	for _, tt := range []struct {
		name, policy, secondStatus string
		firstURL, secondURL        bool
	}{
		{name: "local/error", policy: "error", secondStatus: "failed"},
		{name: "local/reuse", policy: "reuse", secondStatus: "reused"},
		{name: "local-then-URL", policy: "error", secondStatus: "failed", secondURL: true},
		{name: "URL-then-local", policy: "error", secondStatus: "failed", firstURL: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := testutil.TempDir(t)
			for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "APPDATA"} {
				t.Setenv(name, config)
			}
			wd := testutil.TempDir(t)
			t.Chdir(wd)
			local := discoverFiles(t, "input.pdf")
			remote, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/input.pdf"}})
			require.NoError(t, err)
			firstInputs, secondInputs := local, local
			if tt.firstURL {
				firstInputs = remote
			}
			if tt.secondURL {
				secondInputs = remote
			}
			destination := filepath.Join("new", "nested", "input.result.json")
			first, err := PlanResults(t.Context(), firstInputs, ResultOptions{
				Existing: tt.policy, ResultFile: destination,
			})
			require.NoError(t, err)
			second, err := PlanResults(t.Context(), secondInputs, ResultOptions{
				Existing: tt.policy, ResultFile: filepath.Join(wd, destination),
			})
			require.NoError(t, err)

			options := runOptions()
			saved := strings.Replace(terminal, `"result":{`, `"result":{"analyzerId":"`+
				options.Analyzer+`","apiVersion":"`+options.APIVersion+`",`, 1)
			entered, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			client := fakeAnalysisClient{analyze: func(
				ctx context.Context, _ cuclient.AnalyzeRequest,
			) (cuclient.AnalyzeResponse, error) {
				if calls.Add(1) == 1 {
					close(entered)
				}
				select {
				case <-release:
					return cuclient.AnalyzeResponse{JSON: json.RawMessage(saved)}, nil
				case <-ctx.Done():
					return cuclient.AnalyzeResponse{}, ctx.Err()
				}
			}}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			type outcome struct {
				result Execution
				err    error
			}
			run := func(plan Plan) <-chan outcome {
				done := make(chan outcome, 1)
				go func() {
					result, err := Execute(ctx, client, plan, options)
					done <- outcome{result, err}
				}()
				return done
			}
			firstDone := run(first)
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("first run did not start analysis")
			}
			secondDone := run(second)
			// A waiting run must not reach the service before publication.
			select {
			case result := <-secondDone:
				t.Fatalf("second run finished before the first publication: %v", result.err)
			case <-time.After(100 * time.Millisecond):
			}
			assert.EqualValues(t, 1, calls.Load())
			close(release)
			firstResult, secondResult := <-firstDone, <-secondDone
			require.NoError(t, firstResult.err)
			if tt.policy == "error" {
				require.ErrorContains(t, secondResult.err, "result JSON already exists")
			} else {
				require.NoError(t, secondResult.err)
			}
			assert.Equal(t, "analyzed", firstResult.result.Records[0].Status)
			assert.Equal(t, tt.secondStatus, secondResult.result.Records[0].Status)
			assert.EqualValues(t, 1, calls.Load())
		})
	}
}

func TestURLConcurrentDefaultRunsShareReservationAndAnalysis(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/input.pdf"}})
	require.NoError(t, err)
	options := ResultOptions{
		Existing: "error", Directory: filepath.Join(workDir, "out"),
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
	require.ErrorContains(t, secondResult.err, "result JSON already exists")
	assert.Equal(t, "analyzed", firstResult.result.Records[0].Status)
	assert.Equal(t, "failed", secondResult.result.Records[0].Status)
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
			options := ResultOptions{Existing: "error"}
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
			require.ErrorContains(t, err, "result JSON already exists")
			require.Len(t, result.Records, 1)
			assert.Equal(t, "failed", result.Records[0].Status)
			assert.Equal(t, 1, calls)
		})
	}
}

func TestConcurrentGenericURLsAllocateDistinctSerials(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	options := ResultOptions{
		Existing: "error", Directory: filepath.Join(workDir, "out"),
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
	for _, policy := range []string{"error", "reuse"} {
		t.Run(policy, func(t *testing.T) {
			workDir := testutil.TempDir(t)
			t.Chdir(workDir)
			options := ResultOptions{
				Existing: policy, Directory: filepath.Join(workDir, "out"),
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
		status      string
		want        string
		unwant      string
	}{
		{
			name:   "error on unverified reservation",
			policy: "error",
			want: "; use -f to analyze again; " +
				"to change the default, set CU_ON_EXISTS (policies: azd ai cu env-var --help)",
			unwant: "-u",
		},
		{
			name:   "error on completed result",
			policy: "error", completed: true,
			want: "; use -u to reuse it or -f to analyze again; " +
				"to change the default, set CU_ON_EXISTS (policies: azd ai cu env-var --help)",
		},
		{
			name:   "error on recoverable reservation",
			policy: "error", recoverable: true,
			want: "use -u to finish index recovery if the saved bytes match, or -f to analyze again",
		},
		{
			name:   "reuse renders an indexed result",
			policy: "reuse", completed: true,
			status: "reused",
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
			if test.policy == "error" {
				require.ErrorContains(t, err, "result JSON already exists")
				assert.Equal(t, "failed", status)
				reason = err.Error()
			} else {
				require.NoError(t, err)
				assert.Equal(t, test.status, status)
			}
			assert.Contains(t, reason, test.want)
			if test.unwant != "" {
				assert.NotContains(t, strings.ReplaceAll(reason, localio.QuotePath(resultPath), "<path>"), test.unwant)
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

	status, reason, exists, err := outcomeFor(&Plan{Existing: "reuse", LLMInput: true},
		Output{Path: &output}, resultTarget{resultPath: &result, remote: &remoteTarget{recoverable: true}})
	require.NoError(t, err)
	assert.Equal(t, "skipped", status)
	assert.True(t, exists)
	assert.Contains(t, reason, "requested output already exists")
	assert.NotContains(t, reason, "use -u")
	assert.NotContains(t, reason, "--on-existing reuse")
}

func TestRuntimeURLSerialReportCollisionFailsBeforeAnalysisAndKeepsPaths(t *testing.T) {
	for _, conflict := range []string{"result", "output", "occupied during reservation"} {
		t.Run(conflict, func(t *testing.T) {
			dir := testutil.TempDir(t)
			t.Chdir(dir)
			opts := ResultOptions{
				Existing: "error", Directory: "out", LLMInput: true,
				ResultDirectory: "results",
			}
			inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/input.pdf?id=A"}})
			require.NoError(t, err)
			first, err := PlanResults(t.Context(), inputs, opts)
			require.NoError(t, err)

			require.NoError(t, localio.Write("local.pdf", []byte("local"), false))
			inputs, err = Discover(t.Context(), InputOptions{Positional: []string{
				"local.pdf", "https://example.com/input.pdf?id=B",
			}})
			require.NoError(t, err)
			switch conflict {
			case "result":
				opts.Report = filepath.Join(dir, "results", "example_com_input_1.pdf.result.json")
			case "output":
				opts.Report = filepath.Join("out", "example_com_input_1.pdf.result.md")
			default:
				opts.Report = "report.json"
			}
			second, err := PlanResults(t.Context(), inputs, opts)
			require.NoError(t, err)
			require.NoError(t, second.CheckDestinations())
			_, err = Execute(t.Context(), successfulClient(), first, runOptions())
			require.NoError(t, err)

			wantError := "report path conflicts with " + localio.QuotePath(opts.Report)
			if conflict == "occupied during reservation" {
				wantError = "report file already exists"
				second.targets[1].remote.index.writeFile = func(path string, body []byte, replace bool) error {
					if err := localio.Write(opts.Report, []byte("other writer"), false); err != nil {
						return err
					}
					return localio.Write(path, body, replace)
				}
			}
			var calls atomic.Int32
			client := fakeAnalysisClient{analyze: func(
				context.Context, cuclient.AnalyzeRequest,
			) (cuclient.AnalyzeResponse, error) {
				calls.Add(1)
				return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
			}}
			run := runOptions()
			run.Concurrency = 2
			result, err := Execute(t.Context(), client, second, run)
			require.ErrorContains(t, err, wantError)
			assert.Equal(t, opts.Report, ReportFailurePath(err))
			assert.Empty(t, result.Records, "report failure must precede dispatch")
			assert.Zero(t, calls.Load(), "neither the URL nor the unrelated local input may be analyzed")
			assert.NoFileExists(t, filepath.Join("results", "local.pdf.result.json"))
			assert.NoFileExists(t, filepath.Join("out", "local.pdf.result.md"))
			if conflict == "occupied during reservation" {
				body, err := localio.Read(opts.Report)
				require.NoError(t, err)
				assert.Equal(t, "other writer", string(body))
			} else {
				assert.NoFileExists(t, opts.Report)
			}
			// The invocation-wide abort released the per-URL lock.
			remote := second.targets[1].remote
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			key, err := remote.index.entryKey(ctx, false)
			require.NoError(t, err)
			require.NotEmpty(t, key)
			lock, err := remote.index.lockEntry(ctx, key, remote.source, remote.scope)
			require.NoError(t, err)
			require.NoError(t, lock.Close())
		})
	}
}

func TestReportURLPreflightDoesNotHoldIndexLockDuringServiceWork(t *testing.T) {
	t.Chdir(testutil.TempDir(t))
	makePlan := func(report string, urls ...string) Plan {
		t.Helper()
		inputs, err := Discover(t.Context(), InputOptions{URLs: urls})
		require.NoError(t, err)
		plan, err := PlanResults(t.Context(), inputs, ResultOptions{
			Existing: "error", Directory: "out", Report: report,
		})
		require.NoError(t, err)
		return plan
	}
	const first, second = "https://example.com/a.pdf", "https://example.com/b.pdf"
	forward := makePlan("forward.json", first, second)
	reversed := makePlan("reversed.json", second, first)
	independent := makePlan("independent.json", "https://example.org/c.pdf")

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started, release := make(chan struct{}, 2), make(chan struct{})
	blockedClient := fakeAnalysisClient{analyze: func(
		ctx context.Context, _ cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		select {
		case started <- struct{}{}:
		case <-ctx.Done():
			return cuclient.AnalyzeResponse{}, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return cuclient.AnalyzeResponse{}, ctx.Err()
		case <-release:
			return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
		}
	}}
	run := runOptions()
	run.Concurrency = 2
	results := make(chan error, 2)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	for _, plan := range []Plan{forward, reversed} {
		workers.Go(func() {
			_, err := Execute(ctx, blockedClient, plan, run)
			results <- err
		})
	}
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("overlapping batches with opposite input order must reach service work without deadlocking")
		}
	}
	_, err := Execute(ctx, successfulClient(), independent, runOptions())
	require.NoError(t, err, "a disjoint run in the same index must not wait for service work")
	close(release)
	firstErr, secondErr := <-results, <-results
	if firstErr != nil {
		firstErr, secondErr = secondErr, firstErr
	}
	require.NoError(t, firstErr)
	require.ErrorContains(t, secondErr, "2 analysis input(s) failed")
	assert.Empty(t, started, "the overlapping default batch must not submit duplicate analyzes")
}

func TestURLIndexCapacityBeforeAnalysis(t *testing.T) {
	for _, tc := range []struct {
		name        string
		headroom    int
		replacement bool
		wantAnalyze bool
	}{
		{name: "reservation itself exceeds read limit", headroom: -200},
		{name: "reservation fits but other pending entries need room", headroom: -1},
		{name: "all reservations and digests fit exactly", wantAnalyze: true},
		{name: "old completed entry needs room for replacement digest", headroom: -1, replacement: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testutil.TempDir(t)
			t.Chdir(dir)
			source, err := describeURL("https://example.com/input.pdf")
			require.NoError(t, err)
			inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/input.pdf"}})
			require.NoError(t, err)
			opts := ResultOptions{Existing: "reanalyze",
				ResultFile: filepath.Join(dir, "exact.json")}
			plan, err := PlanResults(t.Context(), inputs, opts)
			require.NoError(t, err)
			remote := plan.targets[0].remote
			require.NotNil(t, remote)
			index := remote.index
			_, err = index.entryKey(t.Context(), true)
			require.NoError(t, err)
			state, key, err := index.load()
			require.NoError(t, err)
			id := urlEntryID(key, source, remote.scope)
			fillerID := resultDigest([]byte("unrelated reservation"))
			filler := urlEntry{Path: filepath.Join(dir, "filler"), Name: "occupied"}
			newResult := []byte(terminal)
			next := urlEntry{Path: opts.ResultFile, Name: source.basename, Expected: resultDigest(newResult)}
			filler.Expected = resultDigest([]byte("unrelated result"))
			state.Entries[id], state.Entries[fillerID] = next, filler
			projected, err := json.Marshal(state)
			require.NoError(t, err)
			filler.Name += strings.Repeat("x", maxURLIndexBytes-len(projected)-tc.headroom)
			if tc.replacement {
				// Simulate older entries with no capacity reserved. The unrelated entry is
				// already at its peak so it is only the field-name growth that would overflow.
				next.Digest, next.Expected = resultDigest([]byte("previous result")), ""
				state.Entries[id] = next
				require.NoError(t, localio.Write(opts.ResultFile, []byte("previous result"), false))
			} else {
				filler.Expected = "" // The other request has not published its digest yet.
				delete(state.Entries, id)
			}
			state.Entries[fillerID] = filler
			oldIndex, err := json.Marshal(state)
			require.NoError(t, err)
			require.NoError(t, localio.Write(index.path, oldIndex, true))
			plan, err = PlanResults(t.Context(), inputs, opts)
			require.NoError(t, err)
			var calls, writes, largestWrite int
			plan.targets[0].remote.index.writeFile = func(path string, body []byte, replace bool) error {
				writes++
				largestWrite = max(largestWrite, len(body))
				assert.LessOrEqual(t, len(body), maxURLIndexBytes)
				return localio.Write(path, body, replace)
			}
			execution, err := Execute(t.Context(), fakeAnalysisClient{analyze: func(
				ctx context.Context, _ cuclient.AnalyzeRequest,
			) (cuclient.AnalyzeResponse, error) {
				calls++
				if tc.wantAnalyze {
					r := urlReservation{index: index, id: fillerID, entry: filler}
					pending := filler
					pending.Expected = resultDigest([]byte("unrelated result"))
					if err := r.setEntry(ctx, pending); err != nil {
						return cuclient.AnalyzeResponse{}, err
					}
				}
				return cuclient.AnalyzeResponse{JSON: newResult}, nil
			}}, plan, runOptions())
			if !tc.wantAnalyze {
				require.ErrorContains(t, err, "URL index exceeds its size limit")
				assert.Zero(t, calls)
				assert.Zero(t, writes)
				body, err := localio.Read(index.path)
				require.NoError(t, err)
				assert.True(t, bytes.Equal(oldIndex, body), "index must be preserved byte for byte")
				if tc.replacement {
					prior, err := localio.Read(opts.ResultFile)
					require.NoError(t, err)
					assert.Equal(t, "previous result", string(prior))
				} else {
					assert.NoFileExists(t, opts.ResultFile)
				}
				return
			}
			require.NoError(t, err)
			require.Len(t, execution.Records, 1)
			assert.Equal(t, "analyzed", execution.Records[0].Status)
			assert.Equal(t, 1, calls)
			assert.Equal(t, 3, writes, "reservation, expected digest and completion")
			assert.Equal(t, maxURLIndexBytes, largestWrite, "simultaneous digest transitions fit the limit")
			later, _, err := index.load()
			require.NoError(t, err)
			saved, err := localio.Read(opts.ResultFile)
			require.NoError(t, err)
			assert.JSONEq(t, string(newResult), string(saved))
			assert.Equal(t, resultDigest(saved), later.Entries[id].Digest)
		})
	}
}

func TestPendingURLReplacementRejectsOldCompletion(t *testing.T) {
	t.Chdir(testutil.TempDir(t))
	inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/input.pdf"}})
	require.NoError(t, err)
	opts := ResultOptions{
		Existing: "error", Directory: "out", LLMInput: true,
		ResultDirectory: "results",
	}
	old := strings.Replace(terminal, `"result":{`, `"result":{"analyzerId":"prebuilt-invoice","apiVersion":"2025-11-01",`, 1)
	replacement := strings.Replace(old, `"Succeeded",`, `"Succeeded","replacement":true,`, 1)
	require.NotEqual(t, old, replacement)
	var calls int
	returnResult := old
	client := fakeAnalysisClient{analyze: func(
		context.Context, cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		calls++
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(returnResult)}, nil
	}}
	run := func(opts ResultOptions) (Execution, error) {
		t.Helper()
		plan, err := PlanResults(t.Context(), inputs, opts)
		require.NoError(t, err)
		return Execute(t.Context(), client, plan, runOptions())
	}
	initial, err := run(opts)
	require.NoError(t, err)
	require.Len(t, initial.Records, 1)
	resultPath, outputPath := *initial.Records[0].ResultPath, *initial.Records[0].Output
	priorOutput, err := localio.Read(outputPath)
	require.NoError(t, err)
	assert.Equal(t, 1, calls)

	opts.Existing = "reanalyze"
	plan, err := PlanResults(t.Context(), inputs, opts)
	require.NoError(t, err)
	index := plan.targets[0].remote.index
	plan.targets[0].remote.index.writeFile = func(path string, data []byte, replace bool) error {
		if err := localio.Write(path, data, replace); err != nil {
			return err
		}
		if bytes.Contains(data, []byte(`"expected_digest"`)) {
			return errors.New("interrupted after recording expected digest")
		}
		return nil
	}
	returnResult = replacement
	_, err = Execute(t.Context(), client, plan, runOptions())
	require.ErrorContains(t, err, "interrupted after recording expected digest")
	assert.Equal(t, 2, calls)
	oldBytes, err := localio.Read(resultPath)
	require.NoError(t, err)
	assert.JSONEq(t, old, string(oldBytes))
	state, key, err := index.load()
	require.NoError(t, err)
	remote := plan.targets[0].remote
	id := urlEntryID(key, remote.source, remote.scope)
	pending := state.Entries[id]
	formattedReplacement, err := json.MarshalIndent(json.RawMessage(replacement), "", "  ")
	require.NoError(t, err)
	formattedReplacement = append(formattedReplacement, '\n')
	assert.Equal(t, resultDigest(formattedReplacement), pending.Expected)
	assert.Empty(t, pending.Digest)

	// Older writers left both digests. The pending one must still take precedence.
	prior := pending
	prior.Digest = resultDigest(oldBytes)
	r := urlReservation{index: index, id: id, entry: pending}
	require.NoError(t, r.setEntry(t.Context(), prior))
	previewPlan, err := PlanResults(t.Context(), inputs, opts)
	require.NoError(t, err)
	preview, err := previewPlan.PreviewResults("prebuilt-invoice")
	require.NoError(t, err)
	require.Len(t, preview.Outputs, 1)
	assert.Equal(t, "failed", preview.Outputs[0].Status)
	_, err = run(opts)
	require.ErrorContains(t, err, "generated output")
	assert.Equal(t, 2, calls, "force may not replace an occupied generated output while pending")

	opts.Existing, opts.Directory = "reuse-only", ""
	_, err = run(opts)
	require.ErrorContains(t, err, "does not match the indexed result fingerprint")
	state, _, err = index.load()
	require.NoError(t, err)
	assert.Equal(t, prior, state.Entries[id], "old bytes cannot complete the pending entry")
	require.NoError(t, localio.Write(resultPath, formattedReplacement, true))
	reused, err := run(opts)
	require.NoError(t, err)
	require.Len(t, reused.Records, 1)
	assert.Equal(t, "reused", reused.Records[0].Status)
	state, _, err = index.load()
	require.NoError(t, err)
	assert.True(t, state.Entries[id].completed())
	assert.Equal(t, resultDigest(formattedReplacement), state.Entries[id].Digest)
	output, err := localio.Read(outputPath)
	require.NoError(t, err)
	assert.Equal(t, priorOutput, output)
	assert.Equal(t, 2, calls, "recovery must not make any additional requests")
}

func TestPendingURLRecoveryRejectsMalformedSavedEnvelopes(t *testing.T) {
	const prefix = `{"status":"Succeeded","result":{"analyzerId":"prebuilt-invoice","apiVersion":"2025-11-01","contents":`
	type testCase struct {
		name, body, want string
		markdown         bool
	}
	cases := []testCase{
		{"malformed contents", prefix + `[42]}}`, "not a complete CU analysis response", false},
		{"wrong result key JSON", strings.Replace(terminal, `"result":`, `"Result":`, 1), "not a complete", false},
		{"wrong result key Markdown", strings.Replace(terminal, `"result":`, `"Result":`, 1), "not a complete", true},
		{"invalid Markdown shape", prefix + `[{"kind":"document","pages":"invalid"}]}}`, "cannot be rendered", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(testutil.TempDir(t))
			inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/input.pdf"}})
			require.NoError(t, err)
			opts := ResultOptions{
				Existing: "error", File: "rendered", LLMInput: tc.markdown,
				ResultFile: "saved.json",
			}
			plan, err := PlanResults(t.Context(), inputs, opts)
			require.NoError(t, err)
			target := plan.targets[0]
			r, err := target.remote.reserve(t.Context(), *target.resultPath, false)
			require.NoError(t, err)
			malformed := []byte(tc.body)
			pending := r.entry
			pending.Expected = resultDigest(malformed)
			require.NoError(t, r.setEntry(t.Context(), pending))
			require.NoError(t, localio.Write(r.entry.Path, malformed, false))
			before, err := localio.Read(r.index.path)
			require.NoError(t, err)

			opts.Existing = "reuse-only"
			plan, err = PlanResults(t.Context(), inputs, opts)
			require.NoError(t, err)
			var calls int
			execution, err := Execute(t.Context(), fakeAnalysisClient{analyze: func(
				context.Context, cuclient.AnalyzeRequest,
			) (cuclient.AnalyzeResponse, error) {
				calls++
				return cuclient.AnalyzeResponse{}, errors.New("unexpected analysis")
			}}, plan, runOptions())
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, "-f/--force")
			require.Len(t, execution.Records, 1)
			assert.Equal(t, "failed", execution.Records[0].Status)
			assert.Zero(t, calls)
			assert.Nil(t, execution.Stream)
			assert.NoFileExists(t, opts.File)
			for path, want := range map[string][]byte{r.index.path: before, r.entry.Path: malformed} {
				after, err := localio.Read(path)
				require.NoError(t, err)
				assert.Equal(t, want, after)
			}
		})
	}
}

func TestRuntimeURLSerialCannotAliasItsGeneratedOutput(t *testing.T) {
	dir := testutil.TempDir(t)
	t.Chdir(dir)
	results := filepath.Join(dir, "results")
	discoverURL := func(value string) []Input {
		t.Helper()
		inputs, err := Discover(t.Context(), InputOptions{URLs: []string{value}})
		require.NoError(t, err)
		return inputs
	}
	first, err := PlanResults(t.Context(), discoverURL("https://example.com/input.pdf?id=A"), ResultOptions{
		Existing: "error", ResultDirectory: results,
	})
	require.NoError(t, err)
	// This directory does not conflict with the unsuffixed serial chosen during planning.
	// It does conflict with the next serial chosen after the first plan publishes its reservation.
	outputDir := filepath.Join(results, "example_com_input_1.pdf.result.json")
	report := filepath.Join(dir, "report.json")
	second, err := PlanResults(t.Context(), discoverURL("https://example.com/input.pdf?id=B"), ResultOptions{
		Existing: "error", Directory: outputDir, Report: report, LLMInput: true,
		ResultDirectory: results,
	})
	require.NoError(t, err)
	require.NoError(t, second.targets[0].err)
	_, err = Execute(t.Context(), successfulClient(), first, runOptions())
	require.NoError(t, err)

	result, err := Execute(t.Context(), fakeAnalysisClient{analyze: func(
		context.Context, cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		t.Error("must not analyze with overlapping destinations")
		return cuclient.AnalyzeResponse{}, errors.New("unexpected analysis")
	}}, second, runOptions())
	requireCode(t, err, "analysis_failed")
	require.Len(t, result.Records, 1)
	record := result.Records[0]
	assert.Contains(t, record.Error, "conflict")
	assert.Empty(t, record.Stage)
	assert.Equal(t, new(outputDir), record.ResultPath)
	assert.Equal(t, new(filepath.Join(outputDir, "example_com_input_1.pdf.result.md")), record.Output)
	assert.NoDirExists(t, outputDir, "preflight must not create the result path as a directory")
}

func TestRuntimeURLSerialConflictsFailBothInputsBeforeDispatch(t *testing.T) {
	for _, conflict := range []string{"both", "result", "output", "result without report"} {
		t.Run(conflict, func(t *testing.T) {
			dir := testutil.TempDir(t)
			t.Chdir(dir)
			opts := ResultOptions{
				Existing: "reanalyze", Directory: "out", LLMInput: true,
				ResultDirectory: "results",
			}
			const stem = "example_com_input_1.pdf"
			inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/input.pdf?id=A"}})
			require.NoError(t, err)
			first, err := PlanResults(t.Context(), inputs, opts)
			require.NoError(t, err)
			local := "conflicting.pdf"
			if conflict == "both" {
				local = stem
			}
			for _, name := range []string{local, "other.pdf"} {
				require.NoError(t, localio.Write(name, []byte(name), false))
			}
			inputs, err = Discover(t.Context(), InputOptions{Positional: []string{
				local, "https://example.com/input.pdf?id=B", "other.pdf",
			}})
			require.NoError(t, err)
			second, err := PlanResults(t.Context(), inputs, opts)
			require.NoError(t, err)
			// Only the indicated destination conflicts. Such overlaps also arise from
			// different destination roots and nested local paths.
			actualResult := filepath.Join(dir, "results", stem+".result.json")
			actualOutput := filepath.Join("out", stem+".result.md")
			switch conflict {
			case "output":
				second.Outputs[0].Path = &actualOutput
			case "result", "result without report":
				second.targets[0].resultPath = &actualResult
			}
			require.NoError(t, validateResultPaths(t.Context(), &second, pathsConflict))
			for _, target := range second.targets {
				require.NoError(t, target.err)
			}
			if conflict == "result without report" {
				// The CLI always selects a batch report. Also check the internal executor
				// does not rely on that to validate the preparation snapshot.
				second.Report = ""
			}
			_, err = Execute(t.Context(), successfulClient(), first, runOptions())
			require.NoError(t, err)

			var calls atomic.Int32
			run := runOptions()
			run.Concurrency = 3
			result, err := Execute(t.Context(), fakeAnalysisClient{analyze: func(
				_ context.Context, request cuclient.AnalyzeRequest,
			) (cuclient.AnalyzeResponse, error) {
				calls.Add(1)
				if request.Input.Body == nil {
					return cuclient.AnalyzeResponse{}, errors.New("unexpected URL analysis")
				}
				body, err := io.ReadAll(request.Input.Body)
				if err != nil {
					return cuclient.AnalyzeResponse{}, err
				}
				assert.Equal(t, "other.pdf", string(body))
				return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
			}}, second, run)
			requireCode(t, err, "analysis_failed")
			require.Len(t, result.Records, 3)
			assert.EqualValues(t, 1, calls.Load())
			for _, record := range result.Records[:2] {
				assert.Equal(t, "failed", record.Status)
				assert.Contains(t, record.Error, "conflict")
				assert.Empty(t, record.Stage)
				assert.NoFileExists(t, *record.ResultPath)
				assert.NoFileExists(t, *record.Output)
			}
			assert.Equal(t, new(actualResult), result.Records[1].ResultPath)
			assert.Equal(t, new(actualOutput), result.Records[1].Output)
			assert.Equal(t, "analyzed", result.Records[2].Status)
			assert.FileExists(t, *result.Records[2].ResultPath)
			assert.FileExists(t, *result.Records[2].Output)
			if second.Report != "" {
				assert.FileExists(t, second.Report)
			}
			remote := second.targets[1].remote
			state, key, err := remote.index.load()
			require.NoError(t, err)
			id := urlEntryID(key, remote.source, remote.scope)
			assert.Equal(t, urlEntry{Path: actualResult, Name: stem}, state.Entries[id])
		})
	}
}

func TestURLMappingCannotOverrideFixedDestinations(t *testing.T) {
	for _, stage := range []string{"planning", "locked reread"} {
		for _, kind := range []string{"exact path casing", "exact output name", "Blob path and name", "Blob name only"} {
			t.Run(stage+"/"+kind, func(t *testing.T) {
				wd := testutil.TempDir(t)
				t.Chdir(wd)
				opts := ResultOptions{
					Existing: "reanalyze", Directory: "out", LLMInput: true,
				}
				source := "https://contosostorage.blob.core.windows.net/invoices/Invoice.pdf"
				blobName := filepath.Join("contosostorage", "invoices", "Invoice.pdf")
				result := filepath.Join(wd, "results", blobName+".result.json")
				output := filepath.Join("out", blobName+".result.md")
				if strings.HasPrefix(kind, "exact") {
					opts.ResultFile = "Chosen.json"
					result = filepath.Join(wd, "Chosen.json")
					output = filepath.Join("out", "contosostorage_blob_core_windows_net_invoices_Invoice.pdf.result.md")
				} else {
					opts.ResultDirectory = "results"
				}
				inputs, err := Discover(t.Context(), InputOptions{URLs: []string{source}})
				require.NoError(t, err)
				plan, err := PlanResults(t.Context(), inputs, opts)
				require.NoError(t, err)
				remote := plan.targets[0].remote
				require.NotNil(t, remote)
				stored := urlEntry{Path: result, Name: remote.name}
				switch kind {
				case "exact path casing":
					stored.Path = filepath.Join(wd, "chosen.json")
				case "Blob path and name":
					stored.Name = filepath.Join("contosostorage", "invoices", "other.pdf")
					stored.Path = filepath.Join(wd, "results", stored.Name+".result.json")
				default:
					stored.Name = filepath.Join("unrelated", "other.pdf")
				}
				err = remote.index.update(t.Context(), true, func(state *urlIndexState, key []byte) error {
					state.Entries[urlEntryID(key, remote.source, remote.scope)] = stored
					return nil
				})
				require.NoError(t, err)
				before, err := localio.Read(remote.index.path)
				require.NoError(t, err)
				if stage == "planning" {
					plan, err = PlanResults(t.Context(), inputs, opts)
					require.NoError(t, err)
				}
				assert.Equal(t, new(result), plan.targets[0].resultPath)
				assert.Equal(t, new(output), plan.Outputs[0].Path)
				var calls int
				execution, err := Execute(t.Context(), fakeAnalysisClient{analyze: func(
					context.Context, cuclient.AnalyzeRequest,
				) (cuclient.AnalyzeResponse, error) {
					calls++
					return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
				}}, plan, runOptions())
				require.Len(t, execution.Records, 1)
				record := execution.Records[0]
				assert.Equal(t, new(result), record.ResultPath)
				assert.Equal(t, new(output), record.Output)
				if kind == "exact output name" {
					require.NoError(t, err)
					assert.Equal(t, 1, calls)
					assert.FileExists(t, result)
					assert.FileExists(t, output)
					assert.NoDirExists(t, filepath.Join("out", "unrelated"))
					return
				}
				require.ErrorContains(t, err, "does not match the selected destination")
				assert.Zero(t, calls)
				assert.Equal(t, "failed", record.Status)
				assert.NoFileExists(t, result)
				assert.NoFileExists(t, stored.Path)
				assert.NoDirExists(t, "out")
				after, err := localio.Read(remote.index.path)
				require.NoError(t, err)
				assert.Equal(t, before, after)
			})
		}
	}
}

func TestUnindexedFixedURLConflictsRetainV2ReportPaths(t *testing.T) {
	for _, exact := range []bool{false, true} {
		label := "blob"
		if exact {
			label = "exact"
		}
		t.Run(label, func(t *testing.T) {
			dir := testutil.TempDir(t)
			t.Chdir(dir)
			const source = "https://contosostorage.blob.core.windows.net/invoices/input.pdf"
			inputs, err := Discover(t.Context(), InputOptions{URLs: []string{source}})
			require.NoError(t, err)
			results, outputDir := filepath.Join(dir, "results"), filepath.Join(dir, "out")
			report := filepath.Join(dir, "report.json")
			opts := ResultOptions{
				Existing: "reanalyze", Directory: outputDir, Report: report, LLMInput: true,
			}
			resultPath := filepath.Join(results, "contosostorage", "invoices", "input.pdf.result.json")
			outputPath := filepath.Join(outputDir, "contosostorage", "invoices", "input.pdf.result.md")
			if exact {
				resultPath = filepath.Join(results, "exact.json")
				outputPath = filepath.Join(outputDir, "contosostorage_blob_core_windows_net_invoices_input.pdf.result.md")
				opts.ResultFile = resultPath
			} else {
				opts.ResultDirectory = results
			}
			require.NoError(t, localio.Write(resultPath, []byte("untracked"), false))
			reuse := opts
			reuse.Existing = "reuse-only"
			reusePlan, err := PlanResults(t.Context(), inputs, reuse)
			require.NoError(t, err)
			require.ErrorIs(t, reusePlan.targets[0].err, errURLDestinationOccupied)
			assert.NotContains(t, reusePlan.targets[0].err.Error(), "--force")

			plan, err := PlanResults(t.Context(), inputs, opts)
			require.NoError(t, err)
			_, err = Execute(t.Context(), fakeAnalysisClient{analyze: func(
				context.Context, cuclient.AnalyzeRequest,
			) (cuclient.AnalyzeResponse, error) {
				t.Error("must not analyze over an unindexed fixed result")
				return cuclient.AnalyzeResponse{}, errors.New("unexpected analysis")
			}}, plan, runOptions())
			requireCode(t, err, "analysis_failed")
			body, err := localio.Read(report)
			require.NoError(t, err)
			var summary resultReport
			require.NoError(t, json.Unmarshal(body, &summary))
			require.Len(t, summary.Results, 1)
			record := summary.Results[0]
			assert.Equal(t, "failed", record.Status)
			assert.Contains(t, record.Error, "move the file")
			assert.Equal(t, new(resultPath), record.ResultPath)
			assert.Equal(t, new(outputPath), record.Output)
			assert.NotContains(t, string(body), `"stage"`)
			body, err = localio.Read(resultPath)
			require.NoError(t, err)
			assert.Equal(t, "untracked", string(body))
		})
	}
}

func TestFailedURLReportUsesRuntimeAllocatedPaths(t *testing.T) {
	workDir := testutil.TempDir(t)
	t.Chdir(workDir)
	options := ResultOptions{
		Existing: "error", Directory: filepath.Join(workDir, "out")}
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

	body, err := localio.Read(report)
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
			options := ResultOptions{
				Existing: "error", Directory: filepath.Join(blocker, "out"), LLMInput: test.llmInput,
				Report: filepath.Join(workDir, "report.json")}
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
				assert.Contains(t, record.Error, localio.QuotePath(*record.ResultPath))
				assert.Contains(t, record.Error, "--no-result-json")
			}
			assert.Contains(t, record.Error, localio.QuotePath(*record.Output))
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
			options := ResultOptions{Existing: "error", Directory: dir, Report: report}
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
	options := ResultOptions{
		Existing: "error", Directory: filepath.Join(workDir, "out"), Report: report,
	}
	plan, err := PlanResults(t.Context(), inputs, options)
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

	wantResult := strings.Replace(terminal, `"result":{`,
		`"result":{"analyzerId":"prebuilt-invoice","apiVersion":"2025-11-01",`, 1)
	var calls atomic.Int32
	client := fakeAnalysisClient{analyze: func(
		context.Context, cuclient.AnalyzeRequest,
	) (cuclient.AnalyzeResponse, error) {
		calls.Add(1)
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(wantResult)}, nil
	}}
	result, err := Execute(t.Context(), client, plan, runOptions())
	requireCode(t, err, "analysis_failed")
	assert.EqualValues(t, 1, calls.Load())
	require.Len(t, result.Records, 1)
	record := result.Records[0]
	assert.Equal(t, "failed", record.Status)
	assert.Equal(t, "save-result-json", record.Stage)
	require.NotNil(t, record.ResultPath)
	assert.Contains(t, record.Error, localio.QuotePath(*record.ResultPath))
	assert.Contains(t, record.Error, "injected index completion failure")

	saved, err := os.ReadFile(*record.ResultPath) // #nosec G304 -- Reads the test's private result.
	require.NoError(t, err)
	assert.JSONEq(t, wantResult, string(saved))
	body, err := os.ReadFile(report) // #nosec G304 -- Reads the test's private report.
	require.NoError(t, err)
	assert.Contains(t, string(body), `"failed": 1`)
	assert.Contains(t, string(body), `"stage": "save-result-json"`)
	encodedPath, err := json.Marshal(*record.ResultPath)
	require.NoError(t, err)
	assert.Contains(t, string(body), string(encodedPath))
	assert.Contains(t, string(body), "injected index completion failure")

	// A mismatched file cannot be recovered; the default policy never reads it.
	require.NoError(t, localio.Write(*record.ResultPath, []byte("different bytes"), true))
	options.Report = ""
	for _, policy := range []string{"error", "reuse", "reuse-only"} {
		options.Existing = policy
		next, err := PlanResults(t.Context(), inputs, options)
		require.NoError(t, err)
		outcome, err := Execute(t.Context(), client, next, runOptions())
		require.Len(t, outcome.Records, 1)
		if policy != "error" {
			require.ErrorContains(t, err, "does not match the indexed result")
		} else {
			require.ErrorContains(t, err, "if the saved bytes match")
			assert.Equal(t, "failed", outcome.Records[0].Status)
		}
		assert.EqualValues(t, 1, calls.Load(), policy)
	}

	require.NoError(t, localio.Write(*record.ResultPath, saved, true))
	retry, err := PlanResults(t.Context(), inputs, options)
	require.NoError(t, err)
	reused, err := Execute(t.Context(), client, retry, runOptions())
	require.NoError(t, err)
	require.Len(t, reused.Records, 1)
	assert.Equal(t, "reused", reused.Records[0].Status)
	state, _, err := index.load()
	require.NoError(t, err)
	for _, entry := range state.Entries {
		assert.Empty(t, entry.Expected)
		assert.Equal(t, resultDigest(saved), entry.Digest)
	}
	assert.EqualValues(t, 1, calls.Load(), "pending recovery does not submit another analyze call")
}
