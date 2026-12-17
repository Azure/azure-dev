// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/inittelemetry"
	"azureaiagent/internal/pkg/recordproxy"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestLoadExplicitAzureYaml(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		content     string
		wantErr     string
		wantSuggest string
	}{
		{
			name: "unified project",
			content: `name: project
services:
  agent:
    host: azure.ai.agent
    kind: hosted
    name: assistant
`,
		},
		{
			name:        "bare hosted definition",
			content:     "kind: hosted\nname: assistant\n",
			wantErr:     "standalone agent definition with kind \"hosted\"",
			wantSuggest: "azure.ai.agent service",
		},
		{
			name:        "bare voice definition",
			content:     "kind: prompt-voice\nname: assistant\n",
			wantErr:     "standalone agent definition with kind \"prompt-voice\"",
			wantSuggest: "azure.ai.agent service",
		},
		{
			name:        "bare prompt definition",
			content:     "kind: prompt\nname: assistant\n",
			wantErr:     "standalone agent definition with kind \"prompt\"",
			wantSuggest: "azure.ai.agent service",
		},
		{
			name:        "agent manifest wrapper",
			content:     "template:\n  kind: hosted\n  name: assistant\n",
			wantErr:     "top-level 'template:'",
			wantSuggest: "azure.ai.agent service",
		},
		{
			name:    "project without agent service",
			content: "services:\n  web:\n    host: containerapp\n",
			wantErr: "does not declare an agent service",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "input.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tt.content), 0o600))

			content, err := loadExplicitAzureYaml(
				t.Context(), nil, &initFlags{templatePointer: path}, http.DefaultClient,
			)
			if tt.wantErr == "" {
				require.NoError(t, err)
				require.Equal(t, tt.content, string(content))
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
			if tt.wantSuggest != "" {
				localErr, ok := errors.AsType[*azdext.LocalError](err)
				require.True(t, ok)
				require.Contains(t, localErr.Suggestion, tt.wantSuggest)
			}
		})
	}
}

func TestValidateLocalExplicitAzureYaml(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name       string
		content    string
		pointer    string
		wantCached bool
		wantErr    string
	}{
		{
			name:       "valid unified project is cached",
			content:    "services:\n  agent:\n    host: azure.ai.agent\n    kind: prompt\n    name: agent\n",
			wantCached: true,
		},
		{
			name:    "standalone definition returns migration guidance",
			content: "kind: prompt\nname: agent\n",
			wantErr: "standalone agent definition",
		},
		{
			name:    "manifest wrapper returns migration guidance",
			content: "template:\n  kind: prompt\n  name: agent\n",
			wantErr: "top-level 'template:'",
		},
		{
			name: "invalid environment reference fails without a host",
			content: `services:
  agent:
    host: azure.ai.agent
    kind: hosted
    environmentVariables:
      - name: VALUE
        value: ${BAR:=x}
`,
			wantErr: "environmentVariables[0].value:",
		},
		{
			name:    "remote input remains deferred",
			pointer: "HTTPS://github.com/example/private/blob/main/azure.yaml",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pointer := tt.pointer
			if pointer == "" {
				pointer = filepath.Join(t.TempDir(), "azure.yaml")
				require.NoError(t, os.WriteFile(pointer, []byte(tt.content), 0o600))
			}

			ctx, timing := inittelemetry.NewContext(t.Context())
			content, cached, err := validateLocalExplicitAzureYaml(ctx, pointer)
			recorder := &initTimingRecorder{}
			timing.Flush(ctx, recorder)
			durations := recordedStepDurations(t, recorder, inittelemetry.TemplateLoading)
			if tt.pointer == "" {
				require.Len(t, durations, 1, "local reading and validation must be timed, including failures")
			} else {
				require.Empty(t, durations, "deferring a remote input does not load a template")
			}
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.False(t, cached)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantCached, cached)
			if cached {
				require.Equal(t, tt.content, string(content))
			}
		})
	}
}

func TestLoadExplicitAzureYamlRemote(t *testing.T) {
	t.Parallel()

	content := `services:
  agent:
    host: azure.ai.agent
    kind: prompt
`
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "https://api.github.com/repos/example/repo/contents/azure.yaml?ref=main", req.URL.String())
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewBufferString(content)),
			Header:     make(http.Header),
		}, nil
	})}

	pointer := "https://github.com/example/repo/blob/main/azure.yaml"
	ctx, timing := inittelemetry.NewContext(t.Context())
	cachedContent, cached, err := validateLocalExplicitAzureYaml(ctx, pointer)
	require.NoError(t, err)
	require.False(t, cached)
	require.Nil(t, cachedContent)
	got, err := loadExplicitAzureYaml(
		ctx,
		nil,
		&initFlags{templatePointer: pointer},
		client,
	)
	require.NoError(t, err)
	require.Equal(t, content, string(got))
	recorder := &initTimingRecorder{}
	timing.Flush(ctx, recorder)
	require.Len(t, recordedStepDurations(t, recorder, inittelemetry.TemplateLoading), 1)
}

func TestEnvironmentReferencePreflightBeforeScaffolding(t *testing.T) {
	for _, templateType := range []string{TemplateTypeAzureYaml, TemplateTypeAzd} {
		for _, layout := range []struct {
			name           string
			referenced     bool
			existingTarget bool
		}{
			{"inline-new-target", false, false},
			{"referenced-existing-target", true, true},
		} {
			for _, noPrompt := range []bool{false, true} {
				name := fmt.Sprintf("%s/%s/noPrompt=%t", templateType, layout.name, noPrompt)
				t.Run(name, func(t *testing.T) {
					root := t.TempDir()
					t.Chdir(root)
					target := filepath.Join(root, "target")
					envPath := filepath.Join(target, ".azure", "test", ".env")
					originalEnv := []byte("UNCHANGED=yes\n")
					if layout.existingTarget {
						require.NoError(t, os.MkdirAll(filepath.Dir(envPath), 0o700))
						require.NoError(t, os.WriteFile(envPath, originalEnv, 0o600))
					}
					source := t.TempDir()
					definition := []byte(`kind: hosted
name: sample
environmentVariables:
  - name: VALUE
    value: ${OUTER:-${NESTED}}
`)
					content := []byte("services:\n  sample:\n    host: azure.ai.agent\n")
					if layout.referenced {
						require.NoError(t, os.WriteFile(filepath.Join(source, "agent.yaml"), definition, 0o600))
						content = append(content, []byte("    $ref: ./agent.yaml\n")...)
					} else {
						for line := range strings.SplitSeq(strings.TrimSpace(string(definition)), "\n") {
							content = fmt.Appendf(content, "    %s\n", line)
						}
					}
					manifestPath := filepath.Join(source, "azure.yaml")
					require.NoError(t, os.WriteFile(manifestPath, content, 0o600))
					env := &testEnvironmentServiceServer{values: map[string]map[string]string{
						"test": {"UNCHANGED": "yes"},
					}}
					workflow := &testWorkflowServiceServer{}
					prompts := &testPromptServiceServer{}
					client := newTestAzdClient(t, env, workflow, prompts)
					flags := &initFlags{
						src: target, env: "test", noPrompt: noPrompt, templatePointer: manifestPath,
					}

					var err error
					if templateType == TemplateTypeAzureYaml {
						err = runInitFromAzureYaml(t.Context(), flags, client, http.DefaultClient,
							content, source, io.Discard)
					} else {
						err = runInitFromAzdTemplate(t.Context(), flags, client, http.DefaultClient,
							&AgentTemplate{Source: source}, io.Discard)
					}
					localErr, ok := errors.AsType[*azdext.LocalError](err)
					require.True(t, ok, "expected a validation error, got %v", err)
					require.Equal(t, azdext.LocalErrorCategoryValidation, localErr.Category)
					require.Equal(t, exterrors.CodeInvalidServiceConfig, localErr.Code)
					require.Contains(t, localErr.Message, `service "sample"`)
					require.Contains(t, localErr.Message, "environmentVariables[0].value:")
					require.NotEmpty(t, localErr.Suggestion)
					require.Zero(t, workflow.runCalls)
					require.Zero(t, env.getValuesCalls)
					require.Empty(t, env.setKeys)
					require.Equal(t, map[string]string{"UNCHANGED": "yes"}, env.values["test"])
					require.Empty(t, prompts.promptRequests)
					require.NoFileExists(t, filepath.Join(target, "azure.yaml"))
					if layout.existingTarget {
						after, err := os.ReadFile(envPath)
						require.NoError(t, err)
						require.Equal(t, originalEnv, after)
					} else {
						require.NoDirExists(t, target)
					}
					after, err := os.ReadFile(manifestPath)
					require.NoError(t, err)
					require.Equal(t, content, after)
				})
			}
		}
	}
}

func TestExplicitManifestErrorsRedactCredentials(t *testing.T) {
	t.Parallel()

	const source = "https://user:password@github.com/example/repo/blob/main/azure.yaml?sig=secret#fragment" //nolint:gosec // Test credential redaction.
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Body:       io.NopCloser(bytes.NewBufferString("not found")),
			Header:     make(http.Header),
		}, nil
	})}
	_, err := readExplicitManifestContent(
		t.Context(),
		source,
		client,
		func(context.Context, string) ([]byte, error) {
			return nil, errors.New("private repository access denied")
		},
	)
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	require.Equal(t, exterrors.CodeGitHubDownloadFailed, localErr.Code)
	require.Contains(t, localErr.Message, "private repository access denied")
	for _, sensitive := range []string{"user", "password", "sig", "secret", "fragment"} {
		require.NotContains(t, localErr.Message, sensitive)
		require.NotContains(t, localErr.Suggestion, sensitive)
		require.NotContains(t, err.Error(), sensitive)
	}
	require.Contains(t, localErr.Message, "https://github.com/example/repo/blob/main/azure.yaml")
}

func TestSafeInitSourceErrorRedactsNestedTransportURLs(t *testing.T) {
	t.Parallel()

	const (
		source = "https://example.com/azure.yaml"
		nested = "https://nested-user:nested-password@example.com/azure.yaml?sig=nested-secret#nested-fragment" //nolint:gosec // Test credential redaction.
	)
	for _, tt := range []struct {
		name string
		err  error
		want string
	}{
		{name: "DNS", err: &net.DNSError{Err: "no such host", Name: "example.com"}, want: "no such host"},
		{name: "TLS", err: errors.New("TLS handshake timeout"), want: "TLS handshake timeout"},
		{name: "deadline", err: context.DeadlineExceeded, want: "context deadline exceeded"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := fmt.Errorf(
				"download failed: %w",
				&url.Error{Op: "Get", URL: nested, Err: tt.err},
			)
			got := safeInitSourceError(err, source)
			require.Contains(t, got, tt.want)
			require.Contains(t, got, "https://example.com/azure.yaml")
			for _, sensitive := range []string{
				"nested-user", "nested-password", "sig", "nested-secret", "nested-fragment",
			} {
				require.NotContains(t, got, sensitive)
			}
		})
	}
}

func TestExplicitManifestCancellationIsPreserved(t *testing.T) {
	t.Parallel()

	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Body:       io.NopCloser(bytes.NewBufferString("not found")),
			Header:     make(http.Header),
		}, nil
	})}
	_, err := readExplicitManifestContent(
		t.Context(),
		"https://github.com/example/private/blob/main/azure.yaml",
		client,
		func(context.Context, string) ([]byte, error) {
			return nil, context.Canceled
		},
	)
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	require.Equal(t, exterrors.CodeCancelled, localErr.Code)
}

func TestExplicitManifestUnrecognizedGitHubFormsUseAuthenticatedFallback(t *testing.T) {
	t.Parallel()

	for _, source := range []string{
		"https://api.github.com/repos/example/private/contents/azure.yaml?ref=main",
		"https://github.contoso.com/example/private/blob/main/azure.yaml",
	} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			const content = "services:\n  agent:\n    host: azure.ai.agent\n    kind: prompt\n"
			var gotSource string
			got, err := readExplicitManifestContent(
				t.Context(),
				source,
				&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					t.Fatal("unrecognized URL must not use the public GitHub downloader")
					return nil, nil
				})},
				func(_ context.Context, pointer string) ([]byte, error) {
					gotSource = pointer
					return []byte(content), nil
				},
			)
			require.NoError(t, err)
			require.Equal(t, source, gotSource)
			require.Equal(t, content, string(got))
		})
	}
}

