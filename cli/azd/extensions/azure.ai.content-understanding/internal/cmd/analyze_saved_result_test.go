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
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/localio"
	"azure.ai.content-understanding/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const savedEnvelope = `{"status":"Succeeded","result":{"analyzerId":"prebuilt-image","apiVersion":"2025-11-01",` +
	`"contents":[{"kind":"image","mimeType":"image/png","markdown":"Picture"}]},` +
	`"usage":{"imageUnits":1},"unknown":true}`

func savedResultFixture(t *testing.T) *analyzeFixture {
	t.Helper()
	f := newAnalyzeFixture(t)
	f.persist = true
	f.client.call = func(context.Context, cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(savedEnvelope + " \r\n\n")}, nil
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
	assert.Equal(t, `{
  "status": "Succeeded",
  "result": {
    "analyzerId": "prebuilt-image",
    "apiVersion": "2025-11-01",
    "contents": [
      {
        "kind": "image",
        "mimeType": "image/png",
        "markdown": "Picture"
      }
    ]
  },
  "usage": {
    "imageUnits": 1
  },
  "unknown": true
}`+"\n", string(body))
	conflictReport := filepath.Join(testutil.TempDir(t), "conflict-report.json")
	stdout, _, err := f.execute(t.Context(), input, "-o", "json", "-a", "prebuilt-invoice", "--report-file", conflictReport)
	require.ErrorContains(t, err, "result JSON already exists")
	assert.ErrorContains(t, err, "use -u")
	assert.Empty(t, stdout)
	body, err = os.ReadFile(conflictReport) // #nosec G304 -- Reads the test's private report.
	require.NoError(t, err)
	assert.Contains(t, string(body), `"status": "failed"`)
	assert.Contains(t, string(body), "result JSON already exists")
	assert.Contains(t, string(body), "use -u")
	assert.EqualValues(t, 1, f.client.calls.Load())

	report := filepath.Join(testutil.TempDir(t), "report.json")
	stdout, stderr, err := f.execute(t.Context(), input, "--on-existing", "reuse", "--report-file", report, "--pretty=false")
	require.NoError(t, err)
	assert.Contains(t, stdout, "Picture")
	assert.Contains(t, stderr, "Reused saved result")
	body, err = os.ReadFile(report) // #nosec G304 -- Reads the test's private report.
	require.NoError(t, err)
	assert.Contains(t, string(body), `"reused": 1`)
	assert.NotContains(t, string(body), `"succeeded"`)
	stdout, stderr, err = f.execute(t.Context(), input, "-u", "-o", "json")
	require.NoError(t, err)
	assert.Empty(t, stdout, "reused JSON stays in the saved file")
	assert.Contains(t, stderr, "Reused saved result "+localio.QuotePath(path))

	for _, tt := range []struct {
		name, data, want string
	}{
		{"invalid", "not-json", "not a complete"},
		{"incomplete", strings.Replace(savedEnvelope, `"Succeeded"`, `"Running"`, 1), "not a complete"},
		{"wrong-analyzer", strings.Replace(savedEnvelope, "prebuilt-image", "prebuilt-invoice", 1), "different analyzer"},
		{"stale", savedEnvelope, "older than the source"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, []byte(tt.data), 0o600))
			if tt.name == "stale" {
				future := time.Now().Add(time.Hour)
				require.NoError(t, os.Chtimes(input, future, future))
			}
			_, _, err := f.execute(t.Context(), input, "--on-existing", "reuse")
			require.ErrorContains(t, err, tt.want)
			assert.ErrorContains(t, err, "-f/--force")
			assert.EqualValues(t, 1, f.client.calls.Load())
		})
	}
}

func TestAnalyzeReusedMarkdownLabelsHistoricalUsage(t *testing.T) {
	f := savedResultFixture(t)
	input := schemaFile(t, "input")
	const note = "usageNote: Usage from the original analysis; no new analysis request was sent."
	stdout, _, err := f.execute(t.Context(), input, "--usage", "--pretty=false")
	require.NoError(t, err)
	assert.Contains(t, stdout, "imageUnits: 1")
	assert.NotContains(t, stdout, "usageNote")

	stdout, _, err = f.execute(t.Context(), input, "-u", "--pretty=false")
	require.NoError(t, err)
	assert.NotContains(t, stdout, "usageNote")

	output := filepath.Join(testutil.TempDir(t), "reused.md")
	_, _, err = f.execute(t.Context(), input, "-u", "--usage", "--output-file", output)
	require.NoError(t, err)
	body, err := os.ReadFile(output) // #nosec G304 -- Reads the test's private output.
	require.NoError(t, err)
	assert.Contains(t, string(body), "imageUnits: 1\n"+note)

	stdout, _, err = f.execute(t.Context(), input, "-u", "--usage", "-o", "json")
	require.NoError(t, err)
	assert.NotContains(t, stdout, "usageNote")
	assert.EqualValues(t, 1, f.client.calls.Load())
}

