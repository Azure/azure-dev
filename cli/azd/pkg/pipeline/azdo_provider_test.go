// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package pipeline

import (
	"errors"
	"strings"
	"testing"

	"github.com/azure/azure-dev/cli/azd/pkg/azdo"
	"github.com/azure/azure-dev/cli/azd/pkg/environment"
	"github.com/azure/azure-dev/cli/azd/pkg/errorhandler"
	"github.com/azure/azure-dev/cli/azd/pkg/exec"
	"github.com/azure/azure-dev/cli/azd/pkg/infra/provisioning"
	"github.com/azure/azure-dev/cli/azd/pkg/input"
	"github.com/azure/azure-dev/cli/azd/test/mocks"
	"github.com/azure/azure-dev/cli/azd/test/mocks/mockenv"
	"github.com/azure/azure-dev/cli/azd/test/mocks/mockexec"
	"github.com/azure/azure-dev/cli/azd/test/mocks/mockinput"
	"github.com/azure/azure-dev/cli/azd/test/ostest"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func Test_azdo_provider_getRepoDetails(t *testing.T) {
	t.Run("error", func(t *testing.T) {
		// arrange
		provider := getAzdoScmProviderTestHarness(mockinput.NewMockConsole())
		testOrgName := provider.env.Dotenv()[azdo.AzDoEnvironmentOrgName]
		testRepoName := provider.env.Dotenv()[azdo.AzDoEnvironmentRepoName]
		ctx := t.Context()

		// act
		details, e := provider.gitRepoDetails(ctx, "https://fake_org@dev.azure.com/fake_org/repo1/_git/repo1")

		// assert
		require.NoError(t, e)
		require.EqualValues(t, testOrgName, details.owner)
		require.EqualValues(t, testRepoName, details.repoName)
		require.EqualValues(t, false, details.pushStatus)
	})

	t.Run("non azure devops https remote", func(t *testing.T) {
		//arrange
		provider := &AzdoScmProvider{
			env: environment.New("test"),
		}
		ctx := t.Context()

		//act
		details, e := provider.gitRepoDetails(ctx, "https://github.com/Azure/azure-dev.git")

		//asserts
		require.Error(t, e, ErrRemoteHostIsNotAzDo)
		require.EqualValues(t, (*gitRepositoryDetails)(nil), details)
	})

	t.Run("non azure devops git remote", func(t *testing.T) {
		//arrange
		provider := &AzdoScmProvider{
			env: environment.New("test"),
		}
		ctx := t.Context()

		//act
		details, e := provider.gitRepoDetails(ctx, "git@github.com:Azure/azure-dev.git")

		//asserts
		require.Error(t, e, ErrRemoteHostIsNotAzDo)
		require.EqualValues(t, (*gitRepositoryDetails)(nil), details)
	})

	t.Run("self-hosted Azure DevOps Server remote - user rejects", func(t *testing.T) {
		//arrange
		testConsole := mockinput.NewMockConsole()
		testConsole.WhenConfirm(func(options input.ConsoleOptions) bool {
			return strings.Contains(options.Message, "does not appear to be a standard Azure DevOps host")
		}).Respond(false)

		provider := &AzdoScmProvider{
			env:     environment.New("test"),
			console: testConsole,
		}
		ctx := t.Context()

		//act
		details, e := provider.gitRepoDetails(ctx, "https://devops.example.com/Collection/Project/_git/Repo")

		//asserts
		require.Error(t, e)
		require.Contains(t, e.Error(), "not confirmed as Azure DevOps")
		require.Nil(t, details)
	})
}

func Test_azdo_scm_provider_preConfigureCheck(t *testing.T) {
	t.Run("accepts a PAT via system environment variables", func(t *testing.T) {
		// arrange
		testPat := "12345"
		envManager := &mockenv.MockEnvManager{}
		provider := getEmptyAzdoScmProviderTestHarness(envManager, mockinput.NewMockConsole())
		t.Setenv(azdo.AzDoEnvironmentOrgName, "testOrg")
		t.Setenv(azdo.AzDoPatName, testPat)
		ctx := t.Context()

		// act
		updatedConfig, e := provider.preConfigureCheck(ctx, PipelineManagerArgs{}, provisioning.Options{}, "")

		// assert
		require.NoError(t, e)
		require.False(t, updatedConfig)
	})

	t.Run("returns an error if no pat is provided", func(t *testing.T) {
		// arrange
		ostest.Unsetenv(t, azdo.AzDoPatName)
		ostest.Setenv(t, azdo.AzDoEnvironmentOrgName, "testOrg")
		testConsole := mockinput.NewMockConsole()
		testPat := "testPAT12345"
		testConsole.WhenPrompt(func(options input.ConsoleOptions) bool {
			return options.Message == "Personal Access Token (PAT):"
		}).Respond(testPat)
		ctx := t.Context()
		envManager := &mockenv.MockEnvManager{}
		provider := getEmptyAzdoScmProviderTestHarness(envManager, testConsole)

		// act
		updatedConfig, e := provider.preConfigureCheck(ctx, PipelineManagerArgs{}, provisioning.Options{}, "")

		// assert
		require.Nil(t, e)
		// PAT is not persisted to .env
		require.EqualValues(t, "", provider.env.Dotenv()[azdo.AzDoPatName])
		require.True(t, updatedConfig)
	})
}

func Test_azdo_ci_provider_preConfigureCheck(t *testing.T) {
	t.Run("success with default options", func(t *testing.T) {
		ctx := t.Context()

		testConsole := mockinput.NewMockConsole()
		testPat := "testPAT12345"
		testConsole.WhenPrompt(func(options input.ConsoleOptions) bool {
			return options.Message == "Personal Access Token (PAT):"
		}).Respond(testPat)
		provider := getAzdoCiProviderTestHarness(testConsole)
		pipelineManagerArgs := PipelineManagerArgs{
			PipelineAuthTypeName: "",
		}

		updatedConfig, err := provider.preConfigureCheck(ctx, pipelineManagerArgs, provisioning.Options{}, "")
		require.NoError(t, err)
		require.True(t, updatedConfig)
	})

	t.Run("succeeds if auth type is set to federated (default for azdo)", func(t *testing.T) {
		ctx := t.Context()

		testConsole := mockinput.NewMockConsole()
		testPat := "testPAT12345"
		testConsole.WhenPrompt(func(options input.ConsoleOptions) bool {
			return options.Message == "Personal Access Token (PAT):"
		}).Respond(testPat)
		pipelineManagerArgs := PipelineManagerArgs{
			PipelineAuthTypeName: string(AuthTypeFederated),
		}
		provider := getAzdoCiProviderTestHarness(testConsole)

		// Azure DevOps supports federated (OIDC) credentials and uses them by default,
		// so an explicit federated auth type must not be rejected.
		_, err := provider.preConfigureCheck(ctx, pipelineManagerArgs, provisioning.Options{}, "")
		require.NoError(t, err)
		require.NotErrorIs(t, err, ErrAuthNotSupported)
	})
}

func Test_saveEnvironmentConfig(t *testing.T) {
	mockContext := mocks.NewMockContext(t.Context())
	env := environment.New("test")

	t.Run("saves to environment file", func(t *testing.T) {
		// arrange
		key := "test"
		value := "12345"
		envManager := &mockenv.MockEnvManager{}
		envManager.On("Save", mock.Anything, env).Return(nil)

		provider := getEmptyAzdoScmProviderTestHarness(envManager, mockinput.NewMockConsole())
		provider.env = env
		// act
		e := provider.saveEnvironmentConfig(*mockContext.Context, key, value)
		// assert
		readValue := env.Dotenv()[key]
		require.EqualValues(t, readValue, value)
		require.NoError(t, e)

		envManager.AssertCalled(t, "Save", mock.Anything, env)
	})

}

func Test_azdo_provider_GitPush(t *testing.T) {
	t.Run("rejected push stops before queuing", func(t *testing.T) {
		t.Setenv(azdo.AzDoPatName, "test-pat")
		console := mockinput.NewMockConsole()
		runner := mockexec.NewMockCommandRunner()
		runner.When(func(args exec.RunArgs, command string) bool {
			return args.Cmd == "git" && strings.Contains(command, "get-url --push")
		}).Respond(exec.RunResult{Stdout: "https://test-pat@dev.azure.com/fake_org/proj/_git/repo\n"})
		runner.When(func(args exec.RunArgs, command string) bool {
			return args.Cmd == "git" && strings.Contains(command, "push") && !strings.Contains(command, "get-url")
		}).SetError(errors.New("exit code: 1"))
		provider := getAzdoScmProviderTestHarness(console)
		provider.commandRunner = runner
		gitRepo := &gitRepositoryDetails{
			gitProjectPath: t.TempDir(),
			details:        &AzdoRepositoryDetails{orgName: "fake_org"},
			remote:         "https://fake_org@dev.azure.com/fake_org/proj/_git/repo",
		}

		// repoDetails is not set: a push error must return before the policy and queue calls that use it
		err := provider.GitPush(t.Context(), gitRepo, "origin", "main")

		require.Error(t, err)
		_, noRetry := errors.AsType[*noRetryError](err)
		require.True(t, noRetry, "a rejected push with the PAT in the URL cannot be fixed by pushing again")
		suggestion, ok := errors.AsType[*errorhandler.ErrorWithSuggestion](err)
		require.True(t, ok)
		require.Contains(t, suggestion.Message, "push to Azure DevOps failed")
		require.Contains(t, suggestion.Err.Error(), "git push origin main")
		require.Contains(t, suggestion.Suggestion, "pull request")
		require.NotContains(t, suggestion.Message, "only on your machine")
	})
}

func Test_azdo_provider_GitPush_keepsRetryWithoutPatInUrl(t *testing.T) {
	for _, remote := range []string{
		"https://dev.azure.com/fake_org/proj/_git/repo",
		"https://fake_org.visualstudio.com/proj/_git/repo",
	} {
		t.Run(remote, func(t *testing.T) {
			t.Setenv(azdo.AzDoPatName, "test-pat")
			runner := mockexec.NewMockCommandRunner()
			runner.When(func(args exec.RunArgs, command string) bool {
				return args.Cmd == "git" && strings.Contains(command, "push")
			}).SetError(errors.New("exit code: 1"))
			provider := getAzdoScmProviderTestHarness(mockinput.NewMockConsole())
			provider.commandRunner = runner
			gitRepo := &gitRepositoryDetails{
				gitProjectPath: t.TempDir(),
				details:        &AzdoRepositoryDetails{orgName: "fake_org"},
				remote:         remote,
			}

			err := provider.GitPush(t.Context(), gitRepo, "origin", "main")

			require.Error(t, err)
			_, noRetry := errors.AsType[*noRetryError](err)
			require.False(t, noRetry, "git may have used a cached credential that a retry can refresh")
			suggestion, ok := errors.AsType[*errorhandler.ErrorWithSuggestion](err)
			require.True(t, ok)
			require.Contains(t, suggestion.Message, "push to Azure DevOps failed")
		})
	}
}

func Test_azdo_provider_GitPush_usesEffectivePushUrl(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pushUrl string
		noRetry bool
	}{
		{"push URL without the PAT keeps the retry", "https://dev.azure.com/fake_org/proj/_git/repo", false},
		{"push URL with the PAT stops the retry", "https://test-pat@dev.azure.com/fake_org/proj/_git/repo", true},
		{"alias rewritten only to the org URL keeps retry", "https://fake_org@dev.azure.com/fake_org/proj/_git/repo", false},
		{"mixed effective URLs keep retry", "https://test-pat@dev.azure.com/repo\nhttps://dev.azure.com/other", false},
		{"empty resolution keeps retry", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(azdo.AzDoPatName, "test-pat")
			runner := mockexec.NewMockCommandRunner()
			runner.When(func(args exec.RunArgs, command string) bool {
				return args.Cmd == "git" && strings.Contains(command, "get-url --push")
			}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
				require.NotNil(t, args.DebugLogging)
				require.False(t, *args.DebugLogging)
				require.Contains(t, args.SensitiveData, "test-pat")
				require.Contains(t, args.Args,
					"url.https://test-pat@dev.azure.com/.insteadOf=https://fake_org@dev.azure.com/")
				require.Contains(t, args.Args, "--all")
				return exec.RunResult{Stdout: tc.pushUrl + "\n"}, nil
			})
			runner.When(func(args exec.RunArgs, command string) bool {
				return args.Cmd == "git" && strings.Contains(command, "push") && !strings.Contains(command, "get-url")
			}).SetError(errors.New("exit code: 1"))
			provider := getAzdoScmProviderTestHarness(mockinput.NewMockConsole())
			provider.commandRunner = runner
			// The fetch URL carries the org prefix in both cases; only the push URL differs.
			gitRepo := &gitRepositoryDetails{
				gitProjectPath: t.TempDir(),
				details:        &AzdoRepositoryDetails{orgName: "fake_org"},
				remote:         "https://fake_org@dev.azure.com/fake_org/proj/_git/repo",
			}

			err := provider.GitPush(t.Context(), gitRepo, "origin", "main")

			require.Error(t, err)
			_, noRetry := errors.AsType[*noRetryError](err)
			require.Equal(t, tc.noRetry, noRetry)
		})
	}
}

