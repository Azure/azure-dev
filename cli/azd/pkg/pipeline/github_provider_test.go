// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package pipeline

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/azure/azure-dev/cli/azd/internal"
	"github.com/azure/azure-dev/cli/azd/pkg/entraid"
	"github.com/azure/azure-dev/cli/azd/pkg/environment"
	"github.com/azure/azure-dev/cli/azd/pkg/exec"
	"github.com/azure/azure-dev/cli/azd/pkg/infra/provisioning"
	"github.com/azure/azure-dev/cli/azd/pkg/input"
	"github.com/azure/azure-dev/cli/azd/pkg/output"
	"github.com/azure/azure-dev/cli/azd/pkg/tools/git"
	"github.com/azure/azure-dev/cli/azd/pkg/tools/github"
	"github.com/azure/azure-dev/cli/azd/test/mocks"
	"github.com/stretchr/testify/require"
)

func Test_gitHub_provider_getRepoDetails(t *testing.T) {
	t.Run("https", func(t *testing.T) {
		provider := &GitHubScmProvider{}
		ctx := t.Context()
		details, e := provider.gitRepoDetails(ctx, "https://github.com/Azure/azure-dev.git")
		require.NoError(t, e)
		require.Equal(t, "Azure", details.owner)
		require.Equal(t, "azure-dev", details.repoName)
	})
	t.Run("ssh", func(t *testing.T) {
		provider := &GitHubScmProvider{}
		ctx := t.Context()
		details, e := provider.gitRepoDetails(ctx, "git@github.com:Azure/azure-dev.git")
		require.NoError(t, e)
		require.EqualValues(t, "Azure", details.owner)
		require.EqualValues(t, "azure-dev", details.repoName)
	})
	t.Run("error", func(t *testing.T) {
		provider := &GitHubScmProvider{}
		ctx := t.Context()
		details, e := provider.gitRepoDetails(ctx, "gt@other.com:Azure/azure-dev.git")
		require.Error(t, e, ErrRemoteHostIsNotGitHub)
		require.EqualValues(t, (*gitRepositoryDetails)(nil), details)
	})
}

func Test_gitHub_provider_preConfigure_check(t *testing.T) {
	t.Run("success with all default values", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		setupGithubCliMocks(mockContext)

		provider := createGitHubCiProvider(t, mockContext)
		updatedConfig, err := provider.preConfigureCheck(
			*mockContext.Context,
			PipelineManagerArgs{},
			provisioning.Options{},
			"",
		)
		require.NoError(t, err)
		require.False(t, updatedConfig)

		// No warnings on console
		consoleLog := mockContext.Console.Output()
		require.Len(t, consoleLog, 0)
	})

	t.Run("fails with terraform & federated", func(t *testing.T) {
		pipelineManagerArgs := PipelineManagerArgs{
			PipelineAuthTypeName: string(AuthTypeFederated),
		}

		infraOptions := provisioning.Options{
			Provider: provisioning.Terraform,
		}

		mockContext := mocks.NewMockContext(t.Context())
		setupGithubCliMocks(mockContext)

		provider := createGitHubCiProvider(t, mockContext)
		updatedConfig, err := provider.preConfigureCheck(*mockContext.Context, pipelineManagerArgs, infraOptions, "")
		require.NoError(t, err)
		require.False(t, updatedConfig)
	})
}

func createGitHubCiProvider(t *testing.T, mockContext *mocks.MockContext) CiProvider {
	env := environment.New("test")
	ghCli := github.NewGitHubCli(
		mockContext.Console,
		mockContext.CommandRunner,
	)

	return NewGitHubCiProvider(
		env,
		mockContext.SubscriptionCredentialProvider,
		entraid.NewEntraIdService(
			mockContext.SubscriptionCredentialProvider,
			mockContext.ArmClientOptions,
			mockContext.CoreClientOptions,
		),
		ghCli,
		git.NewCli(mockContext.CommandRunner),
		mockContext.Console,
	)
}

func setupGithubCliMocks(mockContext *mocks.MockContext) {
	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return strings.Contains(command, "auth status")
	}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
		return exec.NewRunResult(0, "", ""), nil
	})

	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return strings.Contains(command, "--version")
	}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
		return exec.NewRunResult(0, fmt.Sprintf("gh version %s", github.Version), ""), nil
	})
}

