// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/localio"
	"azure.ai.content-understanding/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const recordedBinaryInput = "%PDF-1.7\nsynthetic offline playback input\n%%EOF\n"

var recordedAnalysisCases = []struct {
	name, recording, analyzer string
	interactions              int
	directory                 bool
}{
	{"analyze-single-file-markdown", "analyze_single", "prebuilt-layout", 7, false},
	{"analyze-directory-writes-results", "analyze_batch", "prebuilt-layout", 6, true},
	{"analyze-prebuilt-invoice-json", "analyze_prebuilt_invoice_json", "prebuilt-invoice", 42, false},
}

func TestRecordedAnalysisCommands(t *testing.T) {
	for _, test := range recordedAnalysisCases {
		t.Run(test.name, func(t *testing.T) {
			for _, format := range []string{"json"} {
				t.Run(format, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						fixture := loadRecordedFixture(t, test.recording)
						require.Len(t, fixture.Interactions, test.interactions)
						require.Equal(t, test.interactions, fixture.Source.InteractionCount)
						require.Empty(t, fixture.Source.UnusedInteractions, "repeated polls must not be dropped")
						transport := &recordedTransport{fixture: fixture, binaryBody: []byte(recordedBinaryInput)}
						root := newRecordedCommand(t, transport, test.analyzer)
						directory := testutil.TempDir(t)
						input := filepath.Join(directory, "sample_invoice.pdf")
						require.NoError(t, os.WriteFile(input, []byte(recordedBinaryInput), 0o600))
						args := []string{"analyze", "--file", input}
						output := filepath.Join(testutil.TempDir(t), "results")
						if test.directory {
							args = []string{"analyze", "--source", directory, "--output-dir", output}
						}
						args = append(args, "--analyzer", test.analyzer,
							"-o", format, "--debug", "--no-prompt",
							"--endpoint", "https://sanitized.services.ai.azure.com",
							"--api-version", cuclient.DefaultAPIVersion)
						var stdout, stderr bytes.Buffer
						root.SetOut(&stdout)
						root.SetErr(&stderr)
						require.NoError(t, ValidateInvocation(root, args))
						root.SetArgs(args)
						start := time.Now()
						require.NoError(t, root.ExecuteContext(t.Context()))
						require.NoError(t, transport.complete())
						assert.Equal(t, time.Duration(test.interactions-2)*time.Second, time.Since(start),
							"virtual time preserves every polling interval, not shortened cassette playback")
						terminal := fixture.Interactions[len(fixture.Interactions)-1].Response.Body
						wanted, err := recordedJSON(terminal)
						require.NoError(t, err)
						if !test.directory {
							saved := input + ".result.json"
							assert.Equal(t, "SAVED: Result JSON: "+localio.QuotePath(saved)+"\n", stderr.String())
							assert.Empty(t, stdout.String(), "saved JSON is not repeated on stdout")
							// #nosec G304 -- Reads only this test's private temporary output.
							body, err := os.ReadFile(saved)
							require.NoError(t, err)
							actual, err := recordedJSON(body)
							require.NoError(t, err)
							assert.Equal(t, wanted, actual, "preserve all fields, warnings, usage and exact numbers")
							return
						}
						assert.Empty(t, stderr.String())
						output = filepath.Join(output, "sample_invoice.pdf.result.json")
						// #nosec G304 -- Reads only this test's private temporary output.
						body, err := os.ReadFile(output)
						require.NoError(t, err)
						saved, err := recordedJSON(body)
						require.NoError(t, err)
						assert.Equal(t, wanted, saved, "saved result retains the entire recorded envelope")
						wanted = []any{map[string]any{
							"input": input, "status": "analyzed", "analyzerId": test.analyzer,
							"output": output, "result_json_path": output,
						}}
						actual, err := recordedJSON(stdout.Bytes())
						require.NoError(t, err)
						assert.Equal(t, wanted, actual, "batch summary lists every saved result")
					})
				})
			}
		})
	}
}

func TestRecordedAnalysisDefaultLLMInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := loadRecordedFixture(t, "analyze_single")
		transport := &recordedTransport{fixture: fixture, binaryBody: []byte(recordedBinaryInput)}
		root := newRecordedCommand(t, transport, "prebuilt-layout")
		input := filepath.Join(testutil.TempDir(t), "invoice.pdf")
		require.NoError(t, os.WriteFile(input, []byte(recordedBinaryInput), 0o600))
		args := []string{"analyze", input, "--analyzer", "prebuilt-layout", "--no-prompt",
			"--endpoint", "https://sanitized.services.ai.azure.com", "--api-version", cuclient.DefaultAPIVersion}
		root.SetArgs(append(args, "--pretty=false"))
		var stdout, stderr bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		require.NoError(t, root.ExecuteContext(t.Context()))
		require.NoError(t, transport.complete())
		assert.Contains(t, stderr.String(), "SAVED: Result JSON:")
		var envelope struct {
			Result json.RawMessage `json:"result"`
		}
		terminal := fixture.Interactions[len(fixture.Interactions)-1].Response.Body
		require.NoError(t, json.Unmarshal(terminal, &envelope))
		expected, err := analysis.RenderLLM(envelope.Result)
		require.NoError(t, err)
		assert.Equal(t, expected+"\n", stdout.String())
		assert.False(t, json.Valid(stdout.Bytes()))

		// #nosec G304 -- Reads the sidecar in the test's private directory.
		saved, err := os.ReadFile(input + ".result.json")
		require.NoError(t, err)
		var compactSaved, compactTerminal bytes.Buffer
		require.NoError(t, json.Compact(&compactSaved, saved))
		require.NoError(t, json.Compact(&compactTerminal, terminal))
		assert.Equal(t, compactTerminal.String(), compactSaved.String(), "the sidecar changes only JSON whitespace")
		wanted, err := recordedJSON(terminal)
		require.NoError(t, err)
		actual, err := recordedJSON(saved)
		require.NoError(t, err)
		assert.Equal(t, wanted, actual, "the sidecar preserves the complete response")

		offline := &recordedTransport{} // No recorded interactions: any request fails.
		reuse := newRecordedCommand(t, offline, "prebuilt-layout")
		output := filepath.Join(filepath.Dir(input), "reused.md")
		stdout.Reset()
		stderr.Reset()
		reuse.SetOut(&stdout)
		reuse.SetErr(&stderr)
		reuse.SetArgs(append(args, "-u", "--output-file", output))
		require.NoError(t, reuse.ExecuteContext(t.Context()))
		require.NoError(t, offline.complete())
		assert.Contains(t, stderr.String(), "Reused saved result")
		// #nosec G304 -- Reads the Markdown written in the test's private directory.
		rendered, err := os.ReadFile(output)
		require.NoError(t, err)
		assert.Equal(t, expected, string(rendered))
	})
}