func Test_afterPushError(t *testing.T) {
	cause := errors.New("401 unauthorized")

	err := afterPushError("create the build validation policy", cause)

	_, afterPush := errors.AsType[*noRetryError](err)
	require.True(t, afterPush, "a failure after the push must not be retried")
	suggestion, ok := errors.AsType[*errorhandler.ErrorWithSuggestion](err)
	require.True(t, ok)
	require.Contains(t, suggestion.Message, "The changes were pushed")
	require.Contains(t, suggestion.Message, "create the build validation policy")
	require.Contains(t, suggestion.Message, "401 unauthorized")
	require.Contains(t, suggestion.Suggestion, "check the existing runs")
	require.ErrorIs(t, err, cause)
}

func getEmptyAzdoScmProviderTestHarness(envManager environment.Manager, console input.Console) *AzdoScmProvider {
	return &AzdoScmProvider{
		envManager: envManager,
		env:        environment.New("test"),
		console:    console,
	}
}

func getAzdoScmProviderTestHarness(console input.Console) *AzdoScmProvider {
	return &AzdoScmProvider{
		env: environment.NewWithValues(
			"test-env",
			map[string]string{
				azdo.AzDoEnvironmentOrgName:       "fake_org",
				azdo.AzDoEnvironmentProjectName:   "project1",
				azdo.AzDoEnvironmentProjectIdName: "12345",
				azdo.AzDoEnvironmentRepoName:      "repo1",
				azdo.AzDoEnvironmentRepoIdName:    "9876",
				azdo.AzDoEnvironmentRepoWebUrl:    "https://repo",
			},
		),
		console: console,
	}
}