func TestAnalyzeLocalReuseRejectsMissingInvalidAndStaleResults(t *testing.T) {
	for _, test := range []struct {
		name, data, want string
		stale            bool
	}{
		{name: "missing", want: "no saved result JSON"},
		{name: "invalid", data: "not-json", want: "not a complete"},
		{name: "failed", data: strings.Replace(savedEnvelope, `"Succeeded"`, `"Failed"`, 1), want: "not a complete"},
		{
			name: "wrong analyzer",
			data: strings.Replace(savedEnvelope, "prebuilt-image", "prebuilt-invoice", 1),
			want: "different analyzer",
		},
		{
			name: "wrong API version",
			data: strings.Replace(savedEnvelope, `"apiVersion":"2025-11-01"`, `"apiVersion":"2026-06-01-preview"`, 1),
			want: "API version 2026-06-01-preview, not the selected 2025-11-01",
		},
		{
			name: "missing API version",
			data: strings.Replace(savedEnvelope, `"apiVersion":"2025-11-01",`, "", 1),
			want: "does not record the API version",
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

			policy := []string{"--reuse"}
			if test.data == "" {
				// Only reuse-only fails on a miss; reuse analyzes instead.
				policy = []string{"--on-existing", "reuse-only"}
			}
			_, _, err := f.execute(t.Context(), append([]string{input, "--output-file", output}, policy...)...)
			require.ErrorContains(t, err, test.want)
			assert.ErrorContains(t, err, "-f")
			assert.Zero(t, f.client.calls.Load())
			assert.NoFileExists(t, output)
		})
	}
}

func TestAnalyzeLocalReuseAnalyzesMissingResult(t *testing.T) {
	f := savedResultFixture(t)
	input := schemaFile(t, "input")
	stdout, stderr, err := f.execute(t.Context(), input, "-u", "-o", "json")
	require.NoError(t, err)
	assert.Empty(t, stdout)
	assert.Equal(t, "SAVED: Result JSON: "+localio.QuotePath(input+".result.json")+"\n", stderr)
	assert.EqualValues(t, 1, f.client.calls.Load())
	assert.FileExists(t, input+".result.json")

	_, stderr, err = f.execute(t.Context(), input, "-u", "-o", "json")
	require.NoError(t, err)
	assert.Contains(t, stderr, "Reused saved result")
	assert.EqualValues(t, 1, f.client.calls.Load())
}

func TestAnalyzePrintsSavedJSONPathSeparatelyFromMarkdown(t *testing.T) {
	for _, save := range []bool{true, false} {
		t.Run(strconv.FormatBool(save), func(t *testing.T) {
			f := savedResultFixture(t)
			input := schemaFile(t, "input with spaces")
			result := input + ".result.json"
			args := []string{input, "--pretty=false"}
			if !save {
				args = append(args, "--no-result-json")
			}
			stdout, stderr, err := f.execute(t.Context(), args...)
			require.NoError(t, err)
			assert.Contains(t, stdout, "Picture")
			assert.NotContains(t, stdout, "SAVED:")
			if save {
				assert.Contains(t, stderr, "SAVED:")
				assert.Contains(t, stderr, "Result JSON: "+localio.QuotePath(result))
				assert.FileExists(t, result)
			} else {
				assert.NotContains(t, stderr, "SAVED:")
				assert.NoFileExists(t, result)
			}
		})
	}
}

func TestAnalyzeDryRunPredictsReuseWithoutValidatingSavedResult(t *testing.T) {
	f := savedResultFixture(t)
	input := schemaFile(t, "input")
	require.NoError(t, os.WriteFile(input+".result.json", []byte(savedEnvelope), 0o600))
	future := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(input, future, future))

	for _, policy := range []string{"reuse", "reuse-only"} {
		t.Run(policy, func(t *testing.T) {
			args := []string{input, "--on-existing", policy, "--output", "json"}
			stdout, _, err := f.execute(t.Context(), append(args, "--dry-run")...)
			require.NoError(t, err)
			var plan analysis.DryRun
			require.NoError(t, json.Unmarshal([]byte(stdout), &plan))
			require.Len(t, plan.Outputs, 1)
			assert.Equal(t, "reused", plan.Outputs[0].Status)
			assert.Contains(t, plan.Outputs[0].Reason, "Saved result found but not yet validated")

			_, _, err = f.execute(t.Context(), args...)
			require.ErrorContains(t, err, "older than the source")
			assert.Zero(t, f.client.calls.Load())
		})
	}
}