func TestAnalyzeServiceFailureReachesTerminalAndReport(t *testing.T) {
	for _, sample := range []struct {
		name, body string
		expected   []string
	}{
		{
			"model", `{"status":"Failed","error":{"code":"InvalidRequest","message":"Invalid request.",
				"innererror":{"code":"ModelNotSupported",
				"message":"Provided model 'gpt-6-luna' is not supported by this analyzer.\n` +
				`https://user:private-password@example.test/doc?sig=private-signature\ncontent: private-document",
				"target":"private-target"}}}`,
			[]string{"InvalidRequest", "Invalid request.", "ModelNotSupported", "gpt-6-luna",
				"not supported by this analyzer", "supportedModels", "modelDeployments"},
		},
		{
			"unknown-code", `{"status":"Failed","error":{"code":"InvalidRequest","message":"Invalid request.",
				"innererror":{"code":"FutureServiceFailure",
				"message":"Processing region is unavailable. Select another supported region."}}}`,
			[]string{"FutureServiceFailure", "Processing region is unavailable. Select another supported region."},
		},
		{
			"long-outer-with-many-details",
			`{"status":"Failed","error":{"code":"InvalidRequest","message":"` +
				strings.Repeat("Long outer explanation. ", 80) + `","innererror":{"code":"ModelNotSupported",` +
				`"message":"Provided model 'gpt-6-luna' is not supported by this analyzer."},"details":[` +
				strings.Repeat(`{"code":"SiblingFailure","message":"Secondary diagnostic."},`, 40) + `{}]}}`,
			[]string{"ModelNotSupported", "gpt-6-luna", "not supported by this analyzer",
				"Additional service diagnostics omitted.", "supportedModels", "modelDeployments"},
		},
		{
			"missing-details", `{"status":"Failed"}`,
			[]string{"The analysis operation failed.", "No further service diagnostic was provided."},
		},
	} {
		for _, flags := range [][]string{
			nil, {"--pretty"}, {"--pretty=false"}, {"--output", "json"}, {"--output", "markdown"},
		} {
			t.Run(sample.name+"/"+strings.Join(flags, " "), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					fixture := loadRecordedFixture(t, "analyze_single")
					fixture.Interactions[len(fixture.Interactions)-1].Response.Body = json.RawMessage(sample.body)
					transport := &recordedTransport{fixture: fixture, binaryBody: []byte(recordedBinaryInput)}
					root := newRecordedCommand(t, transport, "prebuilt-layout")
					inputDir := filepath.Join(testutil.TempDir(t), "private")
					require.NoError(t, os.Mkdir(inputDir, 0o700))
					input := filepath.Join(inputDir, "invoice.pdf")
					require.NoError(t, os.WriteFile(input, []byte(recordedBinaryInput), 0o600))
					reportPath := filepath.Join(testutil.TempDir(t), "report.json")
					args := append([]string{"analyze", input, "--report-file", reportPath,
						"--endpoint", "https://sanitized.services.ai.azure.com", "--analyzer", "prebuilt-layout",
						"--api-version", cuclient.DefaultAPIVersion, "--no-prompt"}, flags...)
					root.SetArgs(args)
					var stdout, stderr bytes.Buffer
					root.SetOut(&stdout)
					root.SetErr(&stderr)
					err := root.ExecuteContext(t.Context())
					require.Error(t, err)
					require.NoError(t, transport.complete())
					assert.Empty(t, stdout.String())
					assert.Empty(t, stderr.String())
					expectedMessages := append([]string{"Input 1:", "1 analysis input(s) failed"}, sample.expected...)
					for _, expected := range expectedMessages {
						assert.Contains(t, err.Error(), expected)
					}
					assert.NotContains(t, err.Error(), "successful result files were retained")
					for _, secret := range []string{
						"preview-user", "preview-password", "private-signature", "private-document", "private-target",
					} {
						assert.NotContains(t, err.Error(), secret)
					}
					// #nosec G304 -- Reads only this test's private temporary report.
					body, readErr := os.ReadFile(reportPath)
					require.NoError(t, readErr)
					var saved struct {
						Schema  string `json:"schema"`
						Results []struct {
							Input  string `json:"input"`
							Status string `json:"status"`
							Error  string `json:"error"`
						} `json:"results"`
					}
					require.NoError(t, json.Unmarshal(body, &saved))
					assert.Equal(t, "cu-cli/analyze-report/v2", saved.Schema)
					require.Len(t, saved.Results, 1)
					assert.Equal(t, input, saved.Results[0].Input)
					assert.Equal(t, "failed", saved.Results[0].Status)
					for _, expected := range sample.expected {
						assert.Contains(t, saved.Results[0].Error, expected)
					}
					for _, secret := range []string{
						"preview-user", "preview-password", "private-signature", "private-document", "private-target",
					} {
						assert.NotContains(t, saved.Results[0].Error, secret)
					}
				})
			})
		}
	}
}