func TestExplicitManifestAuthenticatedFallbackErrorsAreAuthoritative(t *testing.T) {
	t.Parallel()

	// #nosec G101 -- intentional credential-bearing URL verifies non-disclosure

	const source = "https://user:password@github.contoso.com/example/private/blob/main/azure.yaml?sig=secret#fragment"
	wantErr := exterrors.Validation(
		exterrors.CodeInvalidManifestPointer,
		"unsupported GitHub host",
		"use a supported GitHub Enterprise URL",
	)
	_, err := readExplicitManifestContent(
		t.Context(),
		source,
		http.DefaultClient,
		func(context.Context, string) ([]byte, error) {
			return nil, wantErr
		},
	)
	require.ErrorIs(t, err, wantErr)
	for _, sensitive := range []string{"user", "password", "sig", "secret", "fragment"} {
		require.NotContains(t, err.Error(), sensitive)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestInspectAzureYaml(t *testing.T) {
	tests := []struct {
		name             string
		content          string
		wantServices     bool
		wantAgentService bool
	}{
		{
			name: "unified azure.yaml with split foundry hosts",
			content: `name: foundry-simple
services:
  ai-project:
    host: azure.ai.project
  summarize:
    host: azure.ai.skill
    instructions: Summarize the user's input.
  assistant:
    host: azure.ai.agent
    uses:
      - summarize
    kind: hosted
`,
			wantServices:     true,
			wantAgentService: true,
		},
		{
			name: "prompt-only azure.yaml",
			content: `name: prompt-only
services:
  agent:
    host: azure.ai.agent
    kind: prompt
    model: gpt-5.6-luna
`,
			wantServices:     true,
			wantAgentService: true,
		},
		{
			name: "unsupported microsoft.foundry host",
			content: `name: foundry-legacy
services:
  agents:
    host: microsoft.foundry
`,
			wantServices: true,
		},
		{
			name: "unified azure.yaml with only sibling Foundry hosts",
			content: `name: foundry-resources
services:
  ai-project:
    host: azure.ai.project
  search-connection:
    host: azure.ai.connection
  toolbox:
    host: azure.ai.toolbox
  summarize:
    host: azure.ai.skill
  daily-report:
    host: azure.ai.routine
`,
			wantServices: true,
		},
		{
			name: "agent manifest with top-level template",
			content: `name: my-agent
template:
  kind: hosted
  name: my-agent
parameters: {}
resources: []
`,
			wantServices: false,
		},
		{
			name: "azure.yaml with only non-foundry services",
			content: `name: web-app
services:
  web:
    host: containerapp
    language: js
`,
			wantServices: true,
		},
		{
			name:    "empty content",
			content: "",
		},
		{
			name:    "malformed yaml",
			content: "name: [unterminated",
		},
		{
			name: "services present but not a map",
			content: `name: broken
services: just-a-string
`,
		},
		{
			name: "service without host",
			content: `name: foundry-noisy
services:
  ai-project:
    deployments: []
`,
			wantServices: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info, err := inspectAzureYaml([]byte(tt.content), "")
			require.NoError(t, err)
			require.Equal(t, tt.wantServices, info.hasServices)
			require.Equal(t, tt.wantAgentService, info.hasAgentService)
		})
	}
}

func TestInspectAzureYamlPromptOnly(t *testing.T) {
	t.Parallel()

	promptOnly, err := inspectAzureYaml([]byte(`services:
  prompt:
    host: azure.ai.agent
    kind: prompt
`), "")
	require.NoError(t, err)
	require.True(t, promptOnly.promptOnly())

	managed, err := inspectAzureYaml([]byte(`services:
  managed:
    host: azure.ai.agent
    kind: prompt
    harness:
      kind: microsoft_copilot_preview
`), "")
	require.NoError(t, err)
	require.True(t, managed.promptOnly())

	mixed, err := inspectAzureYaml([]byte(`services:
  prompt:
    host: azure.ai.agent
    kind: prompt
  hosted:
    host: azure.ai.agent
    kind: hosted
`), "")
	require.NoError(t, err)
	require.False(t, mixed.promptOnly())

	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "agent.yaml"), []byte(`
kind: prompt
`), 0o600))
	resolved, err := inspectAzureYaml([]byte(`services:
  prompt:
    host: azure.ai.agent
    $ref: ./agent.yaml
`), root)
	require.NoError(t, err)
	require.True(t, resolved.promptOnly())
}

func TestPrintPromptInitNextSteps(t *testing.T) {
	t.Run("needs provision", func(t *testing.T) {
		stdout := withCapturedStdout(t, func() {
			printPromptInitNextSteps("prompt-agent", true)
		})

		require.Contains(t, stdout, "  cd prompt-agent\n")
		require.Contains(t, stdout, "azd up")
		require.NotContains(t, stdout, "azd deploy")
		require.Contains(t, stdout, `azd ai agent invoke "hello"`)
		require.NotContains(t, stdout, "azd ai agent run")
		require.NotContains(t, stdout, "--local")
	})

	t.Run("ready to deploy", func(t *testing.T) {
		stdout := withCapturedStdout(t, func() {
			printPromptInitNextSteps("prompt-agent", false)
		})

		require.Contains(t, stdout, "  cd prompt-agent\n")
		require.Contains(t, stdout, "azd deploy")
		require.NotContains(t, stdout, "azd up")
		require.Contains(t, stdout, `azd ai agent invoke "hello"`)
		require.NotContains(t, stdout, "azd ai agent run")
		require.NotContains(t, stdout, "--local")
	})

	t.Run("adoption prompt-only state aware", func(t *testing.T) {
		envServer := &testEnvironmentServiceServer{
			current: &azdext.Environment{Name: "dev"},
			values: map[string]map[string]string{
				"dev": {
					"FOUNDRY_PROJECT_ENDPOINT": "https://acct.services.ai.azure.com/api/projects/proj",
				},
			},
		}
		projServer := &recordingProjectServer{
			existing: map[string]*azdext.ServiceConfig{
				"agent": {
					Name: "agent",
					Host: AiAgentHost,
					AdditionalProperties: mustStruct(t, map[string]any{
						"kind": "prompt", "name": "agent", "model": "gpt-4.1-mini", "instructions": "i",
					}),
				},
			},
		}
		grpcServer := grpc.NewServer()
		azdext.RegisterEnvironmentServiceServer(grpcServer, envServer)
		azdext.RegisterProjectServiceServer(grpcServer, projServer)
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		go func() { _ = grpcServer.Serve(listener) }()
		t.Cleanup(func() {
			grpcServer.Stop()
			_ = listener.Close()
		})
		client, err := azdext.NewAzdClient(azdext.WithAddress(listener.Addr().String()))
		require.NoError(t, err)
		t.Cleanup(func() { client.Close() })

		readyStdout := withCapturedStdout(t, func() {
			printAdoptionNextSteps(t.Context(), client, "prompt-agent", true)
		})
		require.Contains(t, readyStdout, "azd deploy")
		require.NotContains(t, readyStdout, "azd up")

		require.NoError(t, syncAdoptedPendingModelDeploymentSignal(
			t.Context(), client, "dev", &initFlags{model: "gpt-4.1-mini"}, false,
		))
		pendingStdout := withCapturedStdout(t, func() {
			printAdoptionNextSteps(t.Context(), client, "prompt-agent", true)
		})
		require.Contains(t, pendingStdout, "azd up")
		require.NotContains(t, pendingStdout, "azd deploy")
	})
}

func TestFinalizeAdoptedProject_PendingModelDeploymentSignalAndNextSteps(t *testing.T) {
	const projectID = "/subscriptions/sub/resourceGroups/rg/providers/" +
		"Microsoft.CognitiveServices/accounts/acct/projects/proj"

	templateDeployment := func(name string) map[string]any {
		return map[string]any{
			"name": name,
			"model": map[string]any{
				"name": "gpt-4.1-mini", "format": "OpenAI", "version": "2025-04-14",
			},
			"sku": map[string]any{"name": "GlobalStandard", "capacity": 10},
		}
	}

	for _, tt := range []struct {
		name               string
		templateDeploys    []any
		flags              initFlags
		plan               adoptedProjectPreflight
		initialPending     string
		reconciledEnvValue string
		wantPending        string
		wantContains       string
		wantNotContains    string
	}{
		{
			name:            "existing project with unmatched template deployments sets pending signal",
			templateDeploys: []any{templateDeployment("template-chat")},
			flags: initFlags{
				noPrompt:          true,
				projectResourceId: projectID,
			},
			wantPending:     "model_deployment",
			wantContains:    "azd up",
			wantNotContains: "azd deploy",
		},
		{
			name:            "existing project with reconciled empty deployments clears pending signal",
			templateDeploys: []any{templateDeployment("template-chat")},
			flags: initFlags{
				noPrompt:          true,
				projectResourceId: projectID,
			},
			initialPending:     "model_deployment",
			reconciledEnvValue: "[]",
			wantPending:        "",
			wantContains:       "azd deploy",
			wantNotContains:    "azd up",
		},
		{
			name: "existing project with --model via configureAdoptedModel sets pending signal",
			flags: initFlags{
				noPrompt:          true,
				projectResourceId: projectID,
				model:             "gpt-4.1-mini",
			},
			wantPending:     "model_deployment",
			wantContains:    "azd up",
			wantNotContains: "azd deploy",
		},
		{
			name: "existing project with --model-deployment replacing one of two keeps pending signal",
			templateDeploys: []any{
				templateDeployment("template-chat"),
				templateDeployment("template-embed"),
			},
			flags: initFlags{
				noPrompt:          true,
				projectResourceId: projectID,
				modelDeployment:   "existing-gpt",
			},
			plan:            adoptedProjectPreflight{replacedDeployment: "template-chat"},
			wantPending:     "model_deployment",
			wantContains:    "azd up",
			wantNotContains: "azd deploy",
		},
		{
			name:            "existing project with --model-deployment replacing only deployment clears pending signal",
			templateDeploys: []any{templateDeployment("template-chat")},
			flags: initFlags{
				noPrompt:          true,
				projectResourceId: projectID,
				modelDeployment:   "existing-gpt",
			},
			plan:            adoptedProjectPreflight{replacedDeployment: "template-chat"},
			initialPending:  "model_deployment",
			wantPending:     "",
			wantContains:    "azd deploy",
			wantNotContains: "azd up",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bin := t.TempDir()
			//nolint:gosec // fake credential for offline HTTP assertions
			token := `{"token":"offline-test-token","expiresOn":"2099-01-01T00:00:00Z"}`
			name, script := "azd", "#!/bin/sh\nprintf '%s\\n' '"+token+"'\n"
			if runtime.GOOS == "windows" {
				name, script = "azd.cmd", "@echo off\r\necho "+token+"\r\n"
			}
			executable := filepath.Join(bin, name)
			require.NoError(t, os.WriteFile(executable, []byte(script), 0o600))
			//nolint:gosec // the offline fixture must execute on Unix
			require.NoError(t, os.Chmod(executable, 0o700))
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

			root := t.TempDir()
			t.Chdir(root)
			azureYaml := "name: adopted\ninfra:\n  provider: microsoft.foundry\nservices:\n" +
				"  ai-project:\n    host: azure.ai.project\n" +
				"  agent:\n    host: azure.ai.agent\n    kind: prompt\n    name: sample-agent\n" +
				"    model: gpt-4.1-mini\n    instructions: hi\n"
			require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte(azureYaml), 0o600))

			originalTransport := recordproxy.Transport
			recordproxy.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := `{"value":[]}`
				switch {
				case strings.Contains(req.URL.Path, "/projects/proj") &&
					!strings.Contains(req.URL.Path, "/agents") &&
					!strings.Contains(req.URL.Path, "/connections"):
					body = fmt.Sprintf(
						`{"id":%q,"name":"acct/proj","location":"eastus2",`+
							`"properties":{"endpoints":{"AI Foundry API":`+
							`"https://acct.services.ai.azure.com/api/projects/proj"}}}`,
						projectID,
					)
				case strings.Contains(req.URL.Path, "/deployments"):
					body = `{"value":[{"name":"existing-gpt","properties":{"model":{` +
						`"name":"gpt-4.1-mini","format":"OpenAI","version":"2025-04-14"}},` +
						`"sku":{"name":"GlobalStandard","capacity":10}}]}`
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    req,
				}, nil
			})
			t.Cleanup(func() { recordproxy.Transport = originalTransport })

			envValues := map[string]string{
				"AZURE_SUBSCRIPTION_ID": "sub",
				"AZURE_LOCATION":        "eastus2",
			}
			if tt.initialPending != "" {
				envValues[pendingProvisionEnvVar] = tt.initialPending
			}
			envServer := &reuseInitACREnvironmentServer{
				current:      &azdext.Environment{Name: "dev"},
				environments: map[string]*azdext.Environment{"dev": {Name: "dev"}},
				values:       map[string]map[string]string{"dev": envValues},
			}

			projectProps := map[string]any{}
			if len(tt.templateDeploys) > 0 {
				projectProps["deployments"] = tt.templateDeploys
			}
			projServer := &recordingProjectServer{
				projectPath: root,
				existing: map[string]*azdext.ServiceConfig{
					"ai-project": {
						Name:                 "ai-project",
						Host:                 AiProjectHost,
						AdditionalProperties: mustStruct(t, projectProps),
					},
					"agent": {
						Name: "agent",
						Host: AiAgentHost,
						AdditionalProperties: mustStruct(t, map[string]any{
							"kind": "prompt", "name": "sample-agent",
							"model": "gpt-4.1-mini", "instructions": "hi",
						}),
					},
				},
			}

			workflowServer := &testWorkflowServiceServer{}
			if tt.reconciledEnvValue != "" {
				workflowServer.runHook = func() {
					envValues[projectDeploymentsEnvKey] = tt.reconciledEnvValue
				}
			}

			grpcServer := grpc.NewServer()
			azdext.RegisterEnvironmentServiceServer(grpcServer, envServer)
			azdext.RegisterProjectServiceServer(grpcServer, projServer)
			azdext.RegisterWorkflowServiceServer(grpcServer, workflowServer)
			azdext.RegisterPromptServiceServer(grpcServer, &helpersPromptServer{})
			azdext.RegisterAccountServiceServer(grpcServer, &projectSetupAccountServer{})
			azdext.RegisterAiModelServiceServer(grpcServer, &managedInitAiModelServer{})

			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			go func() { _ = grpcServer.Serve(listener) }()
			t.Cleanup(func() {
				grpcServer.Stop()
				_ = listener.Close()
			})

			client, err := azdext.NewAzdClient(azdext.WithAddress(listener.Addr().String()))
			require.NoError(t, err)
			t.Cleanup(func() { client.Close() })

			flags := tt.flags
			var runErr error
			stdout := withCapturedStdout(t, func() {
				runErr = finalizeAdoptedProject(
					t.Context(), &flags, client, "dev", "adopted", true, "",
					TemplateTypeAzd, tt.plan,
				)
			})
			require.NoError(t, runErr)
			require.Equal(t, tt.wantPending, envServer.values["dev"][pendingProvisionEnvVar])
			require.Contains(t, stdout, tt.wantContains)
			require.NotContains(t, stdout, tt.wantNotContains)
		})
	}
}