func getAzdoCiProviderTestHarness(console input.Console) *AzdoCiProvider {
	return &AzdoCiProvider{
		Env: environment.NewWithValues(
			"test-env",
			map[string]string{
				azdo.AzDoEnvironmentOrgName:       "fake_org",
				azdo.AzDoEnvironmentProjectName:   "project1",
				azdo.AzDoEnvironmentProjectIdName: "12345",
				azdo.AzDoEnvironmentRepoName:      "repo1",
				azdo.AzDoEnvironmentRepoIdName:    "9876",
				azdo.AzDoEnvironmentRepoWebUrl:    "https://repo",
			},
		),
		console: console,
	}
}

func Test_parseAzDoRemote(t *testing.T) {

	// the url can be in the form of:
	//   - https://dev.azure.com/[org|user]/[project]/_git/[repo]
	t.Run("valid HTTPS remote", func(t *testing.T) {
		remoteUrl := "https://dev.azure.com/org/project/_git/repo"
		expected := &azdoRemote{
			Project:           "project",
			RepositoryName:    "repo",
			IsNonStandardHost: false,
		}

		result, err := parseAzDoRemote(remoteUrl)

		require.NoError(t, err)
		require.Equal(t, expected, result)
	})

	// the url can be in the form of:
	//   - https://[user]@dev.azure.com/[org|user]/[project]/_git/[repo]
	t.Run("valid user HTTPS remote", func(t *testing.T) {
		remoteUrl := "https://user@visualstudio.com/org/project/_git/repo"
		expected := &azdoRemote{
			Project:           "project",
			RepositoryName:    "repo",
			IsNonStandardHost: false,
		}

		result, err := parseAzDoRemote(remoteUrl)

		require.NoError(t, err)
		require.Equal(t, expected, result)
	})

	// the url can be in the form of:
	//   - https://[org].visualstudio.com/[project]/_git/[repo]
	t.Run("valid legacy HTTPS remote", func(t *testing.T) {
		remoteUrl := "https://visualstudio.com/org/project/_git/repo"
		expected := &azdoRemote{
			Project:           "project",
			RepositoryName:    "repo",
			IsNonStandardHost: false,
		}

		result, err := parseAzDoRemote(remoteUrl)

		require.NoError(t, err)
		require.Equal(t, expected, result)
	})

	t.Run("valid legacy HTTPS remote with org", func(t *testing.T) {
		remoteUrl := "https://org.visualstudio.com/org/project/_git/repo"
		expected := &azdoRemote{
			Project:           "project",
			RepositoryName:    "repo",
			IsNonStandardHost: false,
		}

		result, err := parseAzDoRemote(remoteUrl)

		require.NoError(t, err)
		require.Equal(t, expected, result)
	})

	// the url can be in the form of:
	//   - git@ssh.dev.azure.com:v[1-3]/[user|org]/[project]/[repo]
	//   - git@vs-ssh.visualstudio.com:v[1-3]/[user|org]/[project]/[repo]
	//   - git@ssh.visualstudio.com:v[1-3]/[user|org]/[project]/[repo]
	t.Run("valid SSH remote", func(t *testing.T) {
		remoteUrl := "git@ssh.dev.azure.com:v3/org/project/repo"
		expected := &azdoRemote{
			Project:           "project",
			RepositoryName:    "repo",
			IsNonStandardHost: false,
		}

		result, err := parseAzDoRemote(remoteUrl)

		require.NoError(t, err)
		require.Equal(t, expected, result)
	})

	t.Run("valid legacy SSH remote", func(t *testing.T) {
		remoteUrl := "git@vs-ssh.visualstudio.com:v3/org/project/repo"
		expected := &azdoRemote{
			Project:           "project",
			RepositoryName:    "repo",
			IsNonStandardHost: false,
		}

		result, err := parseAzDoRemote(remoteUrl)

		require.NoError(t, err)
		require.Equal(t, expected, result)
	})

	t.Run("valid legacy SSH remote", func(t *testing.T) {
		remoteUrl := "git@ssh.visualstudio.com:v3/org/project/repo"
		expected := &azdoRemote{
			Project:           "project",
			RepositoryName:    "repo",
			IsNonStandardHost: false,
		}

		result, err := parseAzDoRemote(remoteUrl)

		require.NoError(t, err)
		require.Equal(t, expected, result)
	})

	// Self-hosted Azure DevOps Server
	t.Run("valid self-hosted Azure DevOps Server HTTPS remote", func(t *testing.T) {
		remoteUrl := "https://devops1.mydomain.com/ABC/MyProject/_git/MyProject"
		expected := &azdoRemote{
			Project:           "MyProject",
			RepositoryName:    "MyProject",
			IsNonStandardHost: true,
		}

		result, err := parseAzDoRemote(remoteUrl)

		require.NoError(t, err)
		require.Equal(t, expected, result)
	})

	t.Run("valid self-hosted Azure DevOps Server with collection HTTPS remote", func(t *testing.T) {
		remoteUrl := "https://azuredevops.example.org/DefaultCollection/Project/_git/Repo"
		expected := &azdoRemote{
			Project:           "Project",
			RepositoryName:    "Repo",
			IsNonStandardHost: true,
		}

		result, err := parseAzDoRemote(remoteUrl)

		require.NoError(t, err)
		require.Equal(t, expected, result)
	})

	t.Run("invalid SSH remote from non-standard host", func(t *testing.T) {
		remoteUrl := "git@devops.example.com:v3/org/project/repo"

		result, err := parseAzDoRemote(remoteUrl)

		require.Error(t, err)
		require.ErrorIs(t, err, ErrRemoteHostIsNotAzDo)
		require.Nil(t, result)
	})

	t.Run("invalid remote", func(t *testing.T) {
		remoteUrl := "https://github.com/user/repo"

		result, err := parseAzDoRemote(remoteUrl)

		require.Error(t, err)
		require.Nil(t, result)
	})
}
