// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const savedEnvelope = `{"status":"Succeeded","result":{"analyzerId":"prebuilt-image",` +
	`"contents":[{"kind":"image","mimeType":"image/png","markdown":"Picture"}]},` +
	`"usage":{"imageUnits":1},"unknown":true}`

func savedResultFixture(t *testing.T) *analyzeFixture {
	t.Helper()
	f := newAnalyzeFixture(t)
	f.persist = true
	f.client.call = func(context.Context, cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(savedEnvelope)}, nil
	}
	return f
}

func TestAnalyzeLocalSavedResultPolicies(t *testing.T) {
	f := savedResultFixture(t)
	input := schemaFile(t, "input")
	_, _, err := f.execute(t.Context(), input, "-o", "json")
	require.NoError(t, err)
	path := input + ".result.json"
	body, err := os.ReadFile(path) // #nosec G304 -- Reads the test's private saved result.
	require.NoError(t, err)
	assert.Equal(t, savedEnvelope, string(body))
	_, stderr, err := f.execute(t.Context(), input, "-o", "json")
	require.NoError(t, err)
	assert.Contains(t, stderr, strconv.Quote(path))
	assert.Contains(t, stderr, "use -u")

	report := filepath.Join(testutil.TempDir(t), "report.json")
	stdout, stderr, err := f.execute(t.Context(), input, "--on-existing", "skip", "--report-file", report, "--pretty=false")
	require.NoError(t, err)
	assert.Contains(t, stdout, "Picture")
	assert.Contains(t, stderr, "Reused saved result")
	body, err = os.ReadFile(report) // #nosec G304 -- Reads the test's private report.
	require.NoError(t, err)
	assert.Contains(t, string(body), `"reused": 1`)
	assert.NotContains(t, string(body), `"succeeded"`)
	stdout, _, err = f.execute(t.Context(), input, "-u", "-o", "json")
	require.NoError(t, err)
	assert.JSONEq(t, savedEnvelope, stdout)

	for _, tt := range []struct {
		name, data, want string
	}{
		{"invalid", "not-json", "not a complete"},
		{"wrong-analyzer", strings.Replace(savedEnvelope, "prebuilt-image", "prebuilt-invoice", 1), "different analyzer"},
		{"stale", savedEnvelope, "older than the source"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, []byte(tt.data), 0o600))
			if tt.name == "stale" {
				future := time.Now().Add(time.Hour)
				require.NoError(t, os.Chtimes(input, future, future))
			}
			_, _, err := f.execute(t.Context(), input, "--on-existing", "skip")
			require.ErrorContains(t, err, tt.want)
			assert.ErrorContains(t, err, "-f/--force")
			assert.EqualValues(t, 1, f.client.calls.Load())
		})
	}
}

func TestAnalyzeLocalReuseRejectsMissingInvalidAndStaleResults(t *testing.T) {
	for _, test := range []struct {
		name, data, want string
		stale            bool
	}{
		{name: "missing", want: "no saved result JSON"},
		{name: "invalid", data: "not-json", want: "not a complete"},
		{
			name: "wrong analyzer",
			data: strings.Replace(savedEnvelope, "prebuilt-image", "prebuilt-invoice", 1),
			want: "different analyzer",
		},
		{name: "stale", data: savedEnvelope, want: "older than the source", stale: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := savedResultFixture(t)
			input := schemaFile(t, "input")
			if test.data != "" {
				require.NoError(t, os.WriteFile(input+".result.json", []byte(test.data), 0o600))
			}
			if test.stale {
				future := time.Now().Add(time.Hour)
				require.NoError(t, os.Chtimes(input, future, future))
			}
			output := filepath.Join(testutil.TempDir(t), "rendered.json")

			_, _, err := f.execute(t.Context(), input, "--reuse", "--output-file", output)
			require.ErrorContains(t, err, test.want)
			assert.ErrorContains(t, err, "-f")
			assert.Zero(t, f.client.calls.Load())
			assert.NoFileExists(t, output)
		})
	}
}