func TestRecordedAnalysisDefaultPrettyInvoice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := loadRecordedFixture(t, "analyze_single")
		transport := &recordedTransport{fixture: fixture, binaryBody: []byte(recordedBinaryInput)}
		root := newRecordedCommand(t, transport, "prebuilt-layout")
		input := filepath.Join(testutil.TempDir(t), "invoice.pdf")
		require.NoError(t, os.WriteFile(input, []byte(recordedBinaryInput), 0o600))
		args := []string{"analyze", input, "--analyzer", "prebuilt-layout", "--no-prompt",
			"--endpoint", "https://sanitized.services.ai.azure.com", "--api-version", cuclient.DefaultAPIVersion}
		require.NoError(t, ValidateInvocation(root, args))
		root.SetArgs(args)
		var stdout, stderr bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		require.NoError(t, root.ExecuteContext(t.Context()))
		require.NoError(t, transport.complete())
		assert.Contains(t, stderr.String(), "SAVED: Result JSON:")
		actual := stdout.String()
		assert.NotContains(t, actual, "\x1b")
		assert.NotContains(t, actual, "<table>")
		assert.NotContains(t, actual, "<tr>")
		assert.NotContains(t, actual, "<td>")
		assert.NotContains(t, actual, "<th>")
		assert.Equal(t, 1, strings.Count(actual, "Table exceeds terminal width; showing each row as a card."))
		assert.Equal(t, 1, strings.Count(actual, "<!-- Row 1 -->"))
		assert.Contains(t, actual, "<!-- Row 3 -->")
		normalized := strings.Join(strings.Fields(actual), " ")
		for _, value := range []string{
			"CONTOSO LTD.", "# INVOICE", "INVOICE: INV-100", "CUSTOMER ID: CID-12345",
			"SALESPERSON P.O. NUMBER REQUISITIONER SHIPPED VIA F.O.B. POINT TERMS", "PO-3333",
			"DATE: 3/4/2021", "ITEM CODE: A123", "DESCRIPTION: Consulting Services", "QTY: 2", "UM: hours",
			"PRICE: $30.00", "TAX: $6.00", "AMOUNT: $60.00",
			"DATE: 3/5/2021", "ITEM CODE: B456", "DESCRIPTION: Document Fee", "QTY: 3", "UM: PRICE: $10.00",
			"PRICE: $10.00", "TAX: $3.00", "AMOUNT: $30.00",
			"DATE: 3/6/2021", "ITEM CODE: C789", "DESCRIPTION: Printing Fee", "QTY: 10", "UM: pages",
			"PRICE: $1.00", "TAX: $1.00", "AMOUNT: $10.00",
			"SUBTOTAL $100.00", "SALES TAX $10.00", "TOTAL $110.00",
			"PREVIOUS UNPAID BALANCE $500.00", "AMOUNT DUE $610.00",
			"THANK YOU FOR YOUR BUSINESS!", "REMIT TO: Contoso Billing",
		} {
			assert.Contains(t, normalized, value, "recorded invoice content must survive default pretty rendering")
		}
		entries, err := os.ReadDir(filepath.Dir(input))
		require.NoError(t, err)
		assert.Len(t, entries, 2, "analysis persists the complete JSON even when presentation is streamed")
	})
}

func TestRecordedAnalysisSyntheticURLContract(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := loadRecordedFixture(t, "analyze_single")
		first := &fixture.Interactions[0]
		require.Equal(t, "scrubbed-binary", first.Request.BodyMode)
		first.Request.URL = strings.Replace(first.Request.URL, ":analyzeBinary?", ":analyze?", 1)
		first.Request.BodyMode = "json"
		first.Request.Body = json.RawMessage(`{"inputs":[{"url":"https://example.com/sample_invoice.pdf"}]}`)
		first.Request.Headers["Content-Type"] = "application/json"
		transport := &recordedTransport{fixture: fixture}
		root := newRecordedCommand(t, transport, "prebuilt-layout")
		t.Chdir(testutil.TempDir(t))
		t.Setenv("XDG_CONFIG_HOME", testutil.TempDir(t))
		t.Setenv("APPDATA", testutil.TempDir(t))
		args := []string{"analyze", "--url", "https://example.com/sample_invoice.pdf",
			"--analyzer", "prebuilt-layout", "-o", "json", "--no-prompt",
			"--endpoint", "https://sanitized.services.ai.azure.com", "--api-version", cuclient.DefaultAPIVersion}
		var stdout, stderr bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		require.NoError(t, ValidateInvocation(root, args))
		root.SetArgs(args)
		require.NoError(t, root.ExecuteContext(t.Context()))
		require.NoError(t, transport.complete())
		resultPath := filepath.Join("cu-results", "example_com_sample_invoice.pdf.result.json")
		absolute, err := filepath.Abs(resultPath)
		require.NoError(t, err)
		assert.Equal(t, "SAVED: Result JSON: "+localio.QuotePath(absolute)+"\n", stderr.String())
		assert.Empty(t, stdout.String(), "saved JSON is not repeated on stdout")
		wanted, err := recordedJSON(fixture.Interactions[len(fixture.Interactions)-1].Response.Body)
		require.NoError(t, err)
		saved, err := os.ReadFile(resultPath)
		require.NoError(t, err)
		savedEnvelope, err := recordedJSON(saved)
		require.NoError(t, err)
		assert.Equal(t, wanted, savedEnvelope, "the indexed artifact retains the full response envelope")

		offline := &recordedTransport{}
		reuse := newRecordedCommand(t, offline, "prebuilt-layout")
		var reusedStdout, reusedStderr bytes.Buffer
		reuse.SetOut(&reusedStdout)
		reuse.SetErr(&reusedStderr)
		reuseArgs := append(slices.Clone(args), "-u")
		reuse.SetArgs(reuseArgs)
		require.NoError(t, reuse.ExecuteContext(t.Context()))
		require.NoError(t, offline.complete())
		assert.Contains(t, reusedStderr.String(), "Reused saved result")
		assert.Empty(t, reusedStdout.String(), "indexed URL reuse names the saved file instead of printing it")

		for _, test := range []struct {
			name, notice string
			flags        []string
		}{
			{name: "default does not analyze or render", notice: "result JSON already exists"},
			{
				name: "strict miss", notice: "no indexed URL result",
				// Request a report so the per-input failure passes through the session path.
				flags: []string{
					"--on-existing", "reuse-only", "--result-json-dir", "unused", "--report-file", "strict-miss.json",
				},
			},
		} {
			disallowed := &recordedTransport{}
			command := newRecordedCommand(t, disallowed, "prebuilt-layout")
			stdout.Reset()
			stderr.Reset()
			command.SetOut(&stdout)
			command.SetErr(&stderr)
			command.SetArgs(append(slices.Clone(args), test.flags...))
			err := command.ExecuteContext(t.Context())
			if len(test.flags) == 0 {
				require.NoError(t, err, test.name)
				assert.Contains(t, stderr.String(), test.notice)
			} else {
				require.ErrorContains(t, err, test.notice, test.name)
				assert.Empty(t, stdout.String())
			}
			require.NoError(t, disallowed.complete(), test.name)
		}
		assert.NoDirExists(t, "unused")
	})
}