type managedInitAiModelServer struct {
	azdext.UnimplementedAiModelServiceServer
}

func (*managedInitAiModelServer) ListModels(
	context.Context, *azdext.ListModelsRequest,
) (*azdext.ListModelsResponse, error) {
	return &azdext.ListModelsResponse{
		Models: []*azdext.AiModel{
			{
				Name:      "gpt-4.1-mini",
				Locations: []string{"eastus2"},
				Versions: []*azdext.AiModelVersion{
					{Version: "2025-04-14", IsDefault: true},
				},
			},
		},
	}, nil
}

func (*managedInitAiModelServer) ResolveModelDeployments(
	context.Context, *azdext.ResolveModelDeploymentsRequest,
) (*azdext.ResolveModelDeploymentsResponse, error) {
	return &azdext.ResolveModelDeploymentsResponse{
		Deployments: []*azdext.AiModelDeployment{
			{
				ModelName: "gpt-4.1-mini",
				Format:    "OpenAI",
				Version:   "2025-04-14",
				Sku:       &azdext.AiModelSku{Name: "GlobalStandard"},
				Capacity:  10,
			},
		},
	}, nil
}

func TestRunInitManaged_PendingModelDeploymentSignalAndNextSteps(t *testing.T) {
	const projectID = "/subscriptions/sub/resourceGroups/rg/providers/" +
		"Microsoft.CognitiveServices/accounts/acct/projects/proj"

	for _, tt := range []struct {
		name            string
		flags           initFlags
		initialPending  string
		wantPending     string
		wantContains    string
		wantNotContains string
	}{
		{
			name: "existing project with new model deployment requires provision",
			flags: initFlags{
				noPrompt:          true,
				agentName:         "test-agent",
				projectResourceId: projectID,
				model:             "gpt-4.1-mini",
			},
			wantPending:     "model_deployment",
			wantContains:    "azd up",
			wantNotContains: "azd deploy",
		},
		{
			name: "existing project with existing model deployment clears pending signal",
			flags: initFlags{
				noPrompt:          true,
				agentName:         "test-agent",
				projectResourceId: projectID,
				modelDeployment:   "existing-gpt",
			},
			initialPending:  "model_deployment",
			wantPending:     "",
			wantContains:    "azd deploy",
			wantNotContains: "azd up",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bin := t.TempDir()
			//nolint:gosec // fake credential for offline HTTP assertions
			token := `{"token":"offline-test-token","expiresOn":"2099-01-01T00:00:00Z"}`
			name, script := "azd", "#!/bin/sh\nprintf '%s\\n' '"+token+"'\n"
			if runtime.GOOS == "windows" {
				name, script = "azd.cmd", "@echo off\r\necho "+token+"\r\n"
			}
			executable := filepath.Join(bin, name)
			require.NoError(t, os.WriteFile(executable, []byte(script), 0o600))
			//nolint:gosec // the offline fixture must execute on Unix
			require.NoError(t, os.Chmod(executable, 0o700))
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

			root := t.TempDir()
			t.Chdir(root)
			require.NoError(t, os.WriteFile(
				filepath.Join(root, "azure.yaml"),
				[]byte("name: test\nservices:\n  ai-project:\n    host: azure.ai.project\n"),
				0o600,
			))

			originalTransport := recordproxy.Transport
			recordproxy.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := `{"value":[]}`
				switch {
				case strings.Contains(req.URL.Path, "/projects/proj"):
					body = fmt.Sprintf(
						`{"id":%q,"name":"acct/proj","location":"eastus2",`+
							`"properties":{"endpoints":{"AI Foundry API":`+
							`"https://acct.services.ai.azure.com/api/projects/proj"}}}`,
						projectID,
					)
				case strings.Contains(req.URL.Path, "/deployments"):
					body = `{"value":[{"name":"existing-gpt","properties":{"model":{` +
						`"name":"gpt-4.1-mini","format":"OpenAI","version":"2025-04-14"}},` +
						`"sku":{"name":"GlobalStandard","capacity":10}}]}`
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    req,
				}, nil
			})
			t.Cleanup(func() { recordproxy.Transport = originalTransport })

			envValues := map[string]string{
				"AZURE_SUBSCRIPTION_ID": "sub",
				"AZURE_LOCATION":        "eastus2",
			}
			if tt.initialPending != "" {
				envValues[pendingProvisionEnvVar] = tt.initialPending
			}
			envServer := &reuseInitACREnvironmentServer{
				current:      &azdext.Environment{Name: "dev"},
				environments: map[string]*azdext.Environment{"dev": {Name: "dev"}},
				values:       map[string]map[string]string{"dev": envValues},
			}
			projServer := &recordingProjectServer{
				projectPath: root,
				existing: map[string]*azdext.ServiceConfig{
					"ai-project": {Name: "ai-project", Host: AiProjectHost},
				},
			}

			grpcServer := grpc.NewServer()
			azdext.RegisterEnvironmentServiceServer(grpcServer, envServer)
			azdext.RegisterProjectServiceServer(grpcServer, projServer)
			azdext.RegisterWorkflowServiceServer(grpcServer, &testWorkflowServiceServer{})
			azdext.RegisterPromptServiceServer(grpcServer, &helpersPromptServer{})
			azdext.RegisterAccountServiceServer(grpcServer, &projectSetupAccountServer{})
			azdext.RegisterAiModelServiceServer(grpcServer, &managedInitAiModelServer{})
			registerInitBetaProject(grpcServer, projServer)

			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			go func() { _ = grpcServer.Serve(listener) }()
			t.Cleanup(func() {
				grpcServer.Stop()
				_ = listener.Close()
			})

			client, err := azdext.NewAzdClient(azdext.WithAddress(listener.Addr().String()))
			require.NoError(t, err)
			t.Cleanup(func() { client.Close() })

			flags := tt.flags
			var runErr error
			stdout := withCapturedStdout(t, func() {
				runErr = runInitManaged(t.Context(), &flags, client, "")
			})
			require.NoError(t, runErr)
			require.Equal(t, tt.wantPending, envServer.values["dev"][pendingProvisionEnvVar])
			require.Contains(t, stdout, tt.wantContains)
			require.NotContains(t, stdout, tt.wantNotContains)
		})
	}
}

type managedInitCancelRaiPromptServer struct {
	helpersPromptServer
}

func (s *managedInitCancelRaiPromptServer) Select(
	ctx context.Context, req *azdext.SelectRequest,
) (*azdext.SelectResponse, error) {
	if strings.Contains(req.GetOptions().GetMessage(), "Responsible AI policy") {
		return nil, status.Error(codes.Canceled, "cancelled")
	}
	return s.helpersPromptServer.Select(ctx, req)
}

func (*managedInitCancelRaiPromptServer) PromptAiDeployment(
	_ context.Context, req *azdext.PromptAiDeploymentRequest,
) (*azdext.PromptAiDeploymentResponse, error) {
	return &azdext.PromptAiDeploymentResponse{
		Deployment: &azdext.AiModelDeployment{
			ModelName: req.GetModelName(),
			Format:    "OpenAI",
			Version:   "2025-04-14",
			Sku:       &azdext.AiModelSku{Name: "GlobalStandard"},
			Capacity:  10,
		},
	}, nil
}