func TestAnalyzeForceURLGeneratedOutput(t *testing.T) {
	f := savedResultFixture(t)
	dir := testutil.TempDir(t)
	const source = "https://example.com/invoice.pdf"
	path := filepath.Join(dir, "example_com_invoice.pdf.result.md")
	require.NoError(t, os.WriteFile(path, []byte("occupied"), 0o600))

	_, _, err := f.execute(t.Context(), source, "-d", dir, "-f")
	require.ErrorContains(t, err, "generated output")
	assert.Zero(t, f.client.calls.Load())
	assert.NoFileExists(t, filepath.Join(dir, "example_com_invoice_1.pdf.result.md"))

	alternate := testutil.TempDir(t)
	_, _, err = f.execute(t.Context(), source, "-d", alternate)
	require.NoError(t, err)
	_, _, err = f.execute(t.Context(), source, "-d", dir, "--force")
	require.NoError(t, err)
	body, err := os.ReadFile(path) // #nosec G304 -- Reads from the test's private directory.
	require.NoError(t, err)
	assert.Contains(t, string(body), "Picture")
	assert.EqualValues(t, 2, f.client.calls.Load())
}

func TestAnalyzeForceReplacesUnverifiedReservedResultAfterSuccess(t *testing.T) {
	f := savedResultFixture(t)
	const source = "https://example.com/invoice.pdf"
	path := filepath.Join(testutil.TempDir(t), "saved.json")
	analyze := f.client.call
	f.client.call = func(context.Context, cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
		return cuclient.AnalyzeResponse{}, errors.New("analysis unavailable")
	}
	_, _, err := f.execute(t.Context(), source, "--result-json-file", path)
	require.ErrorContains(t, err, "check the input, authentication, and service availability")
	require.NoError(t, os.WriteFile(path, []byte("unverified result"), 0o600))

	_, stderr, err := f.execute(t.Context(), source, "--result-json-file", path, "--force")
	require.ErrorContains(t, err, "check the input, authentication, and service availability")
	assert.NotContains(t, stderr, "Replaced unverified")
	body, err := os.ReadFile(path) // #nosec G304 -- Reads from the test's private directory.
	require.NoError(t, err)
	assert.Equal(t, "unverified result", string(body))

	f.client.call = analyze
	stdout, stderr, err := f.execute(t.Context(), source, "--result-json-file", path, "--force", "-o", "json")
	require.NoError(t, err)
	assert.JSONEq(t, savedEnvelope, stdout)
	assert.Contains(t, stderr, "Warning: Replaced unverified URL result")
	assert.Contains(t, stderr, filepath.Base(path))
	stdout, _, err = f.execute(t.Context(), source, "--result-json-file", path, "--reuse", "-o", "json")
	require.NoError(t, err)
	assert.JSONEq(t, savedEnvelope, stdout)
	assert.EqualValues(t, 3, f.client.calls.Load())
}

func TestAnalyzeHelpShowsReuse(t *testing.T) {
	f := savedResultFixture(t)
	stdout, _, err := f.execute(t.Context(), "--help")
	require.NoError(t, err)
	assert.Contains(t, stdout, "-u, --reuse")
	assert.Contains(t, stdout, "URL results require an explicit command-line policy")
	assert.Contains(t, stdout, "does not control service-side cache reuse")
}

func TestAnalyzeRejectsURLUserInfoWithoutDisclosingIt(t *testing.T) {
	f := savedResultFixture(t)
	sourceURL := url.URL{
		Scheme: "https", User: url.UserPassword("private-user", "private-password"),
		Host: "example.com", Path: "/input.pdf", RawQuery: "sig=private-query", Fragment: "private-fragment",
	}
	source := sourceURL.String()
	stdout, stderr, err := f.execute(t.Context(), source)
	require.Error(t, err)
	assert.NotContains(t, stdout+stderr+err.Error(), "private-")
	assert.Zero(t, f.client.calls.Load())
	assert.NoDirExists(t, "cu-results")
}