func Test_credentialNameSanitizer(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"simple repo slug", "Azure/azure-dev", "Azure-azure-dev"},
		{"repo with dots", "my-org/my.repo.name", "my-org-my-repo-name"},
		{"repo with multiple special chars", "org/repo@v2.0", "org-repo-v2-0"},
		{"already safe", "my-org-my-repo", "my-org-my-repo"},
		{"underscores preserved", "org/my_repo", "org-my_repo"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := credentialNameSanitizer.ReplaceAllString(tt.input, "-")
			require.Equal(t, tt.expected, result)
		})
	}
}

func Test_gitHubWorkflowAuthReminder_matchesTemplate(t *testing.T) {
	tests := []struct {
		authType     PipelineAuthType
		wantSnips    []string
		wantGuidance string
		wantNot      []string
	}{
		{
			authType: AuthTypeFederated,
			wantSnips: []string{
				"      - name: Log in with Azure (Federated Credentials)\n        run: |",
				`--federated-credential-provider "github"`,
				"permissions:\n  id-token: write\n  contents: read",
			},
			wantGuidance: "or job, if it defines `permissions`",
			wantNot: []string{
				"AZURE_CREDENTIALS",
			},
		},
		{
			authType: AuthTypeClientCredentials,
			wantSnips: []string{
				"      - name: Log in with Azure (Client Credentials)\n        run: |",
				"AZURE_CREDENTIALS: ${{ secrets.AZURE_CREDENTIALS }}",
			},
			wantGuidance: "remove `id-token: write` from `permissions`",
			wantNot: []string{
				"--federated-credential-provider",
				"permissions:",
			},
		},
	}

	for _, tc := range tests {
		t.Run(string(tc.authType), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "azure-dev.yml")
			require.NoError(t, generatePipelineDefinition(path, projectProperties{
				CiProvider: ciProviderGitHubActions,
				BranchName: "main",
				AuthType:   tc.authType,
			}))
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			generated := normalizeEOL(content)

			reminder, err := gitHubWorkflowAuthReminder(tc.authType, false, false)
			require.NoError(t, err)
			require.NotContains(t, reminder, "\r")
			require.NotContains(t, reminder, "\n\n      - name:")
			require.NotContains(t, reminder, "couldn't tell which method it uses")
			require.Contains(t, reminder, tc.wantGuidance)

			for _, snip := range tc.wantSnips {
				require.Contains(t, generated, snip)
				require.Contains(t, reminder, snip)
			}
			for _, unwanted := range tc.wantNot {
				require.NotContains(t, reminder, unwanted)
			}

			unknownReminder, err := gitHubWorkflowAuthReminder(tc.authType, false, true)
			require.NoError(t, err)
			require.Contains(t, unknownReminder, "couldn't tell which method it uses")
			require.Contains(t, unknownReminder, tc.wantGuidance)
			for _, snip := range tc.wantSnips {
				require.Contains(t, unknownReminder, snip)
			}
		})
	}
}

func Test_gitHubWorkflowAuthReminder_matchesTerraformTemplate(t *testing.T) {
	envLines := map[PipelineAuthType]string{ //nolint:gosec // G101: workflow secret reference, not a credential
		AuthTypeFederated:         `ARM_USE_OIDC: "true"`,
		AuthTypeClientCredentials: "ARM_CLIENT_SECRET: ${{ secrets.ARM_CLIENT_SECRET }}",
	}
	for authType, envLine := range envLines {
		t.Run(string(authType), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "azure-dev.yml")
			require.NoError(t, generatePipelineDefinition(path, projectProperties{
				CiProvider:  ciProviderGitHubActions,
				BranchName:  "main",
				AuthType:    authType,
				IsTerraform: true,
			}))
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			wantCount := 1
			if authType == AuthTypeClientCredentials {
				wantCount = 2 // provision and deploy steps
			}
			require.Equal(t, wantCount, strings.Count(normalizeEOL(content), envLine))
			reminder, err := gitHubWorkflowAuthReminder(authType, true, false)
			require.NoError(t, err)
			require.Contains(t, reminder, envLine)
		})
	}
}