func TestAnalyzeRejectsMalformedSavedEnvelopes(t *testing.T) {
	const prefix = `{"status":"Succeeded","result":{"analyzerId":"prebuilt-image","contents":`
	const malformedContents = prefix + `[42]}}`
	cases := []struct{ name, policy, output, body string }{
		{"reuse-only JSON", "reuse-only", "json", malformedContents},
		{"reuse-only Markdown", "reuse-only", "markdown", malformedContents},
		{"reuse JSON", "reuse", "json", malformedContents},
		{"reuse Markdown", "reuse", "markdown", malformedContents},
		{"wrong result key", "reuse-only", "json", strings.Replace(savedEnvelope, `"result":`, `"Result":`, 1)},
		{"wrong status key", "reuse-only", "json", strings.Replace(savedEnvelope, `"status":`, `"Status":`, 1)},
		{"wrong analyzer key", "reuse-only", "json", strings.Replace(savedEnvelope, `"analyzerId":`, `"AnalyzerID":`, 1)},
		{"wrong contents key", "reuse-only", "json", strings.Replace(savedEnvelope, `"contents":`, `"Contents":`, 1)},
		{"contents shadowed", "reuse-only", "json", prefix + `[42],"Contents":[]}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := savedResultFixture(t)
			input := schemaFile(t, "input")
			result := input + ".result.json"
			body := []byte(tc.body)
			require.NoError(t, localio.Write(result, body, false))
			stdout, _, err := f.execute(t.Context(), input, "--on-existing", tc.policy,
				"--output", tc.output, "--result-json-file", result, "--output-file", "rendered")
			require.ErrorContains(t, err, "not a complete CU analysis response")
			assert.ErrorContains(t, err, "-f/--force")
			assert.Empty(t, stdout)
			assert.NoFileExists(t, "rendered")
			assert.Zero(t, f.client.calls.Load())
			unchanged, err := localio.Read(result)
			require.NoError(t, err)
			assert.Equal(t, body, unchanged)
		})
	}
}

func TestAnalyzeDocumentedReuseWithConfiguredDefaults(t *testing.T) {
	f := savedResultFixture(t)
	t.Setenv("CU_DEFAULT_ANALYZER", "prebuilt-invoice")
	t.Setenv("CU_ON_EXISTS", "reuse-only")
	require.NoError(t, localio.Write("invoice.pdf", []byte("offline example"), false))
	body := []byte(" \n" + strings.Replace(savedEnvelope, `"analyzerId":"prebuilt-image"`,
		`"analyzerId":"prebuilt-layout"`, 1) + "\n")
	f.client.call = func(_ context.Context, request cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
		assert.Equal(t, "prebuilt-layout", request.AnalyzerID)
		return cuclient.AnalyzeResponse{JSON: body}, nil
	}
	_, _, err := f.execute(t.Context(), "invoice.pdf", "-a", "prebuilt-layout", "--on-existing", "error")
	require.NoError(t, err)
	saved, err := localio.Read("invoice.pdf.result.json")
	require.NoError(t, err)
	assert.JSONEq(t, string(body), string(saved))
	t.Setenv("CU_ON_EXISTS", "reanalyze")
	_, stderr, err := f.execute(t.Context(), "--file", "invoice.pdf", "--analyzer", "prebuilt-layout", "-u",
		"--output", "markdown", "--output-file", "invoice.result.md")
	require.NoError(t, err)
	assert.Contains(t, stderr, "Reused saved result")
	rendered, err := localio.Read("invoice.result.md")
	require.NoError(t, err)
	assert.Contains(t, string(rendered), "Picture")
	_, _, err = f.execute(t.Context(), "invoice.pdf", "-a", "prebuilt-layout", "-u",
		"--result-json-file", "invoice.pdf.result.json", "--output", "json", "--output-file", "invoice.result.json")
	require.NoError(t, err)
	for _, path := range []string{"invoice.pdf.result.json", "invoice.result.json"} {
		got, err := localio.Read(path)
		require.NoError(t, err)
		assert.Equal(t, saved, got, "JSON copying preserves the saved formatting and unknown fields")
	}
	assert.EqualValues(t, 1, f.client.calls.Load())
}

func TestAnalyzeDocumentedInlineRequestUsesSeparateResult(t *testing.T) {
	f := savedResultFixture(t)
	t.Setenv("CU_ON_EXISTS", "reuse")
	t.Setenv("CU_DEFAULT_ANALYZER", "prebuilt-invoice")
	require.NoError(t, localio.Write("invoice.pdf", []byte("offline example"), false))
	asyncResult := []byte(savedEnvelope)
	require.NoError(t, localio.Write("invoice.pdf.result.json", asyncResult, false))
	inlineResult := strings.Replace(savedEnvelope, "Picture", "Inline result", 1)
	f.client.call = func(_ context.Context, request cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
		assert.Equal(t, "prebuilt-layout", request.AnalyzerID)
		assert.Equal(t, cuclient.AnalysisModeInline, request.Mode)
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(inlineResult)}, nil
	}
	args := []string{"--file", "invoice.pdf", "--analyzer", "prebuilt-layout",
		"--result-json-file", "invoice.inline.result.json", "--on-existing", "error",
		"--inline", "--api-version", "2026-06-01-preview"}
	output, _, err := f.execute(t.Context(), args...)
	require.NoError(t, err)
	assert.Contains(t, output, "Inline result")
	_, _, err = f.execute(t.Context(), args...)
	require.ErrorContains(t, err, "result JSON already exists")
	assert.EqualValues(t, 1, f.client.calls.Load())
	got, err := localio.Read("invoice.pdf.result.json")
	require.NoError(t, err)
	assert.Equal(t, asyncResult, got)
	got, err = localio.Read("invoice.inline.result.json")
	require.NoError(t, err)
	assert.JSONEq(t, inlineResult, string(got))
}

func TestAnalyzeEarlyURLFailureKeepsDeterministicPaths(t *testing.T) {
	for _, pathType := range []string{"exact", "Blob"} {
		for _, cause := range []string{"configured reuse", "strict miss", "missing key"} {
			t.Run(pathType+"/"+cause, func(t *testing.T) {
				f := savedResultFixture(t)
				wd, err := os.Getwd()
				require.NoError(t, err)
				url, result := "https://example.com/input.pdf", filepath.Join(wd, "saved.json")
				output := filepath.Join("out", "example_com_input.pdf.result.md")
				args := []string{"--result-json-file", result}
				if pathType == "Blob" {
					url = "https://contosostorage.blob.core.windows.net/invoices/input.pdf"
					rel := filepath.Join("contosostorage", "invoices", "input.pdf")
					result = filepath.Join(wd, "results", rel+".result.json")
					output = filepath.Join("out", rel+".result.md")
					args = []string{"--result-json-dir", "results"}
				}
				args = append(args, url, "--output-dir", "out")
				wantError := "URL index key is missing while the index still exists"
				// Configured reuse applies to URLs, so it reaches the same index check as -u.
				index := filepath.Join("cu-results", ".cu-url-index.json")
				switch cause {
				case "strict miss":
					args = append(args, "--on-existing", "reuse-only")
					wantError = "no indexed URL result"
				case "configured reuse":
					require.NoError(t, localio.Write(index, []byte("not an index"), false))
					t.Setenv("CU_ON_EXISTS", "reuse")
				default:
					require.NoError(t, localio.Write(index, []byte("not an index"), false))
					args = append(args, "-u")
				}

				for _, path := range []string{result, output} {
					stdout, _, err := f.execute(t.Context(), append(args, "--report-file", path)...)
					require.ErrorContains(t, err, "report path conflicts")
					assert.Empty(t, stdout)
					assert.NoFileExists(t, path)
					assert.Zero(t, f.opens)
				}
				stdout, _, err := f.execute(t.Context(), append(args, "--report-file", result, "--dry-run")...)
				require.ErrorContains(t, err, "report path conflicts")
				var preview analysis.DryRun
				require.NoError(t, json.Unmarshal([]byte(stdout), &preview))
				require.True(t, preview.DryRun)
				require.Len(t, preview.Outputs, 1)
				assert.Equal(t, "failed", preview.Outputs[0].Status)
				assert.ErrorContains(t, errors.New(preview.Outputs[0].Error), wantError)
				assert.Equal(t, new(result), preview.Outputs[0].ResultJSONPath)
				assert.Equal(t, new(output), preview.Outputs[0].Output)
				assert.NoFileExists(t, result)

				_, _, err = f.execute(t.Context(), append(args, "--report-file", "outcomes.json")...)
				require.ErrorContains(t, err, wantError)
				body, err := localio.Read("outcomes.json")
				require.NoError(t, err)
				var report struct {
					Results []struct {
						Status string `json:"status"`
						Result string `json:"result_json_path"`
						Output string `json:"output"`
					} `json:"results"`
				}
				require.NoError(t, json.Unmarshal(body, &report))
				require.Len(t, report.Results, 1)
				assert.Equal(t, "failed", report.Results[0].Status)
				assert.Equal(t, result, report.Results[0].Result)
				assert.Equal(t, output, report.Results[0].Output)
				assert.Zero(t, f.client.calls.Load())
				assert.NoFileExists(t, result)
				assert.NoFileExists(t, output)
			})
		}
	}
}

func TestAnalyzeNestedLocalJSONOutputRoundTrip(t *testing.T) {
	f := savedResultFixture(t)
	source := filepath.Join("docs", "one", "two", "invoice.pdf")
	result := filepath.Join("saved", "one", "two", "invoice.pdf.result.json")
	output := filepath.Join("rendered", "one", "two", "invoice.pdf.result.md")
	require.NoError(t, localio.Write(source, []byte("%PDF-1.7\n"), false))
	// A saved result matching a non-default selected API version is reused, and unknown fields survive.
	raw := strings.Replace(savedEnvelope, `"apiVersion":"2025-11-01"`, `"apiVersion":"2026-06-01-preview"`, 1)
	f.client.call = func(context.Context, cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(raw)}, nil
	}
	_, _, err := f.execute(t.Context(), "--source", "docs", "--recursive", "--output", "json", "--output-dir", "saved",
		"--api-version", "2026-06-01-preview")
	require.NoError(t, err)
	assert.EqualValues(t, 1, f.client.calls.Load())
	saved, err := localio.Read(result)
	require.NoError(t, err)
	require.JSONEq(t, raw, string(saved))
	before, err := os.Stat(result)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{source, result}, analyzeArtifactPaths(t))

	stdout, stderr, err := f.execute(t.Context(), "--source", "docs", "--recursive", "-u",
		"--result-json-dir", "saved", "--output-dir", "rendered", "--api-version", "2026-06-01-preview")
	require.NoError(t, err)
	assert.EqualValues(t, 1, f.client.calls.Load(), "reuse must not call the client")
	assert.Contains(t, stderr, "Reused saved result")
	assert.Contains(t, stderr, "SAVED: "+localio.QuotePath(output))
	assert.Empty(t, stdout)
	body, err := localio.Read(output)
	require.NoError(t, err)
	assert.Contains(t, string(body), "Picture")
	body, err = localio.Read(result)
	require.NoError(t, err)
	assert.Equal(t, saved, body)
	after, err := os.Stat(result)
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after), "the saved file was not replaced")
	assert.Equal(t, before.ModTime(), after.ModTime(), "the saved file was not rewritten")
	assert.ElementsMatch(t, []string{source, result, output}, analyzeArtifactPaths(t))
}

func analyzeArtifactPaths(t *testing.T) []string {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(".", func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			paths = append(paths, path)
		}
		return err
	})
	require.NoError(t, err)
	return paths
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

	// The first attempt reserved the URL path, but it did not complete it.
	_, _, err = f.execute(t.Context(), source, "-d", dir, "--force")
	require.ErrorContains(t, err, "generated output")
	assert.Zero(t, f.client.calls.Load())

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
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "Warning: Replaced unverified URL result")
	assert.Contains(t, stderr, filepath.Base(path))
	body, err = os.ReadFile(path) // #nosec G304 -- Reads from the test's private directory.
	require.NoError(t, err)
	assert.JSONEq(t, savedEnvelope, string(body))
	stdout, stderr, err = f.execute(t.Context(), source, "--result-json-file", path, "--reuse", "-o", "json")
	require.NoError(t, err)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "Reused saved result")
	assert.EqualValues(t, 3, f.client.calls.Load())
}

func TestAnalyzeHelpShowsReuse(t *testing.T) {
	f := savedResultFixture(t)
	stdout, _, err := f.execute(t.Context(), "--help")
	require.NoError(t, err)
	assert.Contains(t, stdout, "-u, --reuse")
	assert.Contains(t, stdout, "Reuse a saved result, or analyze if none exists")
	assert.Contains(t, stdout, "error, reuse, reuse-only, reanalyze")
	assert.Contains(t, stdout, "does not control service-side cache reuse")
	assert.Contains(t, stdout, "--result-json-file invoice.fields.result.json")
	assert.Contains(t, stdout, "invoice.pdf -a prebuilt-layout -u --output markdown")
	assert.Contains(t, stdout, "invoice.pdf -a prebuilt-layout -u --pretty")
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

func TestAnalyzeStrictURLMissDoesNotCreateIndexState(t *testing.T) {
	f := savedResultFixture(t)
	const url = "https://example.com/invoice.pdf?sig=private-A"
	_, _, err := f.execute(t.Context(), url, "--on-existing", "reuse-only")
	require.ErrorContains(t, err, "no indexed URL result")
	assert.ErrorContains(t, err, "use -u")
	assert.NotContains(t, err.Error(), "--force")
	assert.NotContains(t, err.Error(), "private-A")
	assert.NoDirExists(t, "cu-results")
	assert.Zero(t, f.client.calls.Load())
}

func TestAnalyzeIndexedURLBatchAndReuse(t *testing.T) {
	f := savedResultFixture(t)
	dir := testutil.TempDir(t)
	const first = "https://example.com/invoice.pdf?sig=private-A#private-fragment"
	const second = "https://example.com/invoice.pdf?sig=private-B"
	_, _, err := f.execute(t.Context(), first, second, "-o", "json", "-d", dir, "--concurrency", "1")
	require.NoError(t, err)
	for _, name := range []string{"example_com_invoice.pdf.result.json", "example_com_invoice_1.pdf.result.json"} {
		body, err := os.ReadFile(filepath.Join(dir, name)) // #nosec G304 -- Reads a fixed test file.
		require.NoError(t, err)
		assert.JSONEq(t, savedEnvelope, string(body))
		assert.True(t, strings.HasPrefix(string(body), "{\n  "))
		assert.True(t, strings.HasSuffix(string(body), "}\n"))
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
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "example_com_invoice_1.pdf.result.json")
	assert.Contains(t, stderr, "freshness was not checked")
	t.Setenv("CU_ON_EXISTS", "reuse")
	_, stderr, err = f.execute(t.Context(), second, "--result-json-dir", dir, "-o", "json")
	require.NoError(t, err, "configured reuse applies to URLs")
	assert.Contains(t, stderr, "Reused saved result")
	assert.EqualValues(t, 2, f.client.calls.Load())

	const other = "https://example.com/invoice.pdf?sig=different"
	_, _, err = f.execute(t.Context(), other, "--on-existing", "reuse-only", "--result-json-dir", dir)
	require.ErrorContains(t, err, "no indexed URL result")
	assert.EqualValues(t, 2, f.client.calls.Load())
	_, _, err = f.execute(t.Context(), other, "--result-json-dir", dir, "-o", "json")
	require.NoError(t, err, "configured reuse analyzes a URL miss")
	assert.EqualValues(t, 3, f.client.calls.Load())
	assert.FileExists(t, filepath.Join(dir, "example_com_invoice_2.pdf.result.json"))

	// A missing file at a matching index entry is a miss: reuse analyzes and republishes the same path.
	indexed := filepath.Join(dir, "example_com_invoice_1.pdf.result.json")
	require.NoError(t, os.Remove(indexed))
	_, _, err = f.execute(t.Context(), second, "--on-existing", "reuse-only", "--result-json-dir", dir)
	require.ErrorContains(t, err, "no saved result JSON")
	assert.ErrorContains(t, err, "use -u")
	assert.NotContains(t, err.Error(), "--force")
	_, _, err = f.execute(t.Context(), second, "-u", "--result-json-dir", dir, "-o", "json")
	require.NoError(t, err)
	assert.EqualValues(t, 4, f.client.calls.Load())
	assert.FileExists(t, indexed)
	_, stderr, err = f.execute(t.Context(), second, "--on-existing", "reuse-only", "--result-json-dir", dir, "-o", "json")
	require.NoError(t, err)
	assert.Contains(t, stderr, "Reused saved result")
	assert.EqualValues(t, 4, f.client.calls.Load())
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

func TestAnalyzeLocalBatchResultJSONDirectoryReportsOutcomes(t *testing.T) {
	f := savedResultFixture(t)
	inputDir := testutil.TempDir(t)
	resultDir := filepath.Join(testutil.TempDir(t), "saved")
	for _, name := range []string{"one.pdf", "two.pdf"} {
		require.NoError(t, os.WriteFile(filepath.Join(inputDir, name), []byte("input"), 0o600))
	}

	stdout, stderr, err := f.execute(
		t.Context(), "--source", inputDir, "--result-json-dir", resultDir, "-o", "json",
	)
	require.NoError(t, err)
	assert.Empty(t, stdout, "batch statuses belong in the report, not stdout")
	assert.Contains(t, stderr, "SUMMARY: Analyzed 2, reused 0, skipped 0.")
	assert.EqualValues(t, 2, f.client.calls.Load())

	records := analyzeReportRecords(t, stderr)
	require.Len(t, records, 2)
	for _, record := range records {
		assert.Equal(t, "analyzed", record.Status)
		require.NotNil(t, record.ResultPath)
		assert.FileExists(t, *record.ResultPath)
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
		_, stderr, err := f.execute(t.Context(), source, "--output-dir", dir, "--on-existing", "reuse")
		require.NoError(t, err)
		assert.Contains(t, stderr, "requested output already exists")
		assert.Contains(t, stderr, localio.QuotePath(output))
		assert.Contains(t, stderr, "planned result JSON path: "+localio.QuotePath(result))
		assert.NotContains(t, stderr, "use -u")
		assert.EqualValues(t, 1, f.client.calls.Load())
	}
	assert.NoFileExists(t, result)
}

func TestAnalyzeExistingMarkdownReportsMissingResultAsPlanned(t *testing.T) {
	f := savedResultFixture(t)
	input := schemaFile(t, "input")
	output := filepath.Join(testutil.TempDir(t), "existing.md")
	require.NoError(t, localio.Write(output, []byte("existing Markdown"), false))
	reportPath := filepath.Join(testutil.TempDir(t), "report.json")

	stdout, stderr, err := f.execute(t.Context(), input, "-u", "--output-file", output, "--report-file", reportPath)
	require.NoError(t, err)
	assert.NotContains(t, stdout, "SAVED:")
	assert.Contains(t, stderr, "no result JSON was written")
	assert.Contains(t, stderr, "choose a different output destination")
	body, err := localio.Read(reportPath)
	require.NoError(t, err)
	var report struct {
		Results []struct {
			Status string
			Reason string
			Path   string `json:"result_json_path"`
		}
	}
	require.NoError(t, json.Unmarshal(body, &report))
	require.Len(t, report.Results, 1)
	result := input + ".result.json"
	assert.Equal(t, "skipped", report.Results[0].Status)
	assert.Equal(t, result, report.Results[0].Path)
	assert.Contains(t, report.Results[0].Reason, "planned result JSON path: "+localio.QuotePath(result))
	assert.NoFileExists(t, result)
	body, err = localio.Read(output)
	require.NoError(t, err)
	assert.Equal(t, "existing Markdown", string(body))
	assert.Zero(t, f.client.calls.Load())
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

	stdout, stderr, err := f.execute(t.Context(), input,
		"--output-file", output, "--result-json-file", result, "-o", "json")
	require.NoError(t, err)
	assert.Empty(t, stdout)
	assert.Equal(t, "SAVED: "+localio.QuotePath(output)+"; result JSON: "+localio.QuotePath(result)+"\n", stderr)
	for _, path := range []string{output, result} {
		body, err := os.ReadFile(path) // #nosec G304 -- Reads the test's private output paths.
		require.NoError(t, err)
		assert.JSONEq(t, savedEnvelope, string(body))
	}
	assert.EqualValues(t, 1, f.client.calls.Load())
}

func TestAnalyzeExistingOutputIsCheckedBeforeSavedResult(t *testing.T) {
	for _, policy := range []string{"reuse", "reuse-only"} {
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
			if policy == "reuse" {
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

func TestAnalyzeDefaultPolicyNamesBothExistingDestinations(t *testing.T) {
	f := savedResultFixture(t)
	input := schemaFile(t, "input")
	output := schemaFile(t, "already rendered")
	result := input + ".result.json"
	require.NoError(t, os.WriteFile(result, []byte("do not read"), 0o600))
	report := filepath.Join(testutil.TempDir(t), "report.json")

	stdout, stderr, err := f.execute(t.Context(), input, "--output-file", output, "--report-file", report)
	require.ErrorContains(t, err, "requested output already exists")
	assert.ErrorContains(t, err, "result JSON already exists")
	assert.NotContains(t, err.Error(), "--on-existing reuse")
	assert.Empty(t, stdout)
	assert.Empty(t, stderr)
	assert.Zero(t, f.client.calls.Load())
	body, err := os.ReadFile(report) // #nosec G304 -- Reads the test's private report.
	require.NoError(t, err)
	var content struct {
		Results []struct{ Error string }
	}
	require.NoError(t, json.Unmarshal(body, &content))
	require.Len(t, content.Results, 1)
	assert.Contains(t, content.Results[0].Error, "requested output already exists: "+localio.QuotePath(output))
	assert.Contains(t, content.Results[0].Error, "result JSON already exists: "+localio.QuotePath(result))
}

func TestAnalyzeBatchContinuesAfterDefaultExistingResultError(t *testing.T) {
	f := savedResultFixture(t)
	dir := testutil.TempDir(t)
	blocked, fresh := filepath.Join(dir, "blocked.pdf"), filepath.Join(dir, "fresh.pdf")
	saved := blocked + ".result.json"
	require.NoError(t, localio.Write(blocked, []byte("input"), false))
	require.NoError(t, localio.Write(fresh, []byte("input"), false))
	require.NoError(t, localio.Write(saved, []byte("unvalidated saved bytes"), false))
	outputDir := testutil.TempDir(t)
	report := filepath.Join(testutil.TempDir(t), "report.json")

	stdout, _, err := f.execute(t.Context(), blocked, fresh, "--output-dir", outputDir, "--report-file", report,
		"--concurrency", "1")
	require.ErrorContains(t, err, "result JSON already exists")
	assert.Empty(t, stdout)
	assert.EqualValues(t, 1, f.client.calls.Load())
	assert.NoFileExists(t, filepath.Join(outputDir, "blocked.pdf.result.md"))
	assert.FileExists(t, filepath.Join(outputDir, "fresh.pdf.result.md"))
	got, err := localio.Read(saved)
	require.NoError(t, err)
	assert.Equal(t, "unvalidated saved bytes", string(got))

	body, err := localio.Read(report)
	require.NoError(t, err)
	var summary struct {
		Counts  map[string]int `json:"counts"`
		Results []struct {
			Status string `json:"status"`
			Error  string `json:"error"`
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal(body, &summary))
	require.Len(t, summary.Results, 2)
	assert.Equal(t, 1, summary.Counts["failed"])
	assert.Equal(t, 1, summary.Counts["analyzed"])
	assert.Equal(t, "failed", summary.Results[0].Status)
	assert.Contains(t, summary.Results[0].Error, "result JSON already exists")
	assert.Equal(t, "analyzed", summary.Results[1].Status)
}

func TestAnalyzeV2MixedBatchWithSkipAndReuse(t *testing.T) {
	f := savedResultFixture(t)
	dir := testutil.TempDir(t)
	outputDir := filepath.Join(dir, "out")
	require.NoError(t, os.Mkdir(outputDir, 0o700))
	for _, name := range []string{"new", "saved", "presented", "bad"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name+".pdf"), []byte("input"), 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "saved.pdf.result.json"), []byte(savedEnvelope), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bad.pdf.result.json"), []byte("malformed"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(outputDir, "presented.pdf.result.md"), []byte("pre-existing"), 0o600))
	stdout, stderr, err := f.execute(t.Context(), "--source", dir, "--output-dir", outputDir, "--on-existing", "reuse")
	require.ErrorContains(t, err, "1 analysis input(s) failed")
	assert.Empty(t, stdout)
	assert.EqualValues(t, 1, f.client.calls.Load(), "only the uncached input is analyzed")
	reports, err := filepath.Glob(filepath.Join(outputDir, "cu-analyze-report-*.json"))
	require.NoError(t, err)
	require.Len(t, reports, 1)
	assert.Contains(t, stderr, "See the analysis report for per-input outcomes: "+localio.QuotePath(reports[0]))
	body, err := os.ReadFile(reports[0]) // #nosec G304 -- Reads the report in the test directory.
	require.NoError(t, err)
	var report struct {
		Schema  string         `json:"schema"`
		Counts  map[string]int `json:"counts"`
		Results []struct {
			Status string `json:"status"`
			Result string `json:"result_json_path"`
			Output string `json:"output"`
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal(body, &report))
	assert.Equal(t, "cu-cli/analyze-report/v2", report.Schema)
	assert.Equal(t, map[string]int{"total": 4, "failed": 1, "analyzed": 1, "skipped": 1, "reused": 1}, report.Counts)
	names := []string{"bad", "new", "presented", "saved"}
	statuses := []string{"failed", "analyzed", "skipped", "reused"}
	require.Len(t, report.Results, len(names))
	for i, entry := range report.Results {
		assert.Equal(t, statuses[i], entry.Status)
		assert.Equal(t, filepath.Join(dir, names[i]+".pdf.result.json"), entry.Result)
		assert.Equal(t, filepath.Join(outputDir, names[i]+".pdf.result.md"), entry.Output)
	}
	assert.FileExists(t, filepath.Join(outputDir, "saved.pdf.result.md"))
	assert.NoFileExists(t, filepath.Join(outputDir, "bad.pdf.result.md"))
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

func TestAnalyzeForceRejectsAbsentDestinationAliases(t *testing.T) {
	check := func(t *testing.T, alias func(string, string) string) {
		t.Helper()
		for _, kind := range []string{"result-output", "report-result", "report-output"} {
			for _, dryRun := range []bool{false, true} {
				t.Run(kind+"/dry-run="+strconv.FormatBool(dryRun), func(t *testing.T) {
					f := savedResultFixture(t)
					require.NoError(t, os.WriteFile("invoice.pdf", []byte("%PDF-1.7\n"), 0o600))
					wd, err := os.Getwd()
					require.NoError(t, err)
					rel := filepath.Join("absent", "saved.json")
					absolute := filepath.Join(wd, rel)
					other := alias(absolute, rel)
					require.NotEqual(t, absolute, other)
					result, output, report := absolute, "presentation.md", ""
					switch kind {
					case "result-output":
						output = other
					case "report-result":
						report = other
					case "report-output":
						result, output, report = "result.json", absolute, other
					}
					args := []string{"invoice.pdf", "--force", "--result-json-file", result, "--output-file", output}
					if report != "" {
						args = append(args, "--report-file", report)
					}
					if dryRun {
						args = append(args, "--dry-run")
					}
					stdout, stderr, err := f.execute(t.Context(), args...)
					if report != "" {
						require.ErrorContains(t, err, "report path conflicts")
						assert.Contains(t, stderr, "Report destination: "+localio.QuotePath(report))
					} else if !dryRun {
						require.ErrorContains(t, err, "conflict")
					} else {
						require.NoError(t, err) // The per-input preview carries the failure.
					}
					assert.Zero(t, f.client.calls.Load())
					assert.Empty(t, f.prompts)
					entries, err := os.ReadDir(".")
					require.NoError(t, err)
					require.Len(t, entries, 1, "no artifacts, destination parents, staging directories, or index")
					assert.Equal(t, "invoice.pdf", entries[0].Name())
					if !dryRun {
						assert.Zero(t, f.opens)
						assert.Empty(t, stdout)
						return
					}
					var preview analysis.DryRun
					require.NoError(t, json.Unmarshal([]byte(stdout), &preview))
					require.Len(t, preview.Outputs, 1)
					row := preview.Outputs[0]
					assert.Equal(t, new(result), row.ResultJSONPath)
					assert.Equal(t, new(output), row.Output)
					if report == "" {
						assert.Equal(t, "failed", row.Status)
						assert.Contains(t, row.Error, "conflict")
					} else {
						assert.Equal(t, "analyzed", row.Status, "the report blocks execution, not per-input planning")
					}
				})
			}
		}
	}
	t.Run("relative", func(t *testing.T) {
		check(t, func(_, rel string) string { return rel })
	})
	t.Run("windows", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("requires native Windows path resolution")
		}
		t.Run("drive-root-relative", func(t *testing.T) {
			check(t, func(absolute, _ string) string { return strings.TrimPrefix(absolute, filepath.VolumeName(absolute)) })
		})
		t.Run("drive-relative", func(t *testing.T) {
			check(t, func(absolute, rel string) string { return filepath.VolumeName(absolute) + rel })
		})
	})
}

func TestAnalyzeForceRejectsUnresolvedDestination(t *testing.T) {
	f := savedResultFixture(t)
	require.NoError(t, os.WriteFile("invoice.pdf", []byte("%PDF-1.7\n"), 0o600))
	const output = "invalid\x00name.md"
	_, _, err := f.execute(t.Context(), "invoice.pdf", "--force", "--output-file", output)
	require.ErrorContains(t, err, "invalid argument")
	assert.Zero(t, f.opens)
	assert.Zero(t, f.client.calls.Load())
	assert.Equal(t, []string{"invoice.pdf"}, analyzeArtifactPaths(t))
}

func TestAnalyzeUnwritableReportParent(t *testing.T) {
	for _, kind := range []string{"not a directory", "read-only directory"} {
		for _, dryRun := range []bool{false, true} {
			t.Run(kind+"/dry-run="+strconv.FormatBool(dryRun), func(t *testing.T) {
				f := savedResultFixture(t)
				require.NoError(t, localio.Write("invoice.pdf", []byte("%PDF-1.7\n"), false))
				const parent = "blocked"
				wantError := "directory"
				if kind == "read-only directory" {
					if runtime.GOOS == "windows" || os.Geteuid() == 0 {
						t.Skip("Read-only POSIX directory requires an unprivileged user")
					}
					require.NoError(t, os.Mkdir(parent, 0o500))
					t.Cleanup(func() {
						// #nosec G302 -- Restore private directory permissions for cleanup.
						assert.NoError(t, os.Chmod(parent, 0o700))
					})
					wantError = "permission denied"
				} else {
					require.NoError(t, localio.Write(parent, []byte("not a directory"), false))
				}
				before := analyzeArtifactPaths(t)
				report := filepath.Join(parent, "new", "report.json")
				output := filepath.Join("out", "invoice.md")
				args := []string{"invoice.pdf", "--output-file", output, "--report-file", report}
				if dryRun {
					args = append(args, "--dry-run")
				}
				stdout, stderr, err := f.execute(t.Context(), args...)
				require.ErrorContains(t, err, "Cannot save the analysis report")
				require.ErrorContains(t, err, wantError)
				assert.Contains(t, stderr, "report.json")
				assert.Empty(t, f.prompts)
				assert.Zero(t, f.client.calls.Load())
				assert.ElementsMatch(t, before, analyzeArtifactPaths(t), "neither mode writes artifacts or staging files")
				assert.NoDirExists(t, "out")
				assert.NoDirExists(t, filepath.Join(parent, "new"))
				if dryRun {
					require.Equal(t, 1, f.opens)
					var preview analysis.DryRun
					require.NoError(t, json.Unmarshal([]byte(stdout), &preview))
					require.True(t, preview.DryRun)
					require.Len(t, preview.Outputs, 1)
					assert.Equal(t, "analyzed", preview.Outputs[0].Status)
					assert.Equal(t, new(output), preview.Outputs[0].Output)
					require.NotNil(t, preview.Outputs[0].ResultJSONPath)
					assert.Equal(t, "invoice.pdf.result.json", filepath.Base(*preview.Outputs[0].ResultJSONPath))
				} else {
					assert.Zero(t, f.opens, "normal execution fails before opening a session")
					assert.Empty(t, stdout)
				}
			})
		}
	}
}

func TestAnalyzeDryRunShowsExistingOutput(t *testing.T) {
	f := savedResultFixture(t)
	input := schemaFile(t, "input")
	output := schemaFile(t, "existing output")
	stdout, _, err := f.execute(t.Context(), input, "--output-file", output, "--on-existing", "reuse", "--dry-run")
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

func TestAnalyzeReportPublicationFailureKeepsResultAndOutput(t *testing.T) {
	f := savedResultFixture(t)
	input := schemaFile(t, "input")
	result := input + ".result.json"
	report := filepath.Join(testutil.TempDir(t), "report.json")
	output := filepath.Join(filepath.Dir(report), "output.json")
	const occupied = "occupied during analysis"
	analyze := f.client.call
	f.client.call = func(ctx context.Context, request cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
		if err := os.WriteFile(report, []byte(occupied), 0o600); err != nil {
			return cuclient.AnalyzeResponse{}, err
		}
		return analyze(ctx, request)
	}
	_, stderr, err := f.execute(t.Context(), input,
		"--report-file", report, "--output-file", output, "--result-json-file", result, "-o", "json")
	require.ErrorContains(t, err, "Cannot save the analysis report")
	assert.Contains(t, err.Error(), "file already exists")
	assert.Contains(t, stderr, "Report destination: "+localio.QuotePath(report))
	for _, path := range []string{result, output} {
		saved, err := localio.Read(path)
		require.NoError(t, err)
		assert.JSONEq(t, savedEnvelope, string(saved), path)
	}
	body, err := localio.Read(report)
	require.NoError(t, err)
	assert.Equal(t, occupied, string(body))
	entries, err := os.ReadDir(filepath.Dir(report))
	require.NoError(t, err)
	assert.Len(t, entries, 2, "no alternate report was written")
	assert.EqualValues(t, 1, f.client.calls.Load())
}