func TestAnalyzeURLBatchRequiresOutputDirectoryForWholeInvocation(t *testing.T) {
	for _, test := range []struct {
		name       string
		flags      []string
		checkSaved bool
	}{
		{name: "default"},
		{name: "result directory", flags: []string{"--result-json-dir", "saved"}, checkSaved: true},
		{name: "opt out", flags: []string{"--no-result-json"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := savedResultFixture(t)
			local := schemaFile(t, "local")
			report := filepath.Join(testutil.TempDir(t), "report.json")
			args := []string{local, "https://example.com/remote.pdf", "--report-file", report}
			args = append(args, test.flags...)

			_, _, err := f.execute(t.Context(), args...)
			require.ErrorContains(t, err, "--output-dir")
			assert.Zero(t, f.opens)
			assert.Zero(t, f.client.calls.Load())
			assert.NoFileExists(t, local+".result.json")
			assert.NoDirExists(t, "cu-results")
			assert.NoFileExists(t, report)
			if test.checkSaved {
				assert.NoDirExists(t, "saved")
			}
		})
	}
}

func TestAnalyzeReportOmitsUnavailableUsage(t *testing.T) {
	for _, test := range []struct {
		name, usage string
		present     bool
	}{
		{name: "absent"},
		{name: "null", usage: `,"usage":null`},
		{name: "zero values", usage: `,"usage":{"tokens":0}`, present: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := savedResultFixture(t)
			f.client.call = func(context.Context, cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
				response := `{"result":{"analyzerId":"prebuilt-image","contents":[]}` + test.usage + `}`
				return cuclient.AnalyzeResponse{JSON: json.RawMessage(response)}, nil
			}
			input := schemaFile(t, "input")
			report := filepath.Join(testutil.TempDir(t), "report.json")
			_, _, err := f.execute(t.Context(), input, "--usage", "--report-file", report, "-o", "json")
			require.NoError(t, err)

			body, err := os.ReadFile(report) // #nosec G304 -- Reads the test's private report.
			require.NoError(t, err)
			var decoded struct {
				Results []map[string]json.RawMessage `json:"results"`
			}
			require.NoError(t, json.Unmarshal(body, &decoded))
			require.Len(t, decoded.Results, 1)
			usage, found := decoded.Results[0]["usage"]
			assert.Equal(t, test.present, found)
			if test.present {
				assert.JSONEq(t, `{"tokens":0}`, string(usage))
			}
		})
	}
}

func TestAnalyzeIndexedURLBatchAndExplicitReuse(t *testing.T) {
	f := savedResultFixture(t)
	dir := testutil.TempDir(t)
	const first = "https://example.com/invoice.pdf?sig=private-A#private-fragment"
	const second = "https://example.com/invoice.pdf?sig=private-B"
	_, _, err := f.execute(t.Context(), first, second, "-o", "json", "-d", dir)
	require.NoError(t, err)
	for _, name := range []string{"example_com_invoice.pdf.result.json", "example_com_invoice_1.pdf.result.json"} {
		body, err := os.ReadFile(filepath.Join(dir, name)) // #nosec G304 -- Reads a fixed test file.
		require.NoError(t, err)
		assert.JSONEq(t, savedEnvelope, string(body))
	}
	reports, err := filepath.Glob(filepath.Join(dir, "cu-analyze-report-*.json"))
	require.NoError(t, err)
	require.Len(t, reports, 1)
	report, err := os.ReadFile(reports[0]) // #nosec G304 -- Reads the report in the test directory.
	require.NoError(t, err)
	assert.Contains(t, string(report), `"analyzed": 2`)
	assert.NotContains(t, string(report), "private-")
	index, err := os.ReadFile(filepath.Join("cu-results", ".cu-url-index.json"))
	require.NoError(t, err)
	assert.NotContains(t, string(index), "private-")

	stdout, stderr, err := f.execute(t.Context(), second, "-u", "--result-json-dir", dir, "-o", "json")
	require.NoError(t, err)
	assert.JSONEq(t, savedEnvelope, stdout)
	assert.Contains(t, stderr, "example_com_invoice_1.pdf.result.json")
	assert.Contains(t, stderr, "freshness was not checked")
	t.Setenv("CU_ON_EXISTS", "reuse")
	_, _, err = f.execute(t.Context(), second, "--result-json-dir", dir)
	require.ErrorContains(t, err, "pass -u explicitly")
	_, _, err = f.execute(t.Context(), "https://example.com/invoice.pdf?sig=different", "-u", "--result-json-dir", dir)
	require.ErrorContains(t, err, "no indexed URL result")
	assert.EqualValues(t, 2, f.client.calls.Load())
}