func TestRunInitManaged_PreservesPendingSignalBeforeModelAuthoringCompletes(t *testing.T) {
	const projectID = "/subscriptions/sub/resourceGroups/rg/providers/" +
		"Microsoft.CognitiveServices/accounts/acct/projects/proj"

	for _, tt := range []struct {
		name           string
		flags          initFlags
		initialPending string
		workflowFailOn string
		wantErrCode    string
		wantPending    string
	}{
		{
			name: "new model cancelled during RAI policy picker leaves pending signal empty",
			flags: initFlags{
				noPrompt:          false,
				agentName:         "test-agent",
				description:       "desc",
				instructions:      "helpful",
				projectResourceId: projectID,
				model:             "gpt-4.1-mini",
			},
			wantErrCode: exterrors.CodeCancelled,
			wantPending: "",
		},
		{
			name: "existing deployment cancelled during RAI policy picker preserves pending signal",
			flags: initFlags{
				noPrompt:          false,
				agentName:         "test-agent",
				description:       "desc",
				instructions:      "helpful",
				projectResourceId: projectID,
				modelDeployment:   "existing-gpt",
			},
			initialPending: "model_deployment",
			wantErrCode:    exterrors.CodeCancelled,
			wantPending:    "model_deployment",
		},
		{
			name: "deployment authoring workflow failure leaves pending signal unchanged",
			flags: initFlags{
				noPrompt:          true,
				agentName:         "test-agent",
				projectResourceId: projectID,
				model:             "gpt-4.1-mini",
			},
			workflowFailOn: "deployment",
			wantErrCode:    exterrors.CodeDeploymentAuthoringFailed,
			wantPending:    "",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bin := t.TempDir()
			//nolint:gosec // fake credential for offline HTTP assertions
			token := `{"token":"offline-test-token","expiresOn":"2099-01-01T00:00:00Z"}`
			name, script := "azd", "#!/bin/sh\nprintf '%s\\n' '"+token+"'\n"
			if runtime.GOOS == "windows" {
				name, script = "azd.cmd", "@echo off\r\necho "+token+"\r\n"
			}
			executable := filepath.Join(bin, name)
			require.NoError(t, os.WriteFile(executable, []byte(script), 0o600))
			//nolint:gosec // the offline fixture must execute on Unix
			require.NoError(t, os.Chmod(executable, 0o700))
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

			root := t.TempDir()
			t.Chdir(root)
			require.NoError(t, os.WriteFile(
				filepath.Join(root, "azure.yaml"),
				[]byte("name: test\nservices:\n  ai-project:\n    host: azure.ai.project\n"),
				0o600,
			))

			originalTransport := recordproxy.Transport
			recordproxy.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := `{"value":[]}`
				switch {
				case strings.Contains(req.URL.Path, "/projects/proj"):
					body = fmt.Sprintf(
						`{"id":%q,"name":"acct/proj","location":"eastus2",`+
							`"properties":{"endpoints":{"AI Foundry API":`+
							`"https://acct.services.ai.azure.com/api/projects/proj"}}}`,
						projectID,
					)
				case strings.Contains(req.URL.Path, "/deployments"):
					body = `{"value":[{"name":"existing-gpt","properties":{"model":{` +
						`"name":"gpt-4.1-mini","format":"OpenAI","version":"2025-04-14"}},` +
						`"sku":{"name":"GlobalStandard","capacity":10}}]}`
				case strings.Contains(req.URL.Path, "/raiPolicies"):
					body = `{"value":[{"id":"/subscriptions/sub/resourceGroups/rg/providers/` +
						`Microsoft.CognitiveServices/accounts/acct/raiPolicies/Microsoft.DefaultV2",` +
						`"name":"Microsoft.DefaultV2","properties":{"basePolicyName":"Microsoft.Default"}}]}`
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    req,
				}, nil
			})
			t.Cleanup(func() { recordproxy.Transport = originalTransport })

			envValues := map[string]string{
				"AZURE_SUBSCRIPTION_ID": "sub",
				"AZURE_LOCATION":        "eastus2",
			}
			if tt.initialPending != "" {
				envValues[pendingProvisionEnvVar] = tt.initialPending
			}
			envServer := &reuseInitACREnvironmentServer{
				current:      &azdext.Environment{Name: "dev"},
				environments: map[string]*azdext.Environment{"dev": {Name: "dev"}},
				values:       map[string]map[string]string{"dev": envValues},
			}
			projServer := &recordingProjectServer{
				projectPath: root,
				existing: map[string]*azdext.ServiceConfig{
					"ai-project": {Name: "ai-project", Host: AiProjectHost},
				},
			}
			workflowServer := &testWorkflowServiceServer{}
			workflowServer.runHook = func() {
				if tt.workflowFailOn != "" &&
					strings.Contains(workflowServer.request.GetWorkflow().GetName(), tt.workflowFailOn) {
					workflowServer.runErr = status.Error(codes.Internal, "deployment add failed")
				}
			}
			promptServer := &managedInitCancelRaiPromptServer{
				promptValue: "gpt-4.1-mini",
			}

			grpcServer := grpc.NewServer()
			azdext.RegisterEnvironmentServiceServer(grpcServer, envServer)
			azdext.RegisterProjectServiceServer(grpcServer, projServer)
			azdext.RegisterWorkflowServiceServer(grpcServer, workflowServer)
			azdext.RegisterPromptServiceServer(grpcServer, promptServer)
			azdext.RegisterAccountServiceServer(grpcServer, &projectSetupAccountServer{})
			azdext.RegisterAiModelServiceServer(grpcServer, &managedInitAiModelServer{})
			registerInitBetaProject(grpcServer, projServer)

			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			go func() { _ = grpcServer.Serve(listener) }()
			t.Cleanup(func() {
				grpcServer.Stop()
				_ = listener.Close()
			})

			client, err := azdext.NewAzdClient(azdext.WithAddress(listener.Addr().String()))
			require.NoError(t, err)
			t.Cleanup(func() { client.Close() })

			flags := tt.flags
			var runErr error
			_ = withCapturedStdout(t, func() {
				runErr = runInitManaged(t.Context(), &flags, client, "")
			})
			require.Error(t, runErr)
			localErr, ok := errors.AsType[*azdext.LocalError](runErr)
			require.True(t, ok, "expected LocalError, got %T: %v", runErr, runErr)
			require.Equal(t, tt.wantErrCode, localErr.Code)
			require.Equal(t, tt.wantPending, envServer.values["dev"][pendingProvisionEnvVar])
		})
	}
}

// Prompt-only adoption preserves paths in each shell's navigation hint.
func TestPrintPromptInitNextSteps_PreexistingTargetIsShellSafe(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tt := range []struct {
		dir  string
		want string
	}{
		{"my-$USER", "cd 'my-$USER'"},
		{"my-$(whoami)", "cd 'my-$(whoami)'"},
		{"it's", `cd 'it'\''s'`},
		{"tab\there", "cd 'tab\there'"},
		{"My Agent", "cd 'My Agent'"},
		{"Bob's Agent", `cd 'Bob'\''s Agent'`},
		{"my~agent", "cd 'my~agent'"},
		{"agent[1]", "cd 'agent[1]'"},
		{"my-%PATH%", "cd 'my-%PATH%'"},
		{"my-!PATH!", "cd 'my-!PATH!'"},
	} {
		t.Run(tt.dir, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.ContainsAny(tt.dir, "\t") {
				t.Skip("tab is not valid in Windows file names")
			}
			require.NoError(t, os.Mkdir(tt.dir, 0o700))
			display := folderDisplayForSubdir(tt.dir)
			require.Equal(t, tt.dir, display)

			stdout := withCapturedStdout(t, func() {
				printPromptInitNextSteps(display, true)
			})
			require.Contains(t, stdout, "  "+tt.want+"\n")
			require.Contains(t, stdout, "  Set-Location -LiteralPath '"+
				strings.ReplaceAll(tt.dir, "'", "''")+"'\n")
			if strings.ContainsAny(tt.dir, "%!") {
				require.Contains(t, stdout, "cmd.exe: use a shell-specific alternative above")
			} else {
				require.Contains(t, stdout, "  cd /d \""+tt.dir+"\"\n")
			}
			require.Contains(t, stdout, "# POSIX shells:")
			require.Contains(t, stdout, "# PowerShell:")
			require.Contains(t, stdout, "azd up")
		})
	}
}

func TestDeclaresAgentService_LocalServiceRef(t *testing.T) {
	root := t.TempDir()
	refPath := filepath.Join(root, "services", "agent.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(refPath), 0700))
	require.NoError(t, os.WriteFile(refPath, []byte("kind: hosted\n"), 0600))

	content := []byte(`name: foundry-ref
services:
  ai-project:
    host: azure.ai.project
  assistant:
    host: azure.ai.agent
    $ref: ./services/agent.yaml
`)

	info, err := inspectAzureYaml(content, root)
	require.NoError(t, err)
	require.True(t, info.hasServices)
	require.True(t, info.hasAgentService)
	require.False(t, info.hasUnresolvedRefs)
}

func TestInspectAzureYaml_LocalServiceRefValidation(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "services"), 0700))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "services", "project.yaml"),
		[]byte("host: azure.ai.project\n"),
		0600,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "services", "agent.yaml"),
		[]byte("host: azure.ai.agent\n"),
		0600,
	))

	t.Run("non-Agent ref", func(t *testing.T) {
		info, err := inspectAzureYaml([]byte(`services:
  project:
    $ref: ./services/project.yaml
`), root)
		require.NoError(t, err)
		require.True(t, info.hasServices)
		require.False(t, info.hasAgentService)
	})

	t.Run("inline host overrides referenced host", func(t *testing.T) {
		info, err := inspectAzureYaml([]byte(`services:
  project:
    $ref: ./services/agent.yaml
    host: azure.ai.project
`), root)
		require.NoError(t, err)
		require.True(t, info.hasServices)
		require.False(t, info.hasAgentService)
	})

	t.Run("missing ref is returned", func(t *testing.T) {
		_, err := inspectAzureYaml([]byte(`services:
  agent:
    $ref: ./services/missing.yaml
`), root)
		require.ErrorContains(t, err, "cannot read")
	})

	t.Run("remote ref is returned", func(t *testing.T) {
		_, err := inspectAzureYaml([]byte(`services:
  agent:
    $ref: https://example.com/agent.yaml
`), root)
		require.ErrorContains(t, err, "remote includes are not supported")
	})
}

func TestInspectAzureYaml_RemoteServiceRefIsDeferred(t *testing.T) {
	info, err := inspectAzureYaml([]byte(`services:
  agent:
    $ref: ./services/agent.yaml
`), "")
	require.NoError(t, err)
	require.True(t, info.hasServices)
	require.False(t, info.hasAgentService)
	require.True(t, info.hasUnresolvedRefs)
}

func TestValidateStagedAzureYamlRequiresAgentService(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "azure.yaml"),
		[]byte("services:\n  project:\n    host: azure.ai.project\n"),
		0600,
	))

	err := validateStagedAzureYaml(root, filepath.Join(root, "azure.yaml"))
	require.Error(t, err)
	var localErr *azdext.LocalError
	require.ErrorAs(t, err, &localErr)
	require.Equal(t, exterrors.CodeInvalidManifestPointer, localErr.Code)
	require.Contains(t, localErr.Message, "does not declare an agent service")
}

func TestValidateStagedAzureYamlRequiresResolvedAgentService(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name      string
		azureYaml string
		files     map[string]string
		wantErr   bool
	}{
		{
			name: "all refs resolve to generic services",
			azureYaml: `services:
  web:
    $ref: ./web.yaml
`,
			files:   map[string]string{"web.yaml": "host: containerapp\n"},
			wantErr: true,
		},
		{
			name: "mixed generic and agent refs",
			azureYaml: `services:
  web:
    $ref: ./web.yaml
  agent:
    host: azure.ai.agent
    $ref: ./agent.yaml
`,
			files: map[string]string{
				"web.yaml":   "host: containerapp\n",
				"agent.yaml": "kind: prompt\nname: agent\n",
			},
		},
		{
			name: "nested ref resolves agent",
			azureYaml: `services:
  agent:
    host: azure.ai.agent
    $ref: ./service.yaml
`,
			files: map[string]string{
				"service.yaml":    "$ref: ./definition.yaml\n",
				"definition.yaml": "kind: hosted\nname: agent\n",
			},
		},
		{
			name: "ref supplied host does not qualify",
			azureYaml: `services:
  agent:
    $ref: ./agent.yaml
`,
			files: map[string]string{
				"agent.yaml": "host: azure.ai.agent\nkind: prompt\nname: agent\n",
			},
			wantErr: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			require.NoError(t, os.WriteFile(
				filepath.Join(root, "azure.yaml"), []byte(tt.azureYaml), 0o600,
			))
			for name, body := range tt.files {
				require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(body), 0o600))
			}

			err := validateStagedAzureYaml(root, filepath.Join(root, "azure.yaml"))
			if tt.wantErr {
				require.ErrorContains(t, err, "does not declare an agent service")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestValidateStagedAzureYamlReturnsRefErrors(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "azure.yaml"),
		[]byte(`services:
  agent:
    $ref: ./services/missing.yaml
`),
		0600,
	))

	err := validateStagedAzureYaml(root, filepath.Join(root, "azure.yaml"))
	require.ErrorContains(t, err, "cannot read")
	require.ErrorContains(t, err, "missing.yaml")
}