func TestRecordedAnalysisSyntheticPollingFailures(t *testing.T) {
	for _, name := range []string{
		"wrong-operation", "cross-origin", "wrong-version", "extra-query",
		"wrong-terminal-id", "extra-poll", "unconsumed-polls", "binary-bytes", "missing-binary-expectation",
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fixture := loadRecordedFixture(t, "analyze_single")
				last := len(fixture.Interactions) - 1
				location := fixture.Interactions[0].Response.Headers["Operation-Location"]
				switch name {
				case "wrong-operation":
					location = strings.Replace(location, "/analyzerResults/", "/analyzerResults/other-", 1)
				case "cross-origin":
					location = strings.Replace(location, "sanitized.services.ai.azure.com", "example.com", 1)
				case "wrong-version":
					location = strings.Replace(location, cuclient.DefaultAPIVersion, cuclient.PreviewAPIVersion, 1)
				case "extra-query":
					location += "&unexpected=synthetic"
				case "wrong-terminal-id":
					var body map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(fixture.Interactions[last].Response.Body, &body))
					body["id"] = json.RawMessage(`"different-operation"`)
					updated, err := json.Marshal(body)
					require.NoError(t, err)
					fixture.Interactions[last].Response.Body = updated
				case "extra-poll":
					fixture.Interactions[last].Response = fixture.Interactions[1].Response
				case "unconsumed-polls":
					fixture.Interactions[1].Response = fixture.Interactions[last].Response
				}
				fixture.Interactions[0].Response.Headers["Operation-Location"] = location
				transport := &recordedTransport{fixture: fixture, binaryBody: []byte(recordedBinaryInput)}
				switch name {
				case "binary-bytes":
					transport.binaryBody = []byte("different synthetic input")
				case "missing-binary-expectation":
					transport.binaryBody = nil
				}
				client, err := cuclient.NewRESTTransport("https://sanitized.services.ai.azure.com",
					&recordedCredential{}, &cuclient.TransportOptions{Transport: transport})
				require.NoError(t, err)
				_, err = client.Analyze(t.Context(), cuclient.AnalyzeRequest{
					AnalyzerID: "prebuilt-layout", Mode: cuclient.AnalysisModeAsync,
					Input: cuclient.Input{
						Body: strings.NewReader(recordedBinaryInput), ContentType: "application/octet-stream",
					},
				})
				if name == "unconsumed-polls" {
					require.NoError(t, err)
					require.ErrorContains(t, transport.complete(), "unconsumed")
					assert.Equal(t, 2, transport.next)
				} else {
					require.Error(t, err, "altered recordings are synthetic failure contracts")
					if name == "wrong-terminal-id" {
						require.NoError(t, transport.complete())
					} else {
						require.Error(t, transport.complete())
					}
				}
			})
		})
	}
}