func TestAnalyzeDefaultReportDirectoryPrecedence(t *testing.T) {
	for _, test := range []struct {
		name       string
		outputDir  bool
		resultDir  bool
		wantOutput string
	}{
		{name: "output directory takes precedence", outputDir: true, resultDir: true, wantOutput: "output"},
		{name: "result directory only", resultDir: true, wantOutput: "results"},
		{name: "working directory default", wantOutput: "."},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := savedResultFixture(t)
			workDir, err := os.Getwd()
			require.NoError(t, err)
			inputDir := testutil.TempDir(t)
			for _, name := range []string{"one.pdf", "two.pdf"} {
				require.NoError(t, os.WriteFile(filepath.Join(inputDir, name), []byte("input"), 0o600))
			}
			outputDir := filepath.Join(workDir, "output")
			resultDir := filepath.Join(workDir, "results")
			args := []string{"--source", inputDir}
			if test.outputDir {
				args = append(args, "--output-dir", outputDir)
			}
			if test.resultDir {
				args = append(args, "--result-json-dir", resultDir)
			}

			_, _, err = f.execute(t.Context(), args...)
			require.NoError(t, err)
			assert.EqualValues(t, 2, f.client.calls.Load())

			wantDir := workDir
			switch test.wantOutput {
			case "output":
				wantDir = outputDir
			case "results":
				wantDir = resultDir
			}
			reports, err := filepath.Glob(filepath.Join(wantDir, "cu-analyze-report-*.json"))
			require.NoError(t, err)
			require.Len(t, reports, 1)
			for _, other := range []string{workDir, outputDir, resultDir} {
				if other == wantDir {
					continue
				}
				matches, err := filepath.Glob(filepath.Join(other, "cu-analyze-report-*.json"))
				require.NoError(t, err)
				assert.Empty(t, matches)
			}
		})
	}
}

func TestAnalyzeURLSkipNoticeDistinguishesExistingOutputFromPlannedResult(t *testing.T) {
	f := savedResultFixture(t)
	dir := testutil.TempDir(t)
	workDir, err := os.Getwd()
	require.NoError(t, err)
	const source = "https://example.com/invoice.pdf"
	_, _, err = f.execute(t.Context(), source, "--output-dir", dir)
	require.NoError(t, err)

	result := filepath.Join(workDir, "cu-results", "example_com_invoice.pdf.result.json")
	output := filepath.Join(dir, "example_com_invoice.pdf.result.md")
	require.FileExists(t, output)
	for _, saved := range []bool{true, false} {
		if !saved {
			require.NoError(t, os.Remove(result))
		}
		_, stderr, err := f.execute(t.Context(), source, "--output-dir", dir, "--on-existing", "skip")
		require.NoError(t, err)
		assert.Contains(t, stderr, "requested output already exists")
		assert.Contains(t, stderr, strconv.Quote(output))
		assert.Contains(t, stderr, "planned result JSON path: "+strconv.Quote(result))
		assert.NotContains(t, stderr, "use -u")
		assert.EqualValues(t, 1, f.client.calls.Load())
	}
	assert.NoFileExists(t, result)
}

func TestAnalyzeBlobGeneratedJSONPathStaysSharedOnReanalysis(t *testing.T) {
	f := savedResultFixture(t)
	dir := testutil.TempDir(t)
	const source = "https://contosostorage.blob.core.windows.net/container/nested/invoice.pdf"
	args := []string{
		source, "--output-dir", dir, "--result-json-dir", dir, "-o", "json",
	}

	_, _, err := f.execute(t.Context(), args...)
	require.NoError(t, err)
	expected := filepath.Join(dir, "contosostorage", "container", "nested", "invoice.pdf.result.json")
	assert.FileExists(t, expected)

	_, _, err = f.execute(t.Context(), append(args, "--force")...)
	require.NoError(t, err)
	assert.EqualValues(t, 2, f.client.calls.Load())

	var files []string
	err = filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			files = append(files, path)
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{expected}, files)
}