func TestValidateStagedAzureYamlAllowsConfigOnNonAgentServices(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		azureYaml string
		fileName  string
		fileBody  string
	}{
		{
			name: "direct non-agent service",
			azureYaml: `services:
  agent:
    host: azure.ai.agent
    kind: prompt
    name: prompt-agent
  web:
    host: containerapp
    config:
      exposed: true
`,
		},
		{
			name: "root-ref non-agent service",
			azureYaml: `services:
  agent:
    host: azure.ai.agent
    kind: prompt
    name: prompt-agent
  web:
    $ref: ./web.yaml
`,
			fileName: "web.yaml",
			fileBody: `host: containerapp
config:
  exposed: true
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			manifestPath := filepath.Join(root, "azure.yaml")
			require.NoError(t, os.WriteFile(manifestPath, []byte(tt.azureYaml), 0o600))
			if tt.fileName != "" {
				require.NoError(t, os.WriteFile(
					filepath.Join(root, tt.fileName), []byte(tt.fileBody), 0o600,
				))
			}

			require.NoError(t, validateStagedAzureYaml(root, manifestPath))
			manifestAfter, err := os.ReadFile(manifestPath)
			require.NoError(t, err)
			require.Equal(t, tt.azureYaml, string(manifestAfter))
		})
	}
}

func TestValidateStagedAzureYamlRejectsLegacyDefinitionShapes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		azureYaml string
		fileName  string
		fileBody  string
		want      string
	}{
		{
			name: "nested config",
			azureYaml: `services:
  agent:
    host: azure.ai.agent
    config:
      kind: hosted
      name: legacy-agent
`,
			want: "unsupported nested config block",
		},
		{
			name: "root-ref nested config",
			azureYaml: `services:
  agent:
    host: azure.ai.agent
    $ref: ./agent.yaml
`,
			fileName: "agent.yaml",
			fileBody: `config:
  kind: prompt
  name: legacy-agent
`,
			want: "unsupported nested config block",
		},
		{
			name: "scalar nested config",
			azureYaml: `services:
  agent:
    host: azure.ai.agent
    kind: hosted
    name: agent
    config: invalid
`,
			want: "malformed nested config value",
		},
		{
			name: "list nested config",
			azureYaml: `services:
  agent:
    host: azure.ai.agent
    kind: hosted
    name: agent
    config: []
`,
			want: "malformed nested config value",
		},
		{
			name: "implicit disk definition",
			azureYaml: `services:
  agent:
    host: azure.ai.agent
    project: .
`,
			fileName: "agent.yaml",
			fileBody: "kind: hosted\nname: legacy-agent\n",
			want:     "does not contain a direct or root-$ref definition",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			require.NoError(t, os.WriteFile(
				filepath.Join(root, "azure.yaml"), []byte(tt.azureYaml), 0o600,
			))
			if tt.fileName != "" {
				require.NoError(t, os.WriteFile(
					filepath.Join(root, tt.fileName), []byte(tt.fileBody), 0o600,
				))
			}

			err := validateStagedAzureYaml(root, filepath.Join(root, "azure.yaml"))
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestValidateStagedAzureYamlAllowsEmptyAgentConfig(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name      string
		azureYaml string
		refBody   string
	}{
		{
			name: "direct",
			azureYaml: `services:
  agent:
    host: azure.ai.agent
    kind: hosted
    name: agent
    config: {}
`,
		},
		{
			name: "root ref",
			azureYaml: `services:
  agent:
    host: azure.ai.agent
    $ref: ./agent.yaml
`,
			refBody: `kind: hosted
name: agent
config: {}
`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			require.NoError(t, os.WriteFile(
				filepath.Join(root, "azure.yaml"), []byte(tt.azureYaml), 0o600,
			))
			if tt.refBody != "" {
				require.NoError(t, os.WriteFile(
					filepath.Join(root, "agent.yaml"), []byte(tt.refBody), 0o600,
				))
			}
			require.NoError(t, validateStagedAzureYaml(root, filepath.Join(root, "azure.yaml")))
		})
	}
}

func TestPreflightAzdTemplateIsReadOnly(t *testing.T) {
	for _, tt := range []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name: "valid",
			content: `services:
  agent:
    host: azure.ai.agent
    kind: hosted
    name: agent
`,
		},
		{
			name:    "missing agent",
			content: "services:\n  web:\n    host: containerapp\n",
			wantErr: "does not declare an agent service",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			callerDir := t.TempDir()
			t.Chdir(callerDir)
			sentinel := filepath.Join(callerDir, "sentinel.txt")
			require.NoError(t, os.WriteFile(sentinel, []byte("unchanged"), 0o600))

			templateDir := t.TempDir()
			require.NoError(t, os.WriteFile(
				filepath.Join(templateDir, "azure.yaml"), []byte(tt.content), 0o600,
			))
			workflow := &testWorkflowServiceServer{}
			client := newTestAzdClient(t, &testEnvironmentServiceServer{}, workflow)
			before, cwdErr := os.Getwd()
			require.NoError(t, cwdErr)
			replaced, err := preflightAzdTemplate(
				t.Context(), client, http.DefaultClient, templateDir, &initFlags{}, ".", io.Discard,
			)
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
			require.Empty(t, replaced)
			require.Zero(t, workflow.runCalls)
			after, cwdErr := os.Getwd()
			require.NoError(t, cwdErr)
			require.Equal(t, before, after)
			content, readErr := os.ReadFile(sentinel)
			require.NoError(t, readErr)
			require.Equal(t, "unchanged", string(content))
			entries, readErr := os.ReadDir(callerDir)
			require.NoError(t, readErr)
			require.Len(t, entries, 1)
		})
	}
}

func TestScaffoldAzdTemplateProjectRunsCoreInitOnce(t *testing.T) {
	for _, tt := range []struct {
		name     string
		content  string
		wantErr  string
		wantRuns int
		runErr   error
	}{
		{
			name: "valid repository",
			content: `services:
  agent:
    host: azure.ai.agent
    kind: hosted
    name: agent
`,
			wantRuns: 1,
		},
		{
			name:    "invalid repository",
			content: "services:\n  web:\n    host: containerapp\n",
			wantErr: "does not declare an agent service",
		},
		{
			name:     "workflow failure",
			content:  "services:\n  agent:\n    host: azure.ai.agent\n    kind: hosted\n    name: agent\n",
			runErr:   errors.New("core init failed"),
			wantErr:  "core init failed",
			wantRuns: 1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			templateDir := t.TempDir()
			require.NoError(t, os.WriteFile(
				filepath.Join(templateDir, "azure.yaml"), []byte(tt.content), 0o600,
			))
			workflow := &testWorkflowServiceServer{
				runErr: tt.runErr,
				runHook: func() {
					if tt.runErr != nil {
						return
					}
					require.NoError(t, os.Mkdir("project", 0o700))
					require.NoError(t, os.WriteFile(
						filepath.Join("project", "azure.yaml"), []byte(tt.content), 0o600,
					))
				},
			}
			client := newTestAzdClient(t, &testEnvironmentServiceServer{}, workflow)
			ctx, timing := inittelemetry.NewContext(t.Context())

			replaced, err := scaffoldAzdTemplateProject(
				ctx, client, http.DefaultClient,
				"project", templateDir, "dev", &initFlags{}, io.Discard,
			)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.NoDirExists(t, filepath.Join(root, "project"))
			} else {
				require.NoError(t, err)
				require.DirExists(t, filepath.Join(root, "project"))
			}
			require.Empty(t, replaced)
			require.Equal(t, tt.wantRuns, workflow.runCalls)
			recorder := &initTimingRecorder{}
			timing.Flush(ctx, recorder)
			require.Len(t, recordedStepDurations(t, recorder, inittelemetry.ProjectScaffolding), tt.wantRuns)
		})
	}
}

func TestStageAzdTemplateRepositorySupportsAuthenticatedSources(t *testing.T) {
	t.Parallel()

	for _, source := range []string{
		"Azure-Samples/private-agent-template",
		"https://github.contoso.com/agents/private-template/tree/main/sample",
	} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			var parsedSource string
			var downloaded *GitHubUrlInfo
			staging, cleanup, err := stageAzdTemplateRepository(
				t.Context(),
				source,
				func(_ context.Context, input string) (*GitHubUrlInfo, error) {
					parsedSource = input
					return &GitHubUrlInfo{
						RepoSlug: "agents/private-template",
						Branch:   "main",
						FilePath: "sample",
						Hostname: "github.contoso.com",
					}, nil
				},
				func(_ context.Context, input *GitHubUrlInfo, dir string) error {
					downloaded = input
					return os.WriteFile(
						filepath.Join(dir, "azure.yaml"),
						[]byte("services:\n  agent:\n    host: azure.ai.agent\n    kind: prompt\n"),
						0o600,
					)
				},
			)
			require.NoError(t, err)
			require.Equal(t, source, parsedSource)
			require.Equal(t, "github.contoso.com", downloaded.Hostname)
			require.FileExists(t, filepath.Join(staging, "azure.yaml"))
			cleanup()
			require.NoDirExists(t, staging)
		})
	}
}

func TestDownloadAzdTemplateRepositoryPublicGitHub(t *testing.T) {
	t.Parallel()

	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `[{"name":"azure.yaml","type":"file"}]`
		if req.Header.Get("Accept") == "application/vnd.github.v3.raw" {
			body = "services:\n  agent:\n    host: azure.ai.agent\n    kind: prompt\n"
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewBufferString(body)),
			Header:     make(http.Header),
		}, nil
	})}
	staging := t.TempDir()
	require.NoError(t, downloadAzdTemplateRepository(
		t.Context(),
		client,
		&GitHubUrlInfo{RepoSlug: "example/template", Hostname: "github.com"},
		staging,
	))
	require.NoError(t, validateStagedAzureYaml(staging, "example/template"))
}

func TestFullRepositoryPreservesInfrastructureProvider(t *testing.T) {
	t.Parallel()

	for _, provider := range []string{"bicep", "terraform", "microsoft.foundry", ""} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			require.False(t, shouldEnsureFoundryProvider(TemplateTypeAzd),
				"full repository provider %q must remain owned by the template", provider)
		})
	}
	require.True(t, shouldEnsureFoundryProvider(TemplateTypeAzureYaml),
		"file-level unified adoption may stamp microsoft.foundry")
}

func TestFoundryProjectName(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{name: "name present", content: "name: foundry-simple\nservices: {}\n", want: "foundry-simple"},
		{name: "name with surrounding spaces", content: "name: \"  spaced  \"\n", want: "spaced"},
		{name: "no name", content: "services: {}\n", want: ""},
		{name: "malformed yaml", content: "name: [oops", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, foundryProjectName([]byte(tt.content)))
		})
	}
}

func TestParentDirOf(t *testing.T) {
	tests := []struct {
		filePath string
		want     string
	}{
		{filePath: "azure.yaml", want: ""},
		{filePath: "samples/simple/azure.yaml", want: "samples/simple"},
		{filePath: "a/b/c/azure.yaml", want: "a/b/c"},
	}
	for _, tt := range tests {
		t.Run(tt.filePath, func(t *testing.T) {
			require.Equal(t, tt.want, parentDirOf(tt.filePath))
		})
	}
}

func TestAdoptTargetDir(t *testing.T) {
	t.Run("explicit src wins", func(t *testing.T) {
		dir, display := adoptTargetDir(&initFlags{src: "my-dir"}, "foundry-simple")
		require.Equal(t, "my-dir", dir)
		require.Equal(t, "my-dir", display)
	})

	t.Run("derives folder from project name", func(t *testing.T) {
		dir, display := adoptTargetDir(&initFlags{}, "Foundry Simple")
		require.Equal(t, "foundry-simple", dir)
		require.Equal(t, "foundry-simple", display)
	})

	t.Run("falls back to current dir when name empty", func(t *testing.T) {
		dir, display := adoptTargetDir(&initFlags{}, "")
		require.Equal(t, ".", dir)
		require.Empty(t, display)
	})

	t.Run("existing target still requires navigation", func(t *testing.T) {
		t.Chdir(t.TempDir())
		require.NoError(t, os.Mkdir("foundry-simple", 0o700))
		for _, flags := range []*initFlags{{}, {src: "foundry-simple"}} {
			dir, display := adoptTargetDir(flags, "Foundry Simple")
			require.Equal(t, "foundry-simple", dir)
			require.Equal(t, "foundry-simple", display)
		}
	})
}

func TestFolderDisplayForSubdir(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("existing-dir", 0o700))
	require.NoError(t, os.Mkdir("my agent", 0o700))
	cwd, err := os.Getwd()
	require.NoError(t, err)
	absoluteSubdir := filepath.Join(cwd, "existing-dir")

	tests := []struct {
		name string
		dir  string
		want string
	}{
		{name: "current dir is not displayed", dir: "."},
		{name: "empty dir is not displayed"},
		{name: "current dir with trailing slash is not displayed", dir: "./"},
		{name: "current dir with native separator is not displayed", dir: "." + string(filepath.Separator)},
		{name: "subdirectory parent is not displayed", dir: "existing-dir/.."},
		{name: "absolute current dir is not displayed", dir: cwd},
		{name: "absolute subdirectory is displayed", dir: absoluteSubdir, want: filepath.ToSlash(absoluteSubdir)},
		{name: "non-existent dir is displayed", dir: "new-dir", want: "new-dir"},
		{name: "existing subdirectory is displayed", dir: "existing-dir", want: "existing-dir"},
		{name: "existing subdirectory with spaces is displayed unquoted", dir: "my agent", want: "my agent"},
		{name: "nested path uses slashes", dir: filepath.Join("parent", "child"), want: "parent/child"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, folderDisplayForSubdir(tt.dir))
		})
	}
}

func TestProjectManifestExists(t *testing.T) {
	t.Run("azure.yaml present", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "azure.yaml"), []byte("name: x\n"), 0600))
		require.True(t, projectManifestExists(dir))
	})

	t.Run("azure.yml present", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "azure.yml"), []byte("name: x\n"), 0600))
		require.True(t, projectManifestExists(dir))
	})

	t.Run("absent", func(t *testing.T) {
		require.False(t, projectManifestExists(t.TempDir()))
	})
}

func TestEnsureStagedAzureYaml_NormalizesAzureYml(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "azure.yml"), []byte("name: foundry-simple\n"), 0600))

	ok, err := ensureStagedAzureYaml(dir)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, fileExists(filepath.Join(dir, "azure.yaml")))
	require.False(t, fileExists(filepath.Join(dir, "azure.yml")))
}

func TestClearStagingDirectory(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "partial.txt"), []byte("partial"), 0600))

	require.NoError(t, clearStagingDirectory(dir))
	require.True(t, fileExists(dir))
	require.False(t, fileExists(filepath.Join(dir, "partial.txt")))
}

// TestStageAzureYamlTemplate_LocalAzureYaml verifies a local pointer named
// azure.yaml uses its parent directory directly as the template (no temp copy).
func TestStageAzureYamlTemplate_LocalAzureYaml(t *testing.T) {
	sampleDir := t.TempDir()
	azureYaml := filepath.Join(sampleDir, "azure.yaml")
	require.NoError(t, os.WriteFile(azureYaml, []byte("name: foundry-simple\nservices: {}\n"), 0600))

	flags := &initFlags{templatePointer: azureYaml}
	staging, cleanup, err := stageAzureYamlTemplate(t.Context(), flags, nil, nil)
	require.NoError(t, err)
	defer cleanup()

	require.Equal(t, sampleDir, staging)
	require.True(t, projectManifestExists(staging))
}

// TestStageAzureYamlTemplate_LocalAzureYmlRenamed verifies azure.yml is staged
// as azure.yaml so azd-core adopts the sample manifest instead of generating a
// default azure.yaml.
func TestStageAzureYamlTemplate_LocalAzureYmlRenamed(t *testing.T) {
	sampleDir := t.TempDir()
	azureYml := filepath.Join(sampleDir, "azure.yml")
	require.NoError(t, os.WriteFile(azureYml, []byte("name: foundry-simple\nservices: {}\n"), 0600))

	flags := &initFlags{templatePointer: azureYml}
	staging, cleanup, err := stageAzureYamlTemplate(t.Context(), flags, nil, nil)
	require.NoError(t, err)
	defer cleanup()

	require.NotEqual(t, sampleDir, staging)
	require.True(t, fileExists(filepath.Join(staging, "azure.yaml")))
	require.False(t, fileExists(filepath.Join(staging, "azure.yml")))
}

// TestStageAzureYamlTemplate_LocalRenamesToAzureYaml verifies a local pointer
// not named azure.yaml is staged into a temp dir with the manifest written as
// azure.yaml, while sibling files are preserved.
func TestStageAzureYamlTemplate_LocalRenamesToAzureYaml(t *testing.T) {
	sampleDir := t.TempDir()
	pointer := filepath.Join(sampleDir, "sample.yaml")
	require.NoError(t, os.WriteFile(pointer, []byte("name: foundry-simple\nservices: {}\n"), 0600))
	require.NoError(t, os.MkdirAll(filepath.Join(sampleDir, "agents"), 0750))
	require.NoError(t, os.WriteFile(filepath.Join(sampleDir, "agents", "main.py"), []byte("print('x')\n"), 0600))

	flags := &initFlags{templatePointer: pointer}
	staging, cleanup, err := stageAzureYamlTemplate(t.Context(), flags, nil, nil)
	require.NoError(t, err)
	defer cleanup()

	require.NotEqual(t, sampleDir, staging)
	require.True(t, projectManifestExists(staging))
	require.False(t, fileExists(filepath.Join(staging, "sample.yaml")))
	// Sibling files are carried into the staging directory.
	require.True(t, fileExists(filepath.Join(staging, "agents", "main.py")))
}

func TestStageAzureYamlTemplate_PreservesSkillService(t *testing.T) {
	sampleDir := t.TempDir()
	pointer := filepath.Join(sampleDir, "sample.yaml")
	content := `name: foundry-simple
services:
  summarize:
    host: azure.ai.skill
    instructions: Summarize the user's input.
  assistant:
    host: azure.ai.agent
    uses:
      - summarize
    kind: hosted
`
	require.NoError(t, os.WriteFile(pointer, []byte(content), 0600))

	flags := &initFlags{templatePointer: pointer}
	staging, cleanup, err := stageAzureYamlTemplate(t.Context(), flags, nil, nil)
	require.NoError(t, err)
	defer cleanup()

	staged, err := os.ReadFile(filepath.Join(staging, "azure.yaml"))
	require.NoError(t, err)
	require.YAMLEq(t, content, string(staged))
}

func TestAdoptedServiceHasCodeConfig(t *testing.T) {
	tests := []struct {
		name string
		svc  *azdext.ServiceConfig
		want bool
	}{
		{
			name: "nil additional properties",
			svc:  &azdext.ServiceConfig{},
			want: false,
		},
		{
			name: "empty additional properties",
			svc: &azdext.ServiceConfig{
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{}},
			},
			want: false,
		},
		{
			name: "codeConfiguration present with struct value",
			svc: &azdext.ServiceConfig{
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{
					"codeConfiguration": structpb.NewStructValue(&structpb.Struct{
						Fields: map[string]*structpb.Value{
							"runtime":    structpb.NewStringValue("python_3_13"),
							"entryPoint": structpb.NewStringValue("app.py"),
						},
					}),
				}},
			},
			want: true,
		},
		{
			name: "codeConfiguration present but null",
			svc: &azdext.ServiceConfig{
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{
					"codeConfiguration": structpb.NewNullValue(),
				}},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, adoptedServiceHasCodeConfig(tt.svc))
		})
	}
}

func TestAdoptedServiceHasDocker(t *testing.T) {
	tests := []struct {
		name string
		svc  *azdext.ServiceConfig
		want bool
	}{
		{
			name: "nil additional properties",
			svc:  &azdext.ServiceConfig{},
			want: false,
		},
		{
			name: "empty additional properties",
			svc: &azdext.ServiceConfig{
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{}},
			},
			want: false,
		},
		{
			name: "docker present with struct value",
			svc: &azdext.ServiceConfig{
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{
					"docker": structpb.NewStructValue(&structpb.Struct{
						Fields: map[string]*structpb.Value{
							"remoteBuild": structpb.NewBoolValue(true),
						},
					}),
				}},
			},
			want: true,
		},
		{
			name: "docker present but null",
			svc: &azdext.ServiceConfig{
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{
					"docker": structpb.NewNullValue(),
				}},
			},
			want: false,
		},
		{
			name: "non-nil GetDocker but no docker in additionalProperties",
			svc: &azdext.ServiceConfig{
				Docker:               &azdext.DockerProjectOptions{},
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{}},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, adoptedServiceHasDocker(tt.svc))
		})
	}
}

func TestValidateImageFlagInAdoptionPath(t *testing.T) {
	t.Run("image with deploy-mode code is rejected", func(t *testing.T) {
		err := validateImageFlag("myacr.azurecr.io/agent:v1", "code")
		require.Error(t, err)
		require.Contains(t, err.Error(), "--image cannot be used with --deploy-mode code")
	})

	t.Run("image with deploy-mode container is allowed", func(t *testing.T) {
		err := validateImageFlag("myacr.azurecr.io/agent:v1", "container")
		require.NoError(t, err)
	})

	t.Run("image with no deploy-mode is allowed", func(t *testing.T) {
		err := validateImageFlag("myacr.azurecr.io/agent:v1", "")
		require.NoError(t, err)
	})

	t.Run("no image is always valid", func(t *testing.T) {
		require.NoError(t, validateImageFlag("", "code"))
		require.NoError(t, validateImageFlag("", "container"))
		require.NoError(t, validateImageFlag("", ""))
	})

	t.Run("invalid image format is rejected", func(t *testing.T) {
		err := validateImageFlag("not-a-valid-image", "")
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid image URL")
	})
}

func TestValidateAdoptedModelDeploymentTarget(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		deployment  string
		projectInfo *FoundryProjectInfo
		wantErr     bool
	}{
		{
			name:       "new project rejects explicit deployment",
			deployment: "existing-deployment",
			wantErr:    true,
		},
		{
			name:        "existing project accepts explicit deployment",
			deployment:  "existing-deployment",
			projectInfo: &FoundryProjectInfo{},
		},
		{
			name: "new project without deployment is accepted",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := validateAdoptedModelDeploymentTarget(
				&initFlags{modelDeployment: tt.deployment},
				tt.projectInfo,
			)
			if !tt.wantErr {
				require.NoError(t, err)
				return
			}

			require.ErrorContains(
				t,
				err,
				"--model-deployment requires an existing Foundry project",
			)
			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok)
			require.Equal(
				t,
				exterrors.CodeConflictingArguments,
				localErr.Code,
			)
		})
	}
}

func TestAdoptedAgentNameConfig(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		svc      *azdext.ServiceConfig
		wantName string
		wantPath string
	}{
		{
			name: "unified inline hosted agent",
			svc: &azdext.ServiceConfig{
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{
					"kind": structpb.NewStringValue("hosted"),
					"name": structpb.NewStringValue("inline-agent"),
				}},
			},
			wantName: "inline-agent",
			wantPath: "name",
		},
		{
			name: "unified inline workflow agent",
			svc: &azdext.ServiceConfig{
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{
					"kind": structpb.NewStringValue("workflow"),
					"name": structpb.NewStringValue("workflow-agent"),
				}},
			},
			wantName: "workflow-agent",
			wantPath: "name",
		},
		{
			name: "inline definition remains authoritative during partial migration",
			svc: &azdext.ServiceConfig{
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{
					"kind": structpb.NewStringValue("hosted"),
				}},
				Config: &structpb.Struct{Fields: map[string]*structpb.Value{
					"kind": structpb.NewStringValue("hosted"),
					"name": structpb.NewStringValue("legacy-agent"),
				}},
			},
			wantPath: "name",
		},
		{
			name: "service properties without agent definition",
			svc: &azdext.ServiceConfig{
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{
					"name": structpb.NewStringValue("not-an-agent-definition"),
				}},
			},
		},
		{name: "nil service"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gotName, gotPath, err := adoptedAgentNameConfig(tt.svc, "")
			require.NoError(t, err)
			require.Equal(t, tt.wantName, gotName)
			require.Equal(t, tt.wantPath, gotPath)
		})
	}
}

func TestAdoptedExternalRegistryConnections_LegacyDefinitions(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, projectRoot string) *azdext.ServiceConfig
	}{
		{
			name: "config nested",
			setup: func(t *testing.T, _ string) *azdext.ServiceConfig {
				t.Helper()
				config, err := structpb.NewStruct(map[string]any{
					"kind":                 "hosted",
					"name":                 "legacy-agent",
					"registryConnectionId": "external-registry",
				})
				require.NoError(t, err)
				return &azdext.ServiceConfig{Name: "agent", Host: AiAgentHost, Config: config}
			},
		},
		{
			name: "implicit disk",
			setup: func(t *testing.T, projectRoot string) *azdext.ServiceConfig {
				t.Helper()
				require.NoError(t, os.WriteFile(
					filepath.Join(projectRoot, "agent.yaml"),
					[]byte("kind: hosted\nname: legacy-agent\n"+
						"registryConnectionId: external-registry\n"),
					0o600,
				))
				return &azdext.ServiceConfig{Name: "agent", Host: AiAgentHost, RelativePath: "."}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			projectRoot := t.TempDir()
			connections, err := adoptedExternalRegistryConnections(
				&azdext.ProjectConfig{
					Path: projectRoot,
					Services: map[string]*azdext.ServiceConfig{
						"agent": tt.setup(t, projectRoot),
					},
				},
				"",
			)
			require.Error(t, err)
			require.Empty(t, connections)
		})
	}
}

func TestAdoptedAgentNameConflictSuggestion(t *testing.T) {
	t.Parallel()

	suggestion := adoptedAgentNameConflictSuggestion()
	require.Contains(t, suggestion, "--agent-name")
	require.Contains(t, suggestion, "adopted azure.yaml")
}

func newAdoptedAgentNameTestClient(
	t *testing.T,
	projectServer azdext.ProjectServiceServer,
	promptServer azdext.PromptServiceServer,
) *azdext.AzdClient {
	t.Helper()

	grpcServer := grpc.NewServer()
	azdext.RegisterProjectServiceServer(grpcServer, projectServer)
	azdext.RegisterPromptServiceServer(grpcServer, promptServer)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	go func() {
		_ = grpcServer.Serve(listener)
	}()
	t.Cleanup(func() {
		grpcServer.Stop()
		_ = listener.Close()
	})

	client, err := azdext.NewAzdClient(azdext.WithAddress(listener.Addr().String()))
	require.NoError(t, err)
	t.Cleanup(func() {
		client.Close()
	})

	return client
}

func TestUpdateAdoptedAgentNames_PersistsReplacement(t *testing.T) {
	t.Parallel()

	server := &recordingProjectServer{
		existing: map[string]*azdext.ServiceConfig{
			"agent-service": {
				Name: "agent-service",
				Host: AiAgentHost,
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{
					"kind": structpb.NewStringValue("hosted"),
					"name": structpb.NewStringValue("existing-agent"),
				}},
			},
			"ai-project": {
				Name: "ai-project",
				Host: AiProjectHost,
			},
		},
	}
	prompts := &testPromptServiceServer{
		confirmResponses: []bool{false},
		promptResponses:  []string{"replacement-agent"},
	}
	client := newAdoptedAgentNameTestClient(t, server, prompts)
	checker := &fakeConflictAgentChecker{
		exists: map[string]bool{"existing-agent": true},
	}

	err := updateAdoptedAgentNames(
		t.Context(),
		client,
		func(ctx context.Context, agentName string) (string, error) {
			return resolveExistingAgentNameConflictWithChecker(
				ctx,
				client,
				checker,
				false,
				agentName,
			)
		},
	)
	require.NoError(t, err)
	require.Equal(t, []string{"existing-agent", "replacement-agent"}, checker.calls)
	require.Len(t, prompts.confirmRequests, 1)
	require.Len(t, prompts.promptRequests, 1)

	server.mu.Lock()
	defer server.mu.Unlock()
	require.Equal(t, "agent-service", server.configValues["name"].serviceName)
	require.Equal(t, "replacement-agent", server.configValues["name"].value)
}

func TestUpdateAdoptedAgentNames_PersistsReplacementForRootRef(t *testing.T) {
	t.Parallel()

	projectRoot := t.TempDir()
	mustWriteFile(
		t,
		filepath.Join(projectRoot, "agent.yaml"),
		"kind: hosted\nname: existing-agent\n",
	)
	server := &recordingProjectServer{
		projectPath: projectRoot,
		existing: map[string]*azdext.ServiceConfig{
			"agent-service": {
				Name: "agent-service",
				Host: AiAgentHost,
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{
					"$ref": structpb.NewStringValue("./agent.yaml"),
				}},
			},
		},
	}
	client := newProjectRecorderClient(t, server)

	var checkedNames []string
	err := updateAdoptedAgentNames(
		t.Context(),
		client,
		func(_ context.Context, agentName string) (string, error) {
			checkedNames = append(checkedNames, agentName)
			return "replacement-agent", nil
		},
	)
	require.NoError(t, err)
	require.Equal(t, []string{"existing-agent"}, checkedNames)

	server.mu.Lock()
	defer server.mu.Unlock()
	require.Equal(t, "agent-service", server.configValues["name"].serviceName)
	require.Equal(t, "replacement-agent", server.configValues["name"].value)
}

func TestUpdateAdoptedAgentNames_PreservesStructuredRefErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		ref   any
		setup func(t *testing.T, projectRoot string)
	}{
		{
			name: "missing ref",
			ref:  "./missing.yaml",
		},
		{
			name: "malformed ref document",
			ref:  "./malformed.yaml",
			setup: func(t *testing.T, projectRoot string) {
				t.Helper()
				mustWriteFile(t, filepath.Join(projectRoot, "malformed.yaml"), "kind: [hosted\n")
			},
		},
		{
			name: "out-of-tree missing ref",
			ref:  "../outside/missing.yaml",
		},
		{
			name: "non-string ref",
			ref:  42,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			projectRoot := filepath.Join(t.TempDir(), "project")
			require.NoError(t, os.MkdirAll(projectRoot, 0o750))
			if tt.setup != nil {
				tt.setup(t, projectRoot)
			}
			properties, err := structpb.NewStruct(map[string]any{"$ref": tt.ref})
			require.NoError(t, err)
			service := &azdext.ServiceConfig{
				Name:                 "agent-service",
				Host:                 AiAgentHost,
				AdditionalProperties: properties,
			}

			_, _, expectedErr := adoptedAgentNameConfig(service, projectRoot)
			expected, ok := errors.AsType[*azdext.LocalError](expectedErr)
			require.True(t, ok)

			server := &recordingProjectServer{
				projectPath: projectRoot,
				existing: map[string]*azdext.ServiceConfig{
					"agent-service": service,
				},
			}
			client := newProjectRecorderClient(t, server)
			actualErr := updateAdoptedAgentNames(
				t.Context(),
				client,
				func(_ context.Context, agentName string) (string, error) {
					t.Fatalf("name resolver must not run for invalid ref %q", agentName)
					return "", nil
				},
			)

			actual, ok := errors.AsType[*azdext.LocalError](actualErr)
			require.True(t, ok)
			require.Same(t, actual, actualErr)
			require.Equal(t, expected.Code, actual.Code)
			require.Equal(t, expected.Category, actual.Category)
			require.Equal(t, expected.Message, actual.Message)
			require.Equal(t, expected.Suggestion, actual.Suggestion)
			require.Equal(t, expected.Links, actual.Links)
			require.NotContains(t, actual.Error(), "resolving adopted agent name")
		})
	}
}

func TestUpdateAdoptedAgentNames_UnchangedNamesAreNotWritten(t *testing.T) {
	t.Parallel()

	server := &recordingProjectServer{
		existing: map[string]*azdext.ServiceConfig{
			"zeta-service": {
				Name: "zeta-service",
				Host: AiAgentHost,
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{
					"kind": structpb.NewStringValue("hosted"),
					"name": structpb.NewStringValue("zeta-agent"),
				}},
			},
			"alpha-service": {
				Name: "alpha-service",
				Host: AiAgentHost,
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{
					"kind": structpb.NewStringValue("hosted"),
					"name": structpb.NewStringValue("alpha-agent"),
				}},
			},
		},
	}
	client := newProjectRecorderClient(t, server)

	var checkedNames []string
	err := updateAdoptedAgentNames(
		t.Context(),
		client,
		func(_ context.Context, agentName string) (string, error) {
			checkedNames = append(checkedNames, agentName)
			return agentName, nil
		},
	)
	require.NoError(t, err)
	require.Equal(t, []string{"alpha-agent", "zeta-agent"}, checkedNames)

	server.mu.Lock()
	defer server.mu.Unlock()
	require.Empty(t, server.configValues)
}

func TestApplyAdoptedAgentNameOverride_PersistsFlagName(t *testing.T) {
	t.Parallel()

	server := &recordingProjectServer{
		existing: map[string]*azdext.ServiceConfig{
			"agent-service": {
				Name: "agent-service",
				Host: AiAgentHost,
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{
					"kind": structpb.NewStringValue("hosted"),
					"name": structpb.NewStringValue("echo-activity"),
				}},
			},
		},
	}
	client := newProjectRecorderClient(t, server)

	err := applyAdoptedAgentNameOverride(t.Context(), client, "test0804")
	require.NoError(t, err)

	server.mu.Lock()
	defer server.mu.Unlock()
	require.Equal(t, "agent-service", server.configValues["name"].serviceName)
	require.Equal(t, "test0804", server.configValues["name"].value)
}

func TestApplyAdoptedAgentNameOverride_PersistsFlagNameForRefService(t *testing.T) {
	t.Parallel()

	server := &recordingProjectServer{
		existing: map[string]*azdext.ServiceConfig{
			"agent-service": {
				Name: "agent-service",
				Host: AiAgentHost,
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{
					"$ref": structpb.NewStringValue("./agent.yaml"),
				}},
			},
		},
	}
	client := newProjectRecorderClient(t, server)

	err := applyAdoptedAgentNameOverride(t.Context(), client, "test0804")
	require.NoError(t, err)

	server.mu.Lock()
	defer server.mu.Unlock()
	require.Equal(t, "agent-service", server.configValues["name"].serviceName)
	require.Equal(t, "test0804", server.configValues["name"].value)
}

func TestApplyAdoptedAgentNameOverride_RejectsMultipleAgents(t *testing.T) {
	t.Parallel()

	server := &recordingProjectServer{
		existing: map[string]*azdext.ServiceConfig{
			"agent-a": {
				Name: "agent-a",
				Host: AiAgentHost,
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{
					"kind": structpb.NewStringValue("hosted"),
					"name": structpb.NewStringValue("agent-a"),
				}},
			},
			"agent-b": {
				Name: "agent-b",
				Host: AiAgentHost,
				AdditionalProperties: &structpb.Struct{Fields: map[string]*structpb.Value{
					"kind": structpb.NewStringValue("hosted"),
					"name": structpb.NewStringValue("agent-b"),
				}},
			},
		},
	}
	client := newProjectRecorderClient(t, server)

	err := applyAdoptedAgentNameOverride(t.Context(), client, "test0804")
	require.Error(t, err)
	require.Contains(t, err.Error(), "multiple agent services")

	server.mu.Lock()
	defer server.mu.Unlock()
	require.Empty(t, server.configValues)
}

func TestApplyAdoptedAgentNameOverride_RejectsNoAgentService(t *testing.T) {
	t.Parallel()

	server := &recordingProjectServer{
		existing: map[string]*azdext.ServiceConfig{
			"ai-project": {
				Name: "ai-project",
				Host: AiProjectHost,
			},
		},
	}
	client := newProjectRecorderClient(t, server)

	err := applyAdoptedAgentNameOverride(t.Context(), client, "test0804")
	require.Error(t, err)
	require.Contains(t, err.Error(), "no agent service")

	server.mu.Lock()
	defer server.mu.Unlock()
	require.Empty(t, server.configValues)
}

func TestAdoptedAgentNameOverride_IgnoresResolvedDefaultWhenFlagNotExplicit(t *testing.T) {
	t.Parallel()

	flags := &initFlags{agentName: "resolved-template-default"}

	got, err := adoptedAgentNameOverride(flags)
	require.NoError(t, err)
	require.Empty(t, got)
	require.Equal(t, "resolved-template-default", flags.agentName)
}

func TestAdoptedAgentNameOverride_UsesExplicitFlag(t *testing.T) {
	t.Parallel()

	flags := &initFlags{agentName: "test0804", agentNameExplicit: true}

	got, err := adoptedAgentNameOverride(flags)
	require.NoError(t, err)
	require.Equal(t, "test0804", got)
	require.Equal(t, "test0804", flags.agentName)
}

func TestValidateAdoptedAgentNameOverride_AllowsSingleNamedAgent(t *testing.T) {
	t.Parallel()

	content := []byte(`name: sample
services:
  agent:
    host: azure.ai.agent
    kind: hosted
    name: echo-activity
`)

	require.NoError(t, validateAdoptedAgentNameOverride(content, ""))
}

func TestValidateAdoptedAgentNameOverride_AllowsSingleRefAgent(t *testing.T) {
	t.Parallel()

	content := []byte(`name: sample
services:
  agent:
    host: azure.ai.agent
    $ref: ./agent.yaml
`)

	require.NoError(t, validateAdoptedAgentNameOverride(content, ""))
}

func TestValidateAdoptedAgentNameOverride_AllowsSingleRefOnlyAgent(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	refPath := filepath.Join(root, "agent.yaml")
	require.NoError(t, os.WriteFile(refPath, []byte("host: azure.ai.agent\nkind: hosted\n"), 0o600))
	content := []byte(`name: sample
services:
  agent:
    $ref: ./agent.yaml
`)

	require.NoError(t, validateAdoptedAgentNameOverride(content, root))
}

func TestValidateAdoptedAgentNameOverride_AllowsSingleLegacyNamedAgent(t *testing.T) {
	t.Parallel()

	content := []byte(`name: sample
services:
  agent:
    host: azure.ai.agent
    config:
      kind: hosted
      name: echo-activity
`)

	require.NoError(t, validateAdoptedAgentNameOverride(content, ""))
}

func TestValidateAdoptedAgentNameOverride_RejectsMultipleAgents(t *testing.T) {
	t.Parallel()

	content := []byte(`name: sample
services:
  agent-a:
    host: azure.ai.agent
    kind: hosted
    name: agent-a
  agent-b:
    host: azure.ai.agent
    kind: hosted
    name: agent-b
`)

	err := validateAdoptedAgentNameOverride(content, "")
	require.Error(t, err)
	require.Contains(t, err.Error(), "multiple agent services")
}

func TestValidateAdoptedAgentNameOverride_RejectsInlineAndRefAgents(t *testing.T) {
	t.Parallel()

	content := []byte(`name: sample
services:
  agent-a:
    host: azure.ai.agent
    kind: hosted
    name: agent-a
  agent-b:
    host: azure.ai.agent
    $ref: ./agent.yaml
`)

	err := validateAdoptedAgentNameOverride(content, "")
	require.Error(t, err)
	require.Contains(t, err.Error(), "multiple agent services")
}

func TestValidateAdoptedAgentNameOverride_RejectsInlineAndRefOnlyAgents(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	refPath := filepath.Join(root, "agent-b.yaml")
	require.NoError(t, os.WriteFile(refPath, []byte("host: azure.ai.agent\nkind: hosted\n"), 0o600))
	content := []byte(`name: sample
services:
  agent-a:
    host: azure.ai.agent
    kind: hosted
    name: agent-a
  agent-b:
    $ref: ./agent-b.yaml
`)

	err := validateAdoptedAgentNameOverride(content, root)
	require.Error(t, err)
	require.Contains(t, err.Error(), "multiple agent services")
}

func TestValidateAdoptedAgentNameOverride_RejectsNoAgentService(t *testing.T) {
	t.Parallel()

	content := []byte(`name: sample
services:
  project:
    host: azure.ai.project
`)

	err := validateAdoptedAgentNameOverride(content, "")
	require.Error(t, err)
	require.Contains(t, err.Error(), "no agent service")
}

func TestResolveProjectServiceKeyPreservesExistingService(t *testing.T) {
	t.Parallel()

	server := &recordingProjectServer{
		existing: map[string]*azdext.ServiceConfig{
			"ai-project": {Name: "ai-project", Host: AiProjectHost},
		},
	}
	client := newProjectRecorderClient(t, server)

	key, err := resolveProjectServiceKey(t.Context(), client)
	require.NoError(t, err)
	require.Equal(t, "ai-project", key)
}

func TestResolveProjectServiceKeyRequiresProjectsAuthoring(t *testing.T) {
	t.Parallel()

	server := &recordingProjectServer{
		existing: map[string]*azdext.ServiceConfig{
			"my-agent": {Name: "my-agent", Host: AiAgentHost},
		},
	}
	client := newProjectRecorderClient(t, server)

	_, err := resolveProjectServiceKey(t.Context(), client)
	require.Error(t, err)
	require.Contains(t, err.Error(), "azure.ai.project")
}

func TestWireAdoptedProjectDependency(t *testing.T) {
	t.Parallel()

	for _, referenced := range []bool{false, true} {
		name := "inline"
		if referenced {
			name = "referenced"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			projectProps, err := structpb.NewStruct(map[string]any{
				"endpoint": "https://example.test",
				"deployments": []any{
					map[string]any{"name": "chat"},
				},
			})
			require.NoError(t, err)
			server := &recordingProjectServer{
				existing: map[string]*azdext.ServiceConfig{
					"custom-project": {
						Host:                 AiProjectHost,
						AdditionalProperties: projectProps,
					},
					"agent": {
						Host: AiAgentHost,
						Uses: []string{"connection", "toolbox", "skill"},
					},
					"legacy-agent": {
						Host:   AiAgentHost,
						Config: &structpb.Struct{},
					},
					"already-wired": {
						Host: AiAgentHost,
						Uses: []string{"skill", "custom-project", "toolbox"},
					},
					"connection": {Host: AiConnectionHost},
					"toolbox":    {Host: AiToolboxHost},
					"skill":      {Host: AiSkillHost},
					"web":        {Host: "containerapp"},
				},
			}
			var projectServer azdext.ProjectServiceServer = server
			if referenced {
				projectServer = &referencedAdoptProjectServer{server}
			}
			client := newProjectRecorderClient(t, projectServer)

			require.NoError(t, wireAdoptedProjectDependency(t.Context(), client))
			require.Equal(t,
				[]string{"connection", "toolbox", "skill", "custom-project"},
				server.uses["agent"],
			)
			require.Equal(t, []string{"custom-project"}, server.uses["legacy-agent"])
			require.NotContains(t, server.uses, "already-wired")
			require.Len(t, server.uses, 2)
			require.Empty(t, server.added)
			require.Empty(t, server.configValues)
			require.Empty(t, server.configSections)
			require.Equal(t, projectProps, server.existing["custom-project"].AdditionalProperties)

			clear(server.uses)
			require.NoError(t, wireAdoptedProjectDependency(t.Context(), client))
			require.Empty(t, server.uses, "repeated wiring must not write again")
		})
	}
}

// Referenced uses are visible in Project.Get, not the raw service.
type referencedAdoptProjectServer struct {
	*recordingProjectServer
}

func (s *referencedAdoptProjectServer) GetServiceConfigValue(
	context.Context,
	*azdext.GetServiceConfigValueRequest,
) (*azdext.GetServiceConfigValueResponse, error) {
	return &azdext.GetServiceConfigValueResponse{}, nil
}

func TestWireAdoptedProjectDependencyPropagatesFailures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		server *recordingProjectServer
		want   string
	}{
		{
			name: "missing project service",
			server: &recordingProjectServer{
				existing: map[string]*azdext.ServiceConfig{
					"agent": {Host: AiAgentHost},
				},
			},
			want: "without an azure.ai.project service",
		},
		{
			name:   "project read failure",
			server: &recordingProjectServer{getProjectErr: errors.New("read failed")},
			want:   "read failed",
		},
		{
			name: "dependency write failure",
			server: &recordingProjectServer{
				existing: map[string]*azdext.ServiceConfig{
					"agent":   {Host: AiAgentHost},
					"project": {Host: AiProjectHost},
				},
				setServiceConfigErr: errors.New("write failed"),
			},
			want: "write failed",
		},
		{
			name: "dependency cycle",
			server: &recordingProjectServer{
				existing: map[string]*azdext.ServiceConfig{
					"agent":   {Host: AiAgentHost},
					"project": {Host: AiProjectHost, Uses: []string{"agent"}},
				},
			},
			want: "dependency cycle",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := newProjectRecorderClient(t, tt.server)
			require.ErrorContains(t, wireAdoptedProjectDependency(t.Context(), client), tt.want)
			require.Empty(t, tt.server.uses)
			require.Empty(t, tt.server.added)
		})
	}
}

type adoptInfraProjectServer struct {
	azdext.UnimplementedProjectServiceServer

	project    *azdext.ProjectConfig
	setConfigs map[string]any
	unsets     []string
}

func (s *adoptInfraProjectServer) Get(
	context.Context, *azdext.EmptyRequest,
) (*azdext.GetProjectResponse, error) {
	return &azdext.GetProjectResponse{Project: s.project}, nil
}

func (s *adoptInfraProjectServer) SetConfigValue(
	_ context.Context, req *azdext.SetProjectConfigValueRequest,
) (*azdext.EmptyResponse, error) {
	if s.setConfigs == nil {
		s.setConfigs = make(map[string]any)
	}
	s.setConfigs[req.GetPath()] = req.GetValue().AsInterface()
	return &azdext.EmptyResponse{}, nil
}

func (s *adoptInfraProjectServer) UnsetConfig(
	_ context.Context, req *azdext.UnsetProjectConfigRequest,
) (*azdext.EmptyResponse, error) {
	s.unsets = append(s.unsets, req.GetPath())
	return &azdext.EmptyResponse{}, nil
}

func TestEnsureFoundryProviderDeclared_PreservesUserInfrastructure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		azureYAML string
		files     map[string]string
		infraOpts *azdext.InfraOptions
		wantStamp bool
	}{
		{
			name: "Scenario 1A: adopted terraform project with infra/main.tf is preserved",
			azureYAML: `name: sample-tf
infra:
  provider: terraform
services:
  agent:
    host: azure.ai.agent
    kind: prompt
`,
			files: map[string]string{
				"infra/main.tf": "output \"FOUNDRY_PROJECT_ENDPOINT\" {\n  value = \"https://example\"\n}\n",
			},
			infraOpts: &azdext.InfraOptions{Provider: "terraform"},
			wantStamp: false,
		},
		{
			name: "custom infra.path with terraform provider is preserved",
			azureYAML: `name: sample-custom-tf
infra:
  provider: terraform
  path: deploy/tf
`,
			files: map[string]string{
				"deploy/tf/main.tf": "terraform {}\n",
			},
			infraOpts: &azdext.InfraOptions{Provider: "terraform", Path: "deploy/tf"},
			wantStamp: false,
		},
		{
			name: "layered terraform infrastructure is preserved",
			azureYAML: `name: sample-layers
infra:
  layers:
    - name: aks
      path: infra/aks
      provider: terraform
`,
			infraOpts: &azdext.InfraOptions{},
			wantStamp: false,
		},
		{
			name:      "sample without infrastructure stamps microsoft.foundry",
			azureYAML: "name: sample-bicepless\n",
			infraOpts: &azdext.InfraOptions{},
			wantStamp: true,
		},
		{
			name: "sample with empty starter infra.path stamps microsoft.foundry and unsets infra.path",
			azureYAML: `name: sample-starter
infra:
  path: ./infra
`,
			infraOpts: &azdext.InfraOptions{Path: "./infra"},
			wantStamp: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			yamlPath := filepath.Join(dir, "azure.yaml")
			require.NoError(t, os.WriteFile(yamlPath, []byte(tt.azureYAML), 0o600))
			for rel, content := range tt.files {
				full := filepath.Join(dir, filepath.FromSlash(rel))
				require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
				require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
			}

			server := &adoptInfraProjectServer{
				project: &azdext.ProjectConfig{
					Name:  "sample",
					Path:  dir,
					Infra: tt.infraOpts,
				},
			}
			client := newProjectRecorderClient(t, server)

			require.NoError(t, ensureFoundryProviderDeclared(t.Context(), client))

			if tt.wantStamp {
				require.Equal(t, map[string]any{"infra.provider": "microsoft.foundry"}, server.setConfigs)
				require.Equal(t, []string{"infra.path"}, server.unsets)
			} else {
				require.Empty(t, server.setConfigs, "must not overwrite infra.provider")
				require.Empty(t, server.unsets, "must not unset infra.path")
			}

			afterYAML, err := os.ReadFile(yamlPath)
			require.NoError(t, err)
			require.Equal(t, tt.azureYAML, string(afterYAML))
			for rel, wantContent := range tt.files {
				gotContent, readErr := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
				require.NoError(t, readErr)
				require.Equal(t, wantContent, string(gotContent))
			}
		})
	}
}
