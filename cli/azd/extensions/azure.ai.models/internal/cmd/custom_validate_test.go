// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"azure.ai.models/internal/preflight"
)

const (
	labelFixture = "azureml://registries/azureml/models/base/labels/latest"
	baseFixture  = "azureml://registries/azureml/models/base/versions/4"
)

type fakeValidationAPI struct {
	prepared    preflight.PrepareResponse
	assessed    preflight.AssessResponse
	prepare     preflight.PrepareRequest
	payload     preflight.Payload
	assessCalls int
}

func (f *fakeValidationAPI) PrepareModelValidation(
	_ context.Context, request preflight.PrepareRequest,
) (preflight.PrepareResponse, error) {
	f.prepare = request
	return f.prepared, nil
}

func (f *fakeValidationAPI) AssessModelValidation(
	_ context.Context, payload preflight.Payload,
) (preflight.AssessResponse, error) {
	f.payload = payload
	f.assessCalls++
	return f.assessed, nil
}

func TestValidateJSONOutcomes(t *testing.T) {
	dir := t.TempDir()
	pkg, err := preflight.OpenPackage(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer pkg.Close()
	for _, tc := range []struct {
		status, tokenizer string
		want              int
	}{
		{"validated", "pass", 0},
		{"validated_with_warnings", "warning", 2},
		{"mismatch", "fail", 3},
		{"unverified", "incomplete", 4},
		{"future_status", "pass", 4},
		{"validated", "future_check", 4},
	} {
		t.Run(tc.status+"/"+tc.tokenizer, func(t *testing.T) {
			report, err := json.Marshal(map[string]any{
				"status": tc.status, "resolvedBase": baseFixture, "additionalServerField": true,
				"checks": map[string]string{
					"package": "pass", "configuration": "pass", "weightStructure": "pass", "tokenizer": tc.tokenizer,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			api := &fakeValidationAPI{
				prepared: preflight.PrepareResponse{Ready: new(true), ResolvedBase: baseFixture},
				assessed: preflight.AssessResponse{Assessed: new(true), Result: report},
			}
			var out, progress bytes.Buffer
			err = runValidation(t.Context(), &out, &progress, api, pkg, validationFlags{
				target: preflight.Target, weightType: preflight.WeightType, baseModel: labelFixture,
				source: dir, output: "json",
			}, "")
			if code, ok := ValidationExitCode(err); code != tc.want || ok != (tc.want != 0) || (tc.want == 0 && err != nil) {
				t.Fatalf("want exit %d, got code %d, outcome=%v, error=%v", tc.want, code, ok, err)
			}
			var result validationOutput
			if err := json.Unmarshal(out.Bytes(), &result); err != nil || !result.Assessed ||
				result.RequestedBase != labelFixture || result.ExitCode != tc.want ||
				!bytes.Contains(result.Result, []byte(`"additionalServerField":true`)) ||
				result.Source.MetadataBytesSent != len(api.payload.Body) {
				t.Fatalf("unexpected JSON output: %s (%v)", out.String(), err)
			}
			if progress.Len() != 0 || api.assessCalls != 1 ||
				api.prepare.BaseModel != labelFixture || !bytes.Contains(api.payload.Body, []byte(baseFixture)) {
				t.Fatal("validation did not pin the requested label or wrote non-report output")
			}
		})
	}
}

func TestValidateRetainsPinnedBaseWhenCompareOmitsIt(t *testing.T) {
	dir := t.TempDir()
	pkg, err := preflight.OpenPackage(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer pkg.Close()

	for _, tc := range []struct {
		status string
		code   int
	}{
		{"mismatch", 3},
		{"unverified", 4},
	} {
		for _, output := range []string{"text", "json"} {
			t.Run(tc.status+"/"+output, func(t *testing.T) {
				api := &fakeValidationAPI{
					prepared: preflight.PrepareResponse{Ready: new(true), ResolvedBase: baseFixture},
					assessed: preflight.AssessResponse{Assessed: new(true), Result: json.RawMessage(
						`{"status":"` + tc.status + `","additionalServerField":{"retained":true}}`,
					)},
				}
				var out bytes.Buffer
				err := runValidation(t.Context(), &out, io.Discard, api, pkg, validationFlags{
					baseModel: labelFixture, source: dir, output: output,
				}, "")
				if code, ok := ValidationExitCode(err); !ok || code != tc.code {
					t.Fatalf("want exit %d, got %v", tc.code, err)
				}
				if output == "text" {
					if !strings.Contains(out.String(), "Requested base: "+labelFixture+"\n") ||
						!strings.Contains(out.String(), "Resolved base:  "+baseFixture+"\n") {
						t.Fatalf("expected both bases in report:\n%s", out.String())
					}
					return
				}
				var report struct {
					RequestedBase string `json:"requestedBase"`
					Result        struct {
						ResolvedBase          string          `json:"resolvedBase"`
						AdditionalServerField map[string]bool `json:"additionalServerField"`
					} `json:"result"`
				}
				if err := json.Unmarshal(out.Bytes(), &report); err != nil || report.RequestedBase != labelFixture ||
					report.Result.ResolvedBase != baseFixture || !report.Result.AdditionalServerField["retained"] {
					t.Fatalf("expected both bases and the unknown server field in JSON: %s (%v)", out.String(), err)
				}
			})
		}
	}
}

func TestValidateTextReport(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	pkg, err := preflight.OpenPackage(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer pkg.Close()
	api := &fakeValidationAPI{
		prepared: preflight.PrepareResponse{Ready: new(true), ResolvedBase: baseFixture},
		assessed: preflight.AssessResponse{Assessed: new(true), Result: json.RawMessage(`{
			"status":"validated_with_warnings",
			"resolvedBase":"` + baseFixture + `",
			"ruleset":"test-ruleset",
			"checks":{"package":"pass","configuration":"pass","weightStructure":"warning","tokenizer":"pass"},
			"findings":[{"kind":"warning","code":"WeightPrecisionChanged","subject":"checkpoint precision",
				"message":"The checkpoint uses F32.","remediation":"Review this permitted variation."}]
		}`)},
	}
	var out, progress bytes.Buffer
	err = runValidation(t.Context(), &out, &progress, api, pkg, validationFlags{
		target: preflight.Target, weightType: preflight.WeightType, baseModel: labelFixture,
		source: dir, output: "text",
	}, "")
	if code, ok := ValidationExitCode(err); !ok || code != 2 {
		t.Fatalf("want warnings exit code, got %v", err)
	}
	want := `
Result: VALIDATED WITH WARNINGS (ruleset test-ruleset)
Requested base: ` + labelFixture + `
Resolved base:  ` + baseFixture + `

  Check            Result
  package          pass
  configuration    pass
  weightStructure  warning
  tokenizer        pass

Warnings (1)
  [WeightPrecisionChanged] checkpoint precision
    The checkpoint uses F32.
    Next step: Review this permitted variation.

This is a pre-check. Registration validates the package again after upload.
Next: use the same project and source folder with the resolved base version above.
  azd ai models create --project-endpoint "<project-url>" --name "<model-name>" --weight-type FullWeight --base-model "<resolved-base-id>" --source "<same-folder>"
`
	if out.String() != want {
		t.Fatalf("unexpected report:\n%s\nwant:\n%s", out.String(), want)
	}
	for _, line := range []string{
		"Extracting metadata from " + dir + "\n",
		"  Files in package:     1 (2 B)\n",
		"  SafeTensors headers:  0\n",
		"  Metadata to send:     ",
		" (no weight data)\nValidating against the resolved base model...\n",
	} {
		if !strings.Contains(progress.String(), line) {
			t.Errorf("missing %q in progress:\n%s", line, progress.String())
		}
	}
}

func TestValidateArtifactProfile(t *testing.T) {
	dir := t.TempDir()
	pkg, err := preflight.OpenPackage(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer pkg.Close()
	for _, tc := range []struct {
		name, status, profile, classification string
		signals                               []string
		exitCode                              int
		notAssessed                           bool
	}{
		{
			name: "runtime dependent mismatch", status: "mismatch", exitCode: 3,
			profile:        `{"category":"RuntimeDependent","signals":["CustomPythonCode"]}`,
			classification: "RuntimeDependent", signals: []string{"CustomPythonCode"},
		},
		{
			name: "runtime dependent unverified", status: "unverified", exitCode: 4,
			profile:        `{"category":"RuntimeDependent","signals":["CustomPythonCode"]}`,
			classification: "RuntimeDependent", signals: []string{"CustomPythonCode"},
		},
		{
			name: "data only", status: "validated", exitCode: 0,
			profile: `{"category":"DataOnly","signals":[]}`, classification: "DataOnly",
		},
		{
			name: "data only mismatch", status: "mismatch", exitCode: 3,
			profile: `{"category":"DataOnly","signals":[]}`, classification: "DataOnly",
		},
		{
			name: "server category preserved", status: "unverified", exitCode: 4,
			profile:        `{"category":"FutureCategory","signals":["FutureSignal"]}`,
			classification: "FutureCategory", signals: []string{"FutureSignal"},
		},
		{name: "absent profile", status: "mismatch", exitCode: 3},
		{name: "not assessed", status: "unverified", exitCode: 4, notAssessed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := `{"assessed":true,"result":{"status":"` + tc.status + `","resolvedBase":"` + baseFixture +
				`","checks":{"package":"pass","configuration":"pass","weightStructure":"pass","tokenizer":"pass"}}`
			if tc.notAssessed {
				response = `{"assessed":false,"reason":"BaseExcluded"`
			}
			if tc.profile != "" {
				response += `,"artifactProfile":` + tc.profile
			}
			response += `}`
			var assessed preflight.AssessResponse
			if err := json.Unmarshal([]byte(response), &assessed); err != nil {
				t.Fatal(err)
			}
			for _, format := range []string{"text", "json"} {
				t.Run(format, func(t *testing.T) {
					api := &fakeValidationAPI{
						prepared: preflight.PrepareResponse{Ready: new(true), ResolvedBase: baseFixture},
						assessed: assessed,
					}
					var out bytes.Buffer
					err := runValidation(t.Context(), &out, io.Discard, api, pkg, validationFlags{
						target: preflight.Target, weightType: preflight.WeightType, baseModel: baseFixture,
						source: dir, output: format,
					}, "")
					code, outcome := ValidationExitCode(err)
					if code != tc.exitCode || outcome != (tc.exitCode != 0) || (tc.exitCode == 0 && err != nil) {
						t.Fatalf("want exit %d, got %v", tc.exitCode, err)
					}
					if format == "json" {
						var report struct {
							ArtifactProfile json.RawMessage `json:"artifactProfile"`
						}
						if err := json.Unmarshal(out.Bytes(), &report); err != nil {
							t.Fatal(err)
						}
						if tc.profile == "" {
							if report.ArtifactProfile != nil {
								t.Fatalf("absent profile must be omitted: %s", out.String())
							}
						} else if string(report.ArtifactProfile) != tc.profile {
							t.Fatalf("profile changed: %s", out.String())
						}
						return
					}
					wantStatus := strings.ToUpper(tc.status)
					if tc.notAssessed {
						wantStatus = "NOT ASSESSED"
					}
					if !strings.Contains(out.String(), "Result: "+wantStatus+"\n") {
						t.Fatalf("missing compatibility result: %s", out.String())
					}
					if tc.profile == "" {
						if strings.Contains(out.String(), "Artifact classification:") {
							t.Fatalf("absent profile must not be classified: %s", out.String())
						}
					} else if !strings.Contains(out.String(), "Artifact classification: "+tc.classification+"\n") {
						t.Fatalf("missing artifact classification: %s", out.String())
					}
					if len(tc.signals) == 0 && strings.Contains(out.String(), "Signals:") {
						t.Fatalf("empty signals should not add a section: %s", out.String())
					}
					for _, signal := range tc.signals {
						if !strings.Contains(out.String(), "Signals:\n  "+signal+"\n") {
							t.Fatalf("missing signal: %s", out.String())
						}
					}
				})
			}
		})
	}
}

func TestValidateTextDoesNotSuggestUploadForNonPassingResults(t *testing.T) {
	for _, tc := range []struct {
		name    string
		summary assessmentSummary
		reason  string
		want    string
	}{
		{
			name: "mismatch",
			summary: assessmentSummary{
				Status: "mismatch", ResolvedBase: baseFixture,
				Findings: []validationFinding{
					{Kind: "failure", Code: "ArchitectureMismatch", Subject: "config.json", Message: "Configuration differs."},
					{Kind: "incomplete", Code: "UnsupportedArtifactRepresentation", Subject: "checkpoint", Message: "Unknown layout."},
				},
			},
			want: "Failures (1)\n  [ArchitectureMismatch] config.json\n    Configuration differs.\n\n" +
				"Could not verify (1)\n  [UnsupportedArtifactRepresentation] checkpoint\n    Unknown layout.\n",
		},
		{
			name:    "unconfirmed pass",
			summary: assessmentSummary{Status: "validated", ResolvedBase: baseFixture},
			want:    "Result: UNVERIFIED\n",
		},
		{
			name:   "not assessed",
			reason: "BaseExcluded",
			want:   "Result: NOT ASSESSED\nReason: BaseExcluded\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := validationOutput{
				Assessed: tc.reason == "", Reason: tc.reason, RequestedBase: baseFixture, ExitCode: tc.summary.exitCode(),
			}
			report := formatValidationReport(result, tc.summary)
			if !strings.Contains(report, tc.want) || strings.Contains(report, "azd ai models create") {
				t.Fatalf("unexpected report:\n%s", report)
			}
		})
	}
}

func TestValidateSkipsAssessForExcludedBaseOrMalformedHeader(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "model.safetensors"), []byte("not-a-header"), 0o600); err != nil {
		t.Fatal(err)
	}
	pkg, err := preflight.OpenPackage(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer pkg.Close()
	flags := validationFlags{target: preflight.Target, weightType: preflight.WeightType, baseModel: labelFixture, output: "json"}
	api := &fakeValidationAPI{prepared: preflight.PrepareResponse{Ready: new(false), Reason: "BaseExcluded"}}
	var out bytes.Buffer
	err = runValidation(t.Context(), &out, io.Discard, api, pkg, flags, "")
	if code, ok := ValidationExitCode(err); !ok || code != 4 || api.assessCalls != 0 {
		t.Fatalf("unexpected exclusion outcome: %v", err)
	}
	var result validationOutput
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.Assessed ||
		result.Reason != "BaseExcluded" || result.Source.MetadataBytesSent != 0 {
		t.Fatalf("unexpected exclusion result: %s", out.String())
	}
	api.prepared = preflight.PrepareResponse{Ready: new(true), ResolvedBase: baseFixture}
	out.Reset()
	err = runValidation(t.Context(), &out, io.Discard, api, pkg, flags, "")
	if _, outcome := ValidationExitCode(err); outcome || err == nil ||
		!strings.Contains(err.Error(), "model.safetensors") || out.Len() != 0 || api.assessCalls != 0 {
		t.Fatalf("unsafe extraction did not stop the command: %v", err)
	}
}

func TestValidateRejectsLocalInputsBeforeCanaryAccess(t *testing.T) {
	for _, tc := range []struct {
		flag, value, message string
	}{
		{"--target", "fireworks", "--target must be managed-compute"},
		{"--weight-type", "LoRA", "--weight-type must be FullWeight"},
		{"--base-model", "FW-model", "--base-model must be azureml://"},
		{"--source", "https://example.test/weights?sig=secret", "--source must be a local model folder"},
		{"--project-endpoint", "", "--project-endpoint cannot be empty"},
		{"--save-payload", "", "--save-payload cannot be empty"},
		{"--output", "table", "--output must be text or json"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			cmd := NewRootCommand()
			cmd.SetArgs([]string{
				"validate", "--target", "managed-compute", "--weight-type", "FullWeight",
				"--base-model", baseFixture, "--source", "does-not-exist", tc.flag, tc.value,
			})
			err := cmd.ExecuteContext(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.message) || strings.Contains(err.Error(), "sig=secret") {
				t.Fatalf("unexpected argument error: %v", err)
			}
		})
	}
}

func TestValidateDefaultBuildChecksSourceFolder(t *testing.T) {
	cmd := NewRootCommand()
	cmd.SetArgs([]string{
		"validate", "--target", "managed-compute", "--weight-type", "FullWeight",
		"--base-model", baseFixture, "--source", filepath.Join(t.TempDir(), "missing"),
	})
	if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want missing source error with the default build, got %v", err)
	}
}

func TestValidateNoPromptRequiresResolvableEndpoint(t *testing.T) {
	t.Setenv("AZD_SERVER", "")
	err := resolveProjectEndpointWithOptions(t.Context(), &customFlags{}, false, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "--project-endpoint") {
		t.Fatalf("expected a noninteractive endpoint error, got %v", err)
	}
	if errors.Is(err, context.Canceled) {
		t.Fatal("validation should report missing configuration, not cancellation")
	}
}