func Test_credentialOptions_withOIDCCustomSubject(t *testing.T) {
	repoDetails := &gitRepositoryDetails{
		owner:    "Azure-Samples",
		repoName: "my-repo",
		branch:   "main",
	}
	repoSlug := "Azure-Samples/my-repo"

	// Helper to set up mock context with no-prompt mode
	// (tests run non-interactively so prompts are skipped)
	setupMock := func(t *testing.T) *mocks.MockContext {
		t.Helper()
		mc := mocks.NewMockContext(t.Context())
		setupGithubCliMocks(mc)
		mc.Console.SetNoPromptMode(true)
		return mc
	}

	t.Run("default OIDC subjects when API returns use_default", func(t *testing.T) {
		mockContext := setupMock(t)

		mockContext.CommandRunner.When(func(args exec.RunArgs, cmd string) bool {
			return strings.Contains(cmd, "/repos/"+repoSlug+
				"/actions/oidc/customization/sub")
		}).Respond(exec.NewRunResult(
			0,
			`{"use_default": true, "include_claim_keys": []}`,
			"",
		))

		provider := createGitHubCiProvider(t, mockContext).(*GitHubCiProvider)
		opts, err := provider.credentialOptions(
			t.Context(),
			repoDetails,
			provisioning.Options{},
			AuthTypeFederated,
			nil,
		)
		require.NoError(t, err)
		require.True(t, opts.EnableFederatedCredentials)
		require.Len(t, opts.FederatedCredentialOptions, 2)

		prCred := opts.FederatedCredentialOptions[0]
		require.Equal(t,
			"repo:Azure-Samples/my-repo:pull_request",
			prCred.Subject,
		)

		mainCred := opts.FederatedCredentialOptions[1]
		require.Equal(t,
			"repo:Azure-Samples/my-repo:ref:refs/heads/main",
			mainCred.Subject,
		)
	})

	t.Run("immutable OIDC subjects use API prefix", func(t *testing.T) {
		mockContext := setupMock(t)

		mockContext.CommandRunner.When(func(args exec.RunArgs, cmd string) bool {
			return strings.Contains(cmd, "/repos/"+repoSlug+
				"/actions/oidc/customization/sub")
		}).Respond(exec.NewRunResult(
			0,
			`{"use_default":true,"use_immutable_subject":false,`+
				`"sub_claim_prefix":`+
				`"repo:Azure-Samples@1844662/my-repo@599293758"}`,
			"",
		))

		provider := createGitHubCiProvider(t, mockContext).(*GitHubCiProvider)
		opts, err := provider.credentialOptions(
			t.Context(),
			repoDetails,
			provisioning.Options{},
			AuthTypeFederated,
			nil,
		)
		require.NoError(t, err)
		require.True(t, opts.EnableFederatedCredentials)
		require.Len(t, opts.FederatedCredentialOptions, 2)

		require.Equal(t,
			"repo:Azure-Samples@1844662/my-repo@599293758:pull_request",
			opts.FederatedCredentialOptions[0].Subject,
		)
		require.Equal(t,
			"repo:Azure-Samples@1844662/my-repo@599293758:"+
				"ref:refs/heads/main",
			opts.FederatedCredentialOptions[1].Subject,
		)
	})

	t.Run("custom immutable OIDC subjects use API prefix", func(t *testing.T) {
		mockContext := setupMock(t)

		mockContext.CommandRunner.When(func(args exec.RunArgs, cmd string) bool {
			return strings.Contains(cmd, "/repos/"+repoSlug+
				"/actions/oidc/customization/sub")
		}).Respond(exec.NewRunResult(
			0,
			`{"use_default":false,"use_immutable_subject":true,`+
				`"sub_claim_prefix":`+
				`"repo:Azure-Samples@1844662/my-repo@599293758",`+
				`"include_claim_keys":["repo","context"]}`,
			"",
		))

		provider := createGitHubCiProvider(t, mockContext).(*GitHubCiProvider)
		opts, err := provider.credentialOptions(
			t.Context(),
			repoDetails,
			provisioning.Options{},
			AuthTypeFederated,
			nil,
		)
		require.NoError(t, err)
		require.True(t, opts.EnableFederatedCredentials)
		require.Len(t, opts.FederatedCredentialOptions, 2)

		require.Equal(t,
			"repo:Azure-Samples@1844662/my-repo@599293758:pull_request",
			opts.FederatedCredentialOptions[0].Subject,
		)
		require.Equal(t,
			"repo:Azure-Samples@1844662/my-repo@599293758:"+
				"ref:refs/heads/main",
			opts.FederatedCredentialOptions[1].Subject,
		)
	})

	t.Run("custom OIDC subjects with ID-based claims", func(t *testing.T) {
		mockContext := setupMock(t)

		mockContext.CommandRunner.When(func(args exec.RunArgs, cmd string) bool {
			return strings.Contains(cmd, "/repos/"+repoSlug+
				"/actions/oidc/customization/sub")
		}).Respond(exec.NewRunResult(
			0,
			`{"use_default": false, "include_claim_keys": `+
				`["repository_owner_id", "repository_id"]}`,
			"",
		))

		mockContext.CommandRunner.When(func(args exec.RunArgs, cmd string) bool {
			return strings.Contains(cmd, "/repos/"+repoSlug) &&
				!strings.Contains(cmd, "oidc")
		}).Respond(exec.NewRunResult(
			0,
			`{"id": 599293758, "owner": {"id": 1844662}}`,
			"",
		))

		provider := createGitHubCiProvider(t, mockContext).(*GitHubCiProvider)
		opts, err := provider.credentialOptions(
			t.Context(),
			repoDetails,
			provisioning.Options{},
			AuthTypeFederated,
			nil,
		)
		require.NoError(t, err)
		require.True(t, opts.EnableFederatedCredentials)

		// Without "context" in claim keys, PR and branch subjects
		// collapse to the same value — deduplication yields 1 FIC.
		require.Len(t, opts.FederatedCredentialOptions, 1)

		prCred := opts.FederatedCredentialOptions[0]
		require.Equal(t,
			"repository_owner_id:1844662:"+
				"repository_id:599293758",
			prCred.Subject,
		)
	})

	t.Run("OIDC subject selection", func(t *testing.T) {
		const detected = `{"use_default":true}`
		const unsupported = `{"use_default":false,"include_claim_keys":["repo","repository_visibility","context"]}`
		setup := func(t *testing.T, config string) *mocks.MockContext {
			t.Helper()
			mc := mocks.NewMockContext(t.Context())
			setupGithubCliMocks(mc)
			mc.CommandRunner.When(func(_ exec.RunArgs, cmd string) bool {
				return strings.Contains(cmd, "/actions/oidc/customization/sub")
			}).Respond(exec.NewRunResult(0, config, ""))
			return mc
		}

		for _, tc := range []struct {
			name, config, stdin string
			wantErr             error
		}{
			{"exhausted input with detected subjects", detected, "", io.EOF},
			{"enter accepts detected subjects", detected, "\n", nil},
			{"exhausted input with unsupported template", unsupported, "", io.EOF},
			{"explicit cancel", unsupported, "Cancel setup\r\n", internal.ErrAbortedByUser},
		} {
			t.Run(tc.name, func(t *testing.T) {
				provider := createGitHubCiProvider(t, setup(t, tc.config)).(*GitHubCiProvider)
				var out strings.Builder
				provider.console = input.NewConsole(false, false, input.Writers{Output: &out},
					input.ConsoleHandles{Stdin: strings.NewReader(tc.stdin), Stdout: &out, Stderr: &out},
					&output.NoneFormatter{}, nil)
				opts, err := provider.credentialOptions(
					t.Context(), repoDetails, provisioning.Options{}, AuthTypeFederated, nil)
				if tc.config == unsupported {
					require.Contains(t, out.String(), "repository_visibility")
					require.Contains(t, out.String(), "  Enter custom subjects\n  Cancel setup\n")
				}
				if tc.wantErr != nil {
					require.ErrorIs(t, err, tc.wantErr)
					require.Nil(t, opts)
					return
				}
				require.NoError(t, err)
				require.Len(t, opts.FederatedCredentialOptions, 2)
				require.Equal(t, "repo:"+repoSlug+":ref:refs/heads/main", opts.FederatedCredentialOptions[1].Subject)
			})
		}

		for _, tc := range []struct {
			name, config, defaultChoice string
			branchDefault, prDefault    string
		}{
			{name: "manual entry without defaults", config: unsupported, defaultChoice: oidcOptionCustom},
			{
				name: "override detected subjects", config: detected, defaultChoice: oidcOptionUseDetected,
				branchDefault: "repo:" + repoSlug + ":ref:refs/heads/main",
				prDefault:     "repo:" + repoSlug + ":pull_request",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mc := setup(t, tc.config)
				mc.Console.WhenSelect(func(o input.ConsoleOptions) bool { return true }).RespondFn(
					func(o input.ConsoleOptions) (any, error) {
						require.Equal(t, tc.defaultChoice, o.DefaultValue)
						require.Contains(t, o.Options, oidcOptionCustom)
						return slices.Index(o.Options, oidcOptionCustom), nil
					})
				prefix := "repo:" + repoSlug + ":repository_visibility:private:"
				mc.Console.WhenPrompt(func(o input.ConsoleOptions) bool { return true }).RespondFn(
					func(o input.ConsoleOptions) (any, error) {
						if strings.Contains(o.Message, "'main'") {
							require.Equal(t, tc.branchDefault, o.DefaultValue)
							return prefix + "ref:refs/heads/main", nil
						}
						require.Contains(t, o.Message, "pull request")
						require.Equal(t, tc.prDefault, o.DefaultValue)
						return prefix + "pull_request", nil
					})
				provider := createGitHubCiProvider(t, mc)
				opts, err := provider.credentialOptions(
					t.Context(), repoDetails, provisioning.Options{}, AuthTypeFederated, nil)
				require.NoError(t, err)
				require.Len(t, opts.FederatedCredentialOptions, 2)
				require.Equal(t, prefix+"pull_request", opts.FederatedCredentialOptions[0].Subject)
				require.Equal(t, prefix+"ref:refs/heads/main", opts.FederatedCredentialOptions[1].Subject)
			})
		}
	})

	t.Run("error on OIDC API failure", func(t *testing.T) {
		mockContext := setupMock(t)

		mockContext.CommandRunner.When(func(args exec.RunArgs, cmd string) bool {
			return strings.Contains(cmd, "oidc/customization/sub")
		}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
			return exec.NewRunResult(1, "", "HTTP 403: Forbidden"),
				fmt.Errorf("HTTP 403: Forbidden")
		})

		provider := createGitHubCiProvider(t, mockContext).(*GitHubCiProvider)
		_, err := provider.credentialOptions(
			t.Context(),
			repoDetails,
			provisioning.Options{},
			AuthTypeFederated,
			nil,
		)
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to query")
	})

	t.Run("multiple branches with custom OIDC", func(t *testing.T) {
		mockContext := setupMock(t)

		mockContext.CommandRunner.When(func(args exec.RunArgs, cmd string) bool {
			return strings.Contains(cmd, "/repos/Azure-Samples/my-repo"+
				"/actions/oidc/customization/sub")
		}).Respond(exec.NewRunResult(
			0,
			`{"use_default": false, "include_claim_keys": `+
				`["repository_owner_id", "repository_id"]}`,
			"",
		))

		mockContext.CommandRunner.When(func(args exec.RunArgs, cmd string) bool {
			return strings.Contains(cmd, "/repos/Azure-Samples/my-repo") &&
				!strings.Contains(cmd, "oidc")
		}).Respond(exec.NewRunResult(
			0,
			`{"id": 599293758, "owner": {"id": 1844662}}`,
			"",
		))

		devDetails := &gitRepositoryDetails{
			owner:    "Azure-Samples",
			repoName: "my-repo",
			branch:   "develop",
		}

		provider := createGitHubCiProvider(t, mockContext).(*GitHubCiProvider)
		opts, err := provider.credentialOptions(
			t.Context(),
			devDetails,
			provisioning.Options{},
			AuthTypeFederated,
			nil,
		)
		require.NoError(t, err)
		// Without "context", all subjects collapse to the same value.
		// Deduplication yields only 1 FIC.
		require.Len(t, opts.FederatedCredentialOptions, 1)

		require.Contains(t,
			opts.FederatedCredentialOptions[0].Subject,
			"repository_owner_id:1844662",
		)
	})
}