func TestAnalyzeJSONWritesDistinctOutputAndResultTargets(t *testing.T) {
	f := savedResultFixture(t)
	input := schemaFile(t, "input")
	output := filepath.Join(testutil.TempDir(t), "output.json")
	result := filepath.Join(testutil.TempDir(t), "saved.json")

	_, stderr, err := f.execute(t.Context(), input,
		"--output-file", output, "--result-json-file", result, "-o", "json")
	require.NoError(t, err)
	assert.Empty(t, stderr)
	for _, path := range []string{output, result} {
		body, err := os.ReadFile(path) // #nosec G304 -- Reads the test's private output paths.
		require.NoError(t, err)
		assert.JSONEq(t, savedEnvelope, string(body))
	}
	assert.EqualValues(t, 1, f.client.calls.Load())
}

func TestAnalyzeExistingOutputIsCheckedBeforeSavedResult(t *testing.T) {
	for _, policy := range []string{"skip", "reuse"} {
		t.Run(policy, func(t *testing.T) {
			f := savedResultFixture(t)
			input := schemaFile(t, "input")
			output := schemaFile(t, "already rendered")
			target := schemaFile(t, "saved result target")
			if err := os.Symlink(target, input+".result.json"); err != nil {
				t.Skipf("symlink creation unavailable: %v", err)
			}
			report := filepath.Join(testutil.TempDir(t), "report.json")

			_, stderr, err := f.execute(t.Context(), input, "--output-file", output,
				"--on-existing", policy, "--report-file", report)
			if policy == "skip" {
				require.NoError(t, err)
				assert.Contains(t, stderr, "requested output already exists")
				body, readErr := os.ReadFile(report) // #nosec G304 -- Reads the test's private report.
				require.NoError(t, readErr)
				assert.Contains(t, string(body), `"status": "skipped"`)
			} else {
				require.ErrorContains(t, err, "requested output already exists")
				body, readErr := os.ReadFile(report) // #nosec G304 -- Reads the test's private report.
				require.NoError(t, readErr)
				assert.Contains(t, string(body), `"status": "failed"`)
				assert.Contains(t, string(body), "requested output already exists")
			}
			assert.Zero(t, f.client.calls.Load())
		})
	}
}

func TestAnalyzeReportConflictDryRunStillShowsPlan(t *testing.T) {
	f := savedResultFixture(t)
	input := schemaFile(t, "input")
	report := schemaFile(t, "existing")
	stdout, stderr, err := f.execute(t.Context(), input, "--dry-run", "--report-file", report, "-o", "json")
	require.ErrorContains(t, err, "report file already exists")
	assert.Contains(t, stderr, "schema file.json")
	assert.Contains(t, stdout, `"status": "analyzed"`)
	assert.NoFileExists(t, input+".result.json")
	assert.Zero(t, f.client.calls.Load())
}

func TestAnalyzeDryRunShowsExistingOutput(t *testing.T) {
	f := savedResultFixture(t)
	input := schemaFile(t, "input")
	output := schemaFile(t, "existing output")
	stdout, _, err := f.execute(t.Context(), input, "--output-file", output, "--on-existing", "skip", "--dry-run")
	require.NoError(t, err)
	var preview struct {
		Outputs []struct {
			Exists bool   `json:"exists"`
			Status string `json:"status"`
		} `json:"outputs"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &preview))
	require.Len(t, preview.Outputs, 1)
	assert.True(t, preview.Outputs[0].Exists)
	assert.Equal(t, "skipped", preview.Outputs[0].Status)
	assert.NoFileExists(t, input+".result.json")
	assert.Zero(t, f.client.calls.Load())
}

func TestAnalyzeReportPublicationFailureKeepsResult(t *testing.T) {
	f := savedResultFixture(t)
	input := schemaFile(t, "input")
	report := filepath.Join(testutil.TempDir(t), "report.json")
	analyze := f.client.call
	f.client.call = func(ctx context.Context, request cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
		if err := os.WriteFile(report, []byte("occupied during analysis"), 0o600); err != nil {
			return cuclient.AnalyzeResponse{}, err
		}
		return analyze(ctx, request)
	}
	_, stderr, err := f.execute(t.Context(), input, "--report-file", report, "-o", "json")
	require.ErrorContains(t, err, "Cannot save the analysis report")
	assert.Contains(t, stderr, "report.json")
	saved, err := os.ReadFile(input + ".result.json") // #nosec G304 -- Reads from the test's private directory.
	require.NoError(t, err)
	assert.JSONEq(t, savedEnvelope, string(saved))
	assert.EqualValues(t, 1, f.client.calls.Load())
}
