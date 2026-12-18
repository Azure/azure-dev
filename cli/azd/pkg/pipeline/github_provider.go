// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template"

	"github.com/azure/azure-dev/cli/azd/internal"
	"github.com/azure/azure-dev/cli/azd/pkg/account"
	"github.com/azure/azure-dev/cli/azd/pkg/entraid"
	"github.com/azure/azure-dev/cli/azd/pkg/environment"
	githubRemote "github.com/azure/azure-dev/cli/azd/pkg/github"
	"github.com/azure/azure-dev/cli/azd/pkg/graphsdk"
	"github.com/azure/azure-dev/cli/azd/pkg/infra/provisioning"
	"github.com/azure/azure-dev/cli/azd/pkg/input"
	"github.com/azure/azure-dev/cli/azd/pkg/output"
	"github.com/azure/azure-dev/cli/azd/pkg/output/ux"
	"github.com/azure/azure-dev/cli/azd/pkg/tools"
	"github.com/azure/azure-dev/cli/azd/pkg/tools/git"
	"github.com/azure/azure-dev/cli/azd/pkg/tools/github"
	"github.com/azure/azure-dev/cli/azd/resources"
)

// GitHubScmProvider implements ScmProvider using GitHub as the provider
// for source control manager.
type GitHubScmProvider struct {
	newGitHubRepoCreated bool
	console              input.Console
	ghCli                *github.Cli
	gitCli               *git.Cli
}

func NewGitHubScmProvider(
	console input.Console,
	ghCli *github.Cli,
	gitCli *git.Cli,
) ScmProvider {
	return &GitHubScmProvider{
		console: console,
		ghCli:   ghCli,
		gitCli:  gitCli,
	}
}

// ***  subareaProvider implementation ******

// requiredTools return the list of external tools required by
// GitHub provider during its execution.
func (p *GitHubScmProvider) requiredTools(ctx context.Context) ([]tools.ExternalTool, error) {
	return []tools.ExternalTool{p.ghCli}, nil
}

// preConfigureCheck check the current state of external tools and any
// other dependency to be as expected for execution.
func (p *GitHubScmProvider) preConfigureCheck(
	ctx context.Context,
	pipelineManagerArgs PipelineManagerArgs,
	infraOptions provisioning.Options,
	projectPath string,
) (bool, error) {
	return ensureGitHubLogin(ctx, projectPath, p.ghCli, p.gitCli, github.GitHubHostName, p.console)
}

// name returns the name of the provider
func (p *GitHubScmProvider) Name() string {
	return gitHubDisplayName
}

// ***  scmProvider implementation ******

// configureGitRemote uses GitHub cli to guide user on setting a remote url
// for the local git project
func (p *GitHubScmProvider) configureGitRemote(
	ctx context.Context,
	repoPath string,
	remoteName string,
) (string, error) {
	// used to detect when the GitHub has created a new repo
	p.newGitHubRepoCreated = false

	// There are a few ways to configure the remote so offer a choice to the user.
	idx, err := p.console.Select(ctx, input.ConsoleOptions{
		Message: "Select how to configure the GitHub remote:",
		Options: []string{
			"Select an existing GitHub repository",
			"Create a new private GitHub repository",
			"Enter a remote URL directly",
		},
		DefaultValue: "Create a new private GitHub repository",
	})

	if err != nil {
		return "", fmt.Errorf("prompting for remote configuration type: %w", err)
	}

	var remoteUrl string

	switch idx {
	// Select from an existing GitHub repository
	case 0:
		remoteUrl, err = getRemoteUrlFromExisting(ctx, p.ghCli, p.console)
		if err != nil {
			return "", fmt.Errorf("getting remote from existing repository: %w", err)
		}
	// Create a new project
	case 1:
		remoteUrl, err = getRemoteUrlFromNewRepository(ctx, p.ghCli, repoPath, p.console)
		if err != nil {
			return "", fmt.Errorf("getting remote from new repository: %w", err)
		}
		p.newGitHubRepoCreated = true
	// Enter a URL directly.
	case 2:
		remoteUrl, err = getRemoteUrlFromPrompt(ctx, remoteName, p.console)
		if err != nil {
			return "", fmt.Errorf("getting remote from prompt: %w", err)
		}
	default:
		panic(fmt.Sprintf("unexpected selection index %d", idx))
	}

	return remoteUrl, nil
}

// defines the structure of an ssl git remote
var gitHubRemoteGitUrlRegex = regexp.MustCompile(`^git@[a-zA-Z0-9.-_]+:(.*?)(?:\.git)?$`)

// defines the structure of an HTTPS git remote
var gitHubRemoteHttpsUrlRegex = regexp.MustCompile(`^https://(?:www\.)?[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}/(.*?)(?:\.git)?$`)

// ErrRemoteHostIsNotGitHub the error used when a non GitHub remote is found
var ErrRemoteHostIsNotGitHub = errors.New("not a github host")

// credentialNameSanitizer replaces characters not allowed in federated identity credential names.
// Credential names only allow letters (A-Z, a-z), numbers, hyphens, and underscores.
var credentialNameSanitizer = regexp.MustCompile(`[^A-Za-z0-9\-_]`)

// gitRepoDetails extracts the information from a GitHub remote url into general scm concepts
// like owner, name and path
func (p *GitHubScmProvider) gitRepoDetails(ctx context.Context, remoteUrl string) (*gitRepositoryDetails, error) {
	slug := ""
	for _, r := range []*regexp.Regexp{gitHubRemoteGitUrlRegex, gitHubRemoteHttpsUrlRegex} {
		captures := r.FindStringSubmatch(remoteUrl)
		if captures != nil {
			slug = captures[1]
		}
	}
	if slug == "" {
		return nil, ErrRemoteHostIsNotGitHub
	}
	slugParts := strings.Split(slug, "/")
	repoDetails := &gitRepositoryDetails{
		owner:    slugParts[0],
		repoName: slugParts[1],
		remote:   remoteUrl,
	}
	repoDetails.url = fmt.Sprintf(
		"https://github.com/%s/%s",
		repoDetails.owner,
		repoDetails.repoName)

	return repoDetails, nil
}

// preventGitPush validate if GitHub actions are disabled and won't work before pushing
// changes to upstream.
func (p *GitHubScmProvider) preventGitPush(
	ctx context.Context,
	gitRepo *gitRepositoryDetails,
	remoteName string,
	branchName string) (bool, error) {
	// Don't need to check for preventing push on new created repos
	// Only check when using an existing repo in case github actions are disabled
	if !p.newGitHubRepoCreated {
		slug := gitRepo.owner + "/" + gitRepo.repoName
		return p.notifyWhenGitHubActionsAreDisabled(ctx, gitRepo.gitProjectPath, slug)
	}
	return false, nil
}

func (p *GitHubScmProvider) GitPush(
	ctx context.Context,
	gitRepo *gitRepositoryDetails,
	remoteName string,
	branchName string) error {
	return p.gitCli.PushUpstream(ctx, gitRepo.gitProjectPath, remoteName, branchName)
}

// enum type for taking a choice after finding GitHub actions disabled.
type gitHubActionsEnablingChoice int

// defines the options upon detecting GitHub actions disabled.
const (
	manualChoice gitHubActionsEnablingChoice = iota
	cancelChoice
)

// enables gitHubActionsEnablingChoice to produce a string value.
func (selection gitHubActionsEnablingChoice) String() string {
	switch selection {
	case manualChoice:
		return "I have manually enabled GitHub Actions. Continue with pushing my changes."
	case cancelChoice:
		return "Exit without pushing my changes. I don't need to run GitHub actions right now."
	}
	panic("Tried to convert invalid input gitHubActionsEnablingChoice to string")
}

// notifyWhenGitHubActionsAreDisabled uses GitHub cli to check if actions are disabled
// or if at least one workflow is not listed. Returns true after interacting with user
// and if user decides to stop a current petition to push changes to upstream.
func (p *GitHubScmProvider) notifyWhenGitHubActionsAreDisabled(
	ctx context.Context,
	gitProjectPath,
	repoSlug string,
) (bool, error) {
	ghActionsInUpstreamRepo, err := p.ghCli.GitHubActionsExists(ctx, repoSlug)
	if err != nil {
		return false, err
	}

	if ghActionsInUpstreamRepo {
		// upstream is already listing GitHub actions.
		// There's no need to check if there are local workflows
		return false, nil
	}

	// Upstream has no GitHub actions listed.
	// See if there's at least one workflow file within .github/workflows
	ghLocalWorkflowFiles := false
	defaultGitHubWorkflowPathLocation := filepath.Join(
		gitProjectPath,
		".github",
		"workflows")
	err = filepath.WalkDir(defaultGitHubWorkflowPathLocation,
		func(directoryName string, file fs.DirEntry, e error) error {
			if e != nil {
				return e
			}
			fileName := file.Name()
			fileExtension := filepath.Ext(fileName)
			if fileExtension == ".yml" || fileExtension == ".yaml" {
				// ** workflow file found.
				// Now check if this file is already tracked by git.
				// If the file is not tracked, it means this is a new file (never pushed to mainstream)
				// A git untracked file should not be considered as GitHub workflow until it is pushed.
				newFile, err := p.gitCli.IsUntrackedFile(ctx, gitProjectPath, directoryName)
				if err != nil {
					return fmt.Errorf("checking workflow file %w", err)
				}
				if !newFile {
					ghLocalWorkflowFiles = true
				}
			}

			return nil
		})

	if err != nil {
		return false, fmt.Errorf("Getting GitHub local workflow files %w", err)
	}

	if ghLocalWorkflowFiles {
		message := fmt.Sprintf("\n%s\n"+
			" - If you forked and cloned a template, enable actions here: %s.\n"+
			" - Otherwise, check the GitHub Actions permissions here: %s.\n",
			output.WithHighLightFormat("GitHub actions are currently disabled for your repository."),
			output.WithHighLightFormat("https://github.com/%s/actions", repoSlug),
			output.WithHighLightFormat("https://github.com/%s/settings/actions", repoSlug))

		p.console.Message(ctx, message)

		rawSelection, err := p.console.Select(ctx, input.ConsoleOptions{
			Message: "How do you want to proceed?",
			Options: []string{
				manualChoice.String(),
				cancelChoice.String(),
			},
			DefaultValue: manualChoice.String(),
		})

		if err != nil {
			return false, fmt.Errorf("prompting to enable github actions: %w", err)
		}
		choice := gitHubActionsEnablingChoice(rawSelection)

		if choice == manualChoice {
			return false, nil
		}

		if choice == cancelChoice {
			return true, nil
		}
	}

	return false, nil
}

const (
	federatedIdentityIssuer   = "https://token.actions.githubusercontent.com"
	federatedIdentityAudience = "api://AzureADTokenExchange"
)

// GitHubCiProvider implements a CiProvider using GitHub to manage CI pipelines as
// GitHub actions.
type GitHubCiProvider struct {
	env                *environment.Environment
	credentialProvider account.SubscriptionCredentialProvider
	entraIdService     entraid.EntraIdService
	ghCli              *github.Cli
	gitCli             *git.Cli
	console            input.Console
}

func NewGitHubCiProvider(
	env *environment.Environment,
	credentialProvider account.SubscriptionCredentialProvider,
	entraIdService entraid.EntraIdService,
	ghCli *github.Cli,
	gitCli *git.Cli,
	console input.Console) CiProvider {
	return &GitHubCiProvider{
		env:                env,
		credentialProvider: credentialProvider,
		entraIdService:     entraIdService,
		ghCli:              ghCli,
		gitCli:             gitCli,
		console:            console,
	}
}

// ***  subareaProvider implementation ******

// requiredTools defines the requires tools for GitHub to be used as CI manager
func (p *GitHubCiProvider) requiredTools(ctx context.Context) ([]tools.ExternalTool, error) {
	return []tools.ExternalTool{p.ghCli}, nil
}

// preConfigureCheck validates that current state of tools and GitHub is as expected to
// execute.
func (p *GitHubCiProvider) preConfigureCheck(
	ctx context.Context,
	pipelineManagerArgs PipelineManagerArgs,
	infraOptions provisioning.Options,
	projectPath string,
) (bool, error) {
	updated, err := ensureGitHubLogin(ctx, projectPath, p.ghCli, p.gitCli, github.GitHubHostName, p.console)
	if err != nil {
		return updated, err
	}

	return updated, nil
}

// name returns the name of the provider.
func (p *GitHubCiProvider) Name() string {
	return gitHubDisplayName
}

func (p *GitHubCiProvider) credentialOptions(
	ctx context.Context,
	repoDetails *gitRepositoryDetails,
	infraOptions provisioning.Options,
	authType PipelineAuthType,
	credentials *entraid.AzureCredentials,
) (*CredentialOptions, error) {
	if authType == AuthTypeClientCredentials {
		return &CredentialOptions{
			EnableClientCredentials: true,
		}, nil
	}

	// If not specified default to federated credentials
	if authType == "" || authType == AuthTypeFederated {
		// Configure federated auth for both main branch and current branch
		branches := []string{repoDetails.branch}
		if !slices.Contains(branches, "main") {
			branches = append(branches, "main")
		}

		repoSlug := repoDetails.owner + "/" + repoDetails.repoName
		credentialSafeName := credentialNameSanitizer.ReplaceAllString(
			repoSlug, "-",
		)

		// Query OIDC subject claim customization and build subjects
		subjects, err := p.resolveOIDCSubjects(
			ctx, repoSlug, branches,
		)
		if err != nil {
			return nil, fmt.Errorf(
				"failed to resolve OIDC subjects: %w", err,
			)
		}

		federatedCredentials := []*graphsdk.FederatedIdentityCredential{
			{
				Name:    fmt.Sprintf("%s-pull_request", credentialSafeName),
				Issuer:  federatedIdentityIssuer,
				Subject: subjects.pullRequest,
				Description: new(
					"Created by Azure Developer CLI",
				),
				Audiences: []string{federatedIdentityAudience},
			},
		}

		// Track seen subjects to avoid duplicate FICs. When the OIDC
		// template omits "context", all suffixes collapse to the same
		// subject and Azure rejects duplicates on issuer+subject.
		seenSubjects := map[string]bool{subjects.pullRequest: true}

		for _, branch := range branches {
			subject := subjects.branches[branch]
			if seenSubjects[subject] {
				continue
			}
			seenSubjects[subject] = true

			safeBranchName := credentialNameSanitizer.ReplaceAllString(
				branch, "-",
			)
			branchCredentials := &graphsdk.FederatedIdentityCredential{
				Name:    fmt.Sprintf("%s-%s", credentialSafeName, safeBranchName),
				Issuer:  federatedIdentityIssuer,
				Subject: subject,
				Description: new(
					"Created by Azure Developer CLI",
				),
				Audiences: []string{federatedIdentityAudience},
			}

			federatedCredentials = append(
				federatedCredentials, branchCredentials,
			)
		}

		return &CredentialOptions{
			EnableFederatedCredentials: true,
			FederatedCredentialOptions: federatedCredentials,
		}, nil
	}

	return &CredentialOptions{
		EnableClientCredentials:    false,
		EnableFederatedCredentials: false,
	}, nil
}

const (
	gitHubWorkflowTemplatePath   = "pipeline/.github/azure-dev.ymlt"
	gitHubFederatedLoginTemplate = "github-federated-login"
	//nolint:gosec // G101: template block name, not a credential
	gitHubClientCredentialsLoginTemplate = "github-client-credentials-login"
	gitHubFederatedPermissionsTemplate   = "github-federated-permissions"
)

func renderGitHubWorkflowBlock(tmpl *template.Template, name string) (string, error) {
	var buf strings.Builder
	if err := tmpl.ExecuteTemplate(&buf, name, nil); err != nil {
		return "", fmt.Errorf("rendering GitHub workflow template block %q: %w", name, err)
	}
	return strings.Trim(strings.ReplaceAll(buf.String(), "\r\n", "\n"), "\n"), nil
}

// gitHubWorkflowAuthReminder tells the user how to update an existing azd-generated workflow after the pipeline
// switches to authType, since azd doesn't rewrite existing workflows. When previousUnknown is true, the lead-in
// notes that azd couldn't tell which method the workflow already uses.
func gitHubWorkflowAuthReminder(authType PipelineAuthType, isTerraform bool, previousUnknown bool) (string, error) {
	tmpl, err := template.
		New("azure-dev.yml").
		Option("missingkey=error").
		ParseFS(resources.PipelineFiles, gitHubWorkflowTemplatePath)
	if err != nil {
		return "", fmt.Errorf("parsing GitHub workflow template: %w", err)
	}

	lead := "azd didn't change your existing workflow. " +
		"If azd generated it, replace its Azure login step with:"
	if previousUnknown {
		lead = "azd didn't change your existing workflow, and couldn't tell which method it uses. " +
			"If azd generated it and it doesn't already match, replace its Azure login step with:"
	}

	lines := []string{
		output.WithWarningFormat(lead),
	}
	if authType == AuthTypeClientCredentials {
		loginStep, err := renderGitHubWorkflowBlock(tmpl, gitHubClientCredentialsLoginTemplate)
		if err != nil {
			return "", err
		}
		lines = append(
			lines,
			loginStep,
			"Also remove `id-token: write` from `permissions` if no other step needs OIDC.",
		)
		if isTerraform {
			lines = append(lines, "For Terraform, also remove `ARM_USE_OIDC` and add "+
				"`ARM_CLIENT_SECRET: ${{ secrets.ARM_CLIENT_SECRET }}` to the provision and deploy step env.")
		}
	} else {
		loginStep, err := renderGitHubWorkflowBlock(tmpl, gitHubFederatedLoginTemplate)
		if err != nil {
			return "", err
		}
		permissions, err := renderGitHubWorkflowBlock(tmpl, gitHubFederatedPermissionsTemplate)
		if err != nil {
			return "", err
		}
		lines = append(
			lines,
			loginStep,
			"Also ensure your workflow (or job, if it defines `permissions`) includes "+
				"these permissions alongside any others it needs:",
			permissions,
		)
		if isTerraform {
			lines = append(lines, "For Terraform, also add `ARM_USE_OIDC: \"true\"` to the job env and remove "+
				"`ARM_CLIENT_SECRET` from the provision and deploy step env. You can keep the repository secret.")
		}
	}
	lines = append(lines, "For custom workflows, such as ones using azure/login, make the equivalent change.")
	return strings.Join(lines, "\n"), nil
}

// ***  ciProvider implementation ******

// oidcSubjects holds the resolved OIDC subject strings for federated credentials.
type oidcSubjects struct {
	pullRequest string
	branches    map[string]string
}

// resolveOIDCSubjects queries the GitHub OIDC customization API, builds the
// auto-detected subject strings, and optionally prompts the user to confirm
// or override them.
func (p *GitHubCiProvider) resolveOIDCSubjects(
	ctx context.Context, repoSlug string, branches []string,
) (*oidcSubjects, error) {
	oidcConfig, repoInfo, err := p.detectOIDCConfig(ctx, repoSlug)
	if err != nil {
		return nil, err
	}

	subjects, err := buildAllSubjects(repoSlug, repoInfo, oidcConfig, branches)
	if p.console.IsNoPromptMode() {
		return subjects, err
	}
	if err == nil {
		return p.promptForSubjects(ctx, subjects)
	}

	p.console.Message(ctx, "")
	p.console.MessageUxItem(ctx, &ux.WarningMessage{
		Description: fmt.Sprintf("azd couldn't determine the GitHub Actions OIDC subjects: %v. "+
			"The workflow can't sign in to Azure if the subjects don't match.", err),
	})
	p.console.Message(ctx, "")

	const cancel = "Cancel setup"
	options := []string{oidcOptionCustom, cancel}
	selection, err := p.console.Select(ctx, input.ConsoleOptions{
		Message:                "Select how to proceed:",
		Options:                options,
		ShowOptionDetailsBelow: true,
		DefaultValue:           oidcOptionCustom,
		RequireInput:           true,
		Help:                   oidcSubjectHelp,
	})
	if err != nil {
		return nil, fmt.Errorf("prompting for OIDC subject choice: %w", err)
	}
	if options[selection] == cancel {
		p.console.Message(ctx, "Pipeline setup canceled. No federated credentials were added. Earlier changes were kept.")
		return nil, internal.ErrAbortedByUser
	}
	return p.promptCustomSubjects(ctx, branches, oidcSubjects{})
}

// detectOIDCConfig queries the GitHub OIDC customization API and fetches
// repo info if needed.
func (p *GitHubCiProvider) detectOIDCConfig(
	ctx context.Context, repoSlug string,
) (*github.OIDCSubjectConfig, *github.RepoInfo, error) {
	oidcConfig, err := p.ghCli.GetOIDCSubjectConfig(ctx, repoSlug)
	if err != nil {
		return nil, nil, fmt.Errorf(
			"failed to query OIDC config for %s: %w", repoSlug, err,
		)
	}

	var repoInfo *github.RepoInfo
	if !oidcConfig.UseDefault && needsRepoInfo(oidcConfig) {
		repoInfo, err = p.ghCli.GetRepoInfo(ctx, repoSlug)
		if err != nil {
			return nil, nil, fmt.Errorf(
				"failed to get repository info for OIDC"+
					" subject construction: %w", err,
			)
		}
	}
	return oidcConfig, repoInfo, nil
}

// needsRepoInfo returns true if the OIDC config contains claim keys that
// require numeric repository/owner IDs from the GitHub API.
func needsRepoInfo(config *github.OIDCSubjectConfig) bool {
	return slices.Contains(config.IncludeClaimKeys, "repository_owner_id") ||
		slices.Contains(config.IncludeClaimKeys, "repository_id")
}

// buildAllSubjects constructs all OIDC subject strings from config.
func buildAllSubjects(
	repoSlug string,
	repoInfo *github.RepoInfo,
	oidcConfig *github.OIDCSubjectConfig,
	branches []string,
) (*oidcSubjects, error) {
	prSubject, err := github.BuildOIDCSubject(
		repoSlug, repoInfo, oidcConfig, "pull_request",
	)
	if err != nil {
		return nil, err
	}

	branchSubjects := make(map[string]string, len(branches))
	for _, branch := range branches {
		subject, err := github.BuildOIDCSubject(
			repoSlug, repoInfo, oidcConfig,
			fmt.Sprintf("ref:refs/heads/%s", branch),
		)
		if err != nil {
			return nil, fmt.Errorf(
				"failed to build OIDC subject for branch %s: %w",
				branch, err,
			)
		}
		branchSubjects[branch] = subject
	}

	return &oidcSubjects{
		pullRequest: prSubject,
		branches:    branchSubjects,
	}, nil
}

const (
	oidcOptionUseDetected = "Use detected subjects (Recommended)"
	oidcOptionCustom      = "Enter custom subjects"
	oidcSubjectHelp       = "Each subject must exactly match the GitHub Actions OIDC token's 'sub' claim. " +
		"See https://docs.github.com/actions/reference/security/oidc#example-subject-claims"
)

// promptForSubjects shows the detected OIDC subjects and lets the user
// use them or override them.
func (p *GitHubCiProvider) promptForSubjects(
	ctx context.Context,
	detected *oidcSubjects,
) (*oidcSubjects, error) {
	// Display detected subjects
	p.console.Message(ctx, "")
	p.console.Message(ctx, "Detected OIDC subjects for GitHub Actions:")
	branchNames := slices.Sorted(maps.Keys(detected.branches))
	for _, branch := range branchNames {
		p.console.Message(
			ctx,
			fmt.Sprintf("  • Branch %s: %s", branch, detected.branches[branch]),
		)
	}
	p.console.Message(
		ctx,
		fmt.Sprintf("  • Pull request: %s", detected.pullRequest),
	)
	p.console.Message(ctx, "")

	options := []string{oidcOptionUseDetected, oidcOptionCustom}
	selection, err := p.console.Select(ctx, input.ConsoleOptions{
		Message: "Select how to configure OIDC subjects:",
		Options: options,
		OptionDetails: []string{
			"For the workflow generated by azd.",
			"For jobs that use a GitHub environment or need different subjects.",
		},
		ShowOptionDetailsBelow: true,
		DefaultValue:           oidcOptionUseDetected,
		RequireInput:           true,
		Help:                   oidcSubjectHelp,
	})
	if err != nil {
		return nil, fmt.Errorf("prompting for OIDC subject choice: %w", err)
	}

	if options[selection] == oidcOptionCustom {
		return p.promptCustomSubjects(ctx, branchNames, *detected)
	}
	return detected, nil
}

// promptCustomSubjects only pre-fills subjects when detection succeeded.
func (p *GitHubCiProvider) promptCustomSubjects(
	ctx context.Context, branchNames []string, defaults oidcSubjects,
) (*oidcSubjects, error) {
	result := &oidcSubjects{
		branches: make(map[string]string, len(branchNames)),
	}

	for _, branch := range branchNames {
		subject, err := p.console.Prompt(ctx, input.ConsoleOptions{
			Message: fmt.Sprintf(
				"Enter the OIDC subject for the '%s' branch credential:",
				branch,
			),
			DefaultValue: defaults.branches[branch],
			Help:         oidcSubjectHelp,
		})
		if err != nil {
			return nil, fmt.Errorf(
				"prompting for branch %s OIDC subject: %w", branch, err,
			)
		}
		subject = strings.TrimSpace(subject)
		if subject == "" {
			return nil, fmt.Errorf(
				"OIDC subject for branch %s cannot be empty", branch,
			)
		}
		result.branches[branch] = subject
	}

	prSubject, err := p.console.Prompt(ctx, input.ConsoleOptions{
		Message:      "Enter the OIDC subject for the pull request credential:",
		DefaultValue: defaults.pullRequest,
		Help:         oidcSubjectHelp,
	})
	if err != nil {
		return nil, fmt.Errorf(
			"prompting for pull request OIDC subject: %w", err,
		)
	}
	prSubject = strings.TrimSpace(prSubject)
	if prSubject == "" {
		return nil, fmt.Errorf(
			"OIDC subject for pull request cannot be empty",
		)
	}
	result.pullRequest = prSubject

	return result, nil
}

// configureConnection set up GitHub account with Azure Credentials for
// GitHub actions to use a service principal account to log in to Azure
// and make changes on behalf of a user.
func (p *GitHubCiProvider) configureConnection(
	ctx context.Context,
	repoDetails *gitRepositoryDetails,
	infraOptions provisioning.Options,
	authConfig *authConfiguration,
	credentialOptions *CredentialOptions,
) error {
	repoSlug := repoDetails.owner + "/" + repoDetails.repoName
	if credentialOptions.EnableClientCredentials {
		err := p.configureClientCredentialsAuth(ctx, infraOptions, repoSlug, authConfig.AzureCredentials)
		if err != nil {
			return fmt.Errorf("configuring client credentials auth: %w", err)
		}
	}

	if err := p.setPipelineVariables(ctx, repoSlug, infraOptions, authConfig.TenantId, authConfig.ClientId); err != nil {
		return fmt.Errorf("failed setting pipeline variables: %w", err)
	}

	return nil
}

// setPipelineVariables sets all the pipeline variables required for the pipeline to run.  This includes the environment
// variables that the core of azd uses (AZURE_ENV_NAME) as well as the variables that the provisioning system needs to run
// (AZURE_SUBSCRIPTION_ID, AZURE_LOCATION) as well as scenario specific variables (AZURE_RESOURCE_GROUP for resource group
// scoped deployments, a series of RS_ variables for terraform remote state)
func (p *GitHubCiProvider) setPipelineVariables(
	ctx context.Context,
	repoSlug string,
	infraOptions provisioning.Options,
	tenantId, clientId string,
) error {
	for name, value := range map[string]string{
		environment.EnvNameEnvVarName:        p.env.Name(),
		environment.LocationEnvVarName:       p.env.GetLocation(),
		environment.SubscriptionIdEnvVarName: p.env.GetSubscriptionId(),
		environment.TenantIdEnvVarName:       tenantId,
		"AZURE_CLIENT_ID":                    clientId,
	} {
		if err := p.ghCli.SetVariable(ctx, repoSlug, name, value, nil); err != nil {
			return fmt.Errorf("failed setting %s variable: %w", name, err)
		}
		p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
			Name: name,
			Kind: ux.GitHubVariable,
		})
	}

	if usesTerraform(infraOptions) {
		remoteStateKeys := []string{"RS_RESOURCE_GROUP", "RS_STORAGE_ACCOUNT", "RS_CONTAINER_NAME"}
		for _, key := range remoteStateKeys {
			value, ok := p.env.LookupEnv(key)
			if !ok || strings.TrimSpace(value) == "" {
				p.console.StopSpinner(ctx, "Configuring terraform", input.StepWarning)
				p.console.MessageUxItem(ctx, &ux.WarningMessage{
					Description: "Terraform Remote State configuration is invalid",
					HidePrefix:  true,
				})
				p.console.Message(
					ctx,
					fmt.Sprintf(
						"Visit %s for more information on configuring Terraform remote state",
						output.WithLinkFormat("https://aka.ms/azure-dev/terraform"),
					),
				)
				p.console.Message(ctx, "")
				return errors.New("terraform remote state is not correctly configured")
			}

			// env var was found
			if err := p.ghCli.SetVariable(ctx, repoSlug, key, value, nil); err != nil {
				return fmt.Errorf("setting terraform remote state variables: %w", err)
			}
			p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
				Name: key,
				Kind: ux.GitHubVariable,
			})
		}
	}

	if infraOptions.Provider == provisioning.Bicep {
		if rgName, has := p.env.LookupEnv(environment.ResourceGroupEnvVarName); has {
			if err := p.ghCli.SetVariable(ctx, repoSlug, environment.ResourceGroupEnvVarName, rgName, nil); err != nil {
				return fmt.Errorf("failed setting %s variable: %w", environment.ResourceGroupEnvVarName, err)
			}
		}
	}

	return nil
}

// Configures Github for standard Service Principal authentication with client id & secret
func (p *GitHubCiProvider) configureClientCredentialsAuth(
	ctx context.Context,
	infraOptions provisioning.Options,
	repoSlug string,
	credentials *entraid.AzureCredentials,
) error {
	/* #nosec G101 - Potential hardcoded credentials - false positive */
	secretName := "AZURE_CREDENTIALS"
	credsJson, err := json.Marshal(credentials)
	if err != nil {
		return fmt.Errorf("failed marshalling azure credentials: %w", err)
	}

	if err := p.ghCli.SetSecret(ctx, repoSlug, secretName, string(credsJson)); err != nil {
		return fmt.Errorf("failed setting %s secret: %w", secretName, err)
	}
	p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
		Name: secretName,
		Kind: ux.GitHubSecret,
	})

	if usesTerraform(infraOptions) {
		for key, info := range map[string]struct {
			value  string
			secret bool
		}{
			"ARM_TENANT_ID":     {credentials.TenantId, false},
			"ARM_CLIENT_ID":     {credentials.ClientId, false},
			"ARM_CLIENT_SECRET": {credentials.ClientSecret, true},
		} {
			if !info.secret {
				if err := p.ghCli.SetVariable(ctx, repoSlug, key, info.value, nil); err != nil {
					return fmt.Errorf("setting github variable %s:: %w", key, err)
				}
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name: key,
					Kind: ux.GitHubVariable,
				})
			} else {
				if err := p.ghCli.SetSecret(ctx, repoSlug, key, info.value); err != nil {
					return fmt.Errorf("setting github secret %s:: %w", key, err)
				}
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name: key,
					Kind: ux.GitHubSecret,
				})
			}
		}
	}

	return nil
}

// configurePipeline is a no-op for GitHub, as the pipeline is automatically
// created by creating the workflow files in .github directory.
func (p *GitHubCiProvider) configurePipeline(
	ctx context.Context,
	repoDetails *gitRepositoryDetails,
	options *configurePipelineOptions,
) (CiPipeline, error) {
	repoSlug := repoDetails.owner + "/" + repoDetails.repoName

	// Variables and Secrets for a gh-actions are independent from the gh-action. They are set on the repository level.
	// We need to clean up the previous values before setting the new ones.
	// By doing this, we are handling:
	// - When a secret is moved to be a variable (or vice versa). Don't leak the previous value on the pipeline.
	// - When there was a previous additional variable/secret set and then it was updated to empty string or unset from .env.
	msg := ""
	var procErr error
	ciVariables := map[string]string{}
	ciSecrets := []string{}
	if len(options.projectVariables) > 0 || len(options.providerParameters) > 0 {
		msg = "Setting up project's variables to be used in the pipeline"
		ciSecretsInstance, err := p.ghCli.ListSecrets(ctx, repoSlug)
		if err != nil {
			return nil, fmt.Errorf("unable to get list of repository secrets: %w", err)
		}
		ciVariablesInstance, err := p.ghCli.ListVariables(ctx, repoSlug, nil)
		if err != nil {
			return nil, fmt.Errorf("unable to get list of repository variables: %w", err)
		}
		ciSecrets = ciSecretsInstance
		ciVariables = ciVariablesInstance
		p.console.ShowSpinner(ctx, msg, input.Step)
	}

	defer func() {
		if msg != "" {
			p.console.StopSpinner(ctx, msg, input.GetStepResultFormat(procErr))
		}
		if procErr == nil {
			hasSecrets := options.clientCredentials || len(options.secrets) > 0
			p.console.MessageUxItem(ctx, &ux.MultilineMessage{
				Lines: []string{
					"",
					"GitHub Actions secrets and variables are now configured. You can view them at this link:",
					output.WithLinkFormat("%s", actionsSettingsUrl(repoSlug, hasSecrets)),
					""},
			})
		}
	}()

	// create map of variables for O(1) lookup during clean up
	variablesAndSecretsMap := make(map[string]string, len(options.projectVariables)+len(options.projectSecrets))
	for _, value := range options.projectVariables {
		variablesAndSecretsMap[value] = value
	}
	for _, value := range options.projectSecrets {
		variablesAndSecretsMap[value] = value
	}
	for _, providerParam := range options.providerParameters {
		for _, envVar := range providerParam.EnvVarMapping {
			variablesAndSecretsMap[envVar] = envVar
		}
	}

	deleteAllUnused := false
	ignoreAllUnused := false
	updateAllDuplicates := false
	ignoreAllDuplicates := false
	toBeSetSecrets := maps.Clone(options.secrets)
	const selectionIgnore string = "Keep existing secret from pipeline (ignore)."
	const selectionIgnoreAll string = "Keep ALL existing secrets from pipeline (ignore this and any other existing secret)."
	const selectionUpdate string = "Set the secret again (update)."
	const selectionUpdateAll string = "Set ALL existing secrets again (update this and any other existing secret)."
	const selectionIgnoreUnused string = "Ignore and keep the secret."
	const selectionIgnoreAllUnused string = "Ignore and keep ALL unused secrets from the pipeline."
	const selectionDelete string = "Delete the secret from the pipeline."
	const selectionDeleteAll string = "Delete ALL unused secrets from the pipeline."

	// iterate the existing secrets on the pipeline and remove the ones matching the project's secrets or variables
	for _, existingSecret := range ciSecrets {
		if _, willBeUpdated := toBeSetSecrets[existingSecret]; willBeUpdated {
			if ignoreAllDuplicates {
				// ignore this secret, as it will be updated
				delete(toBeSetSecrets, existingSecret)
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingSecret,
					Kind:   ux.GitHubSecret,
					Action: "Ignore",
				})
				continue
			}
			if updateAllDuplicates {
				// if the secret will be updated, we don't need to delete it
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingSecret,
					Kind:   ux.GitHubSecret,
					Action: "Update",
				})
				continue
			}
			// prompt the user to ignore or delete the secret
			options := []string{
				selectionIgnore,
				selectionIgnoreAll,
				selectionUpdate,
				selectionUpdateAll,
			}
			selectionIndex, err := p.console.Select(ctx, input.ConsoleOptions{
				Message: fmt.Sprintf(
					"The secret %s already exists in the pipeline. What would you like azd to do?", existingSecret),
				Options:      options,
				DefaultValue: selectionIgnore,
			})
			if err != nil {
				procErr = fmt.Errorf("prompting for secret update: %w", err)
				return nil, procErr
			}
			switch options[selectionIndex] {
			case selectionIgnore:
				delete(toBeSetSecrets, existingSecret)
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingSecret,
					Kind:   ux.GitHubSecret,
					Action: "Ignore",
				})
			case selectionIgnoreAll:
				ignoreAllDuplicates = true
				delete(toBeSetSecrets, existingSecret)
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingSecret,
					Kind:   ux.GitHubSecret,
					Action: "Ignore",
				})
			case selectionUpdate:
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingSecret,
					Kind:   ux.GitHubSecret,
					Action: "Update",
				})
			case selectionUpdateAll:
				updateAllDuplicates = true
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingSecret,
					Kind:   ux.GitHubSecret,
					Action: "Update",
				})
			}
			continue
		}
		// only delete if the secret is defined in the project's secrets or variables (azure.yaml)
		if _, exists := variablesAndSecretsMap[existingSecret]; exists {
			if ignoreAllUnused {
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingSecret,
					Kind:   ux.GitHubSecret,
					Action: "Ignore un-used",
				})
				continue
			}
			if deleteAllUnused {
				deleteErr := p.ghCli.DeleteSecret(ctx, repoSlug, existingSecret)
				if deleteErr != nil {
					procErr = fmt.Errorf("failed deleting %s secret: %w", existingSecret, deleteErr)
					return nil, procErr
				}
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingSecret,
					Kind:   ux.GitHubSecret,
					Action: "Delete un-used",
				})
				continue
			}
			// prompt the user to ignore or delete the secret
			options := []string{
				selectionIgnoreUnused,
				selectionIgnoreAllUnused,
				selectionDelete,
				selectionDeleteAll,
			}
			selectionIndex, err := p.console.Select(ctx, input.ConsoleOptions{
				Message: fmt.Sprintf(
					"The secret %s exists in the pipeline but is no longer required. What would you like azd to do?",
					existingSecret),
				Options:      options,
				DefaultValue: selectionIgnoreUnused,
			})
			if err != nil {
				procErr = fmt.Errorf("prompting for secret update: %w", err)
				return nil, procErr
			}
			switch options[selectionIndex] {
			case selectionIgnoreUnused:
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingSecret,
					Kind:   ux.GitHubSecret,
					Action: "Ignore un-used",
				})
			case selectionIgnoreAllUnused:
				ignoreAllUnused = true
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingSecret,
					Kind:   ux.GitHubSecret,
					Action: "Ignore un-used",
				})
			case selectionDelete:
				deleteErr := p.ghCli.DeleteSecret(ctx, repoSlug, existingSecret)
				if deleteErr != nil {
					procErr = fmt.Errorf("failed deleting %s secret: %w", existingSecret, deleteErr)
					return nil, procErr
				}
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingSecret,
					Kind:   ux.GitHubSecret,
					Action: "Delete un-used",
				})
			case selectionDeleteAll:
				deleteAllUnused = true
				deleteErr := p.ghCli.DeleteSecret(ctx, repoSlug, existingSecret)
				if deleteErr != nil {
					procErr = fmt.Errorf("failed deleting %s secret: %w", existingSecret, deleteErr)
					return nil, procErr
				}
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingSecret,
					Kind:   ux.GitHubSecret,
					Action: "Delete un-used",
				})
			}
		}
	}

	deleteAllUnusedVars := false
	ignoreAllUnusedVars := false
	updateAllDuplicatesVars := false
	ignoreAllDuplicatesVars := false
	toBeSetVariables := maps.Clone(options.variables)
	const selectionIgnoreVars string = "Keep existing variable from pipeline (ignore)."
	const selectionIgnoreAllVars string = "Keep ALL existing variables from pipeline " +
		"(ignore this and any other existing variable)."
	const selectionUpdateVars string = "Set the variable again (update)."
	const selectionUpdateAllVars string = "Set ALL existing variables again (update this and any other existing variable)."
	const selectionIgnoreUnusedVars string = "Ignore and keep the variable."
	const selectionIgnoreAllUnusedVars string = "Ignore and keep ALL unused variables from the pipeline."
	const selectionDeleteVars string = "Delete the variable from the pipeline."
	const selectionDeleteAllVars string = "Delete ALL unused variables from the pipeline."
	// iterate the existing variables on the pipeline and remove the ones matching the project's secrets or variables
	for existingVariable, existingVariableValue := range ciVariables {
		if valueToBeSet, willBeUpdated := toBeSetVariables[existingVariable]; willBeUpdated {
			if existingVariableValue == valueToBeSet {
				// the variable is already set to the same value, so we can ignore it
				delete(toBeSetVariables, existingVariable)
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingVariable,
					Kind:   ux.GitHubVariable,
					Action: "Unchanged",
				})
				continue
			}
			if ignoreAllDuplicatesVars {
				// ignore this variable, as it will be updated
				delete(toBeSetVariables, existingVariable)
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingVariable,
					Kind:   ux.GitHubVariable,
					Action: "Ignore",
				})
				continue
			}
			if updateAllDuplicatesVars {
				// if the secret will be updated, we don't need to delete it
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingVariable,
					Kind:   ux.GitHubVariable,
					Action: "Update",
				})
				continue
			}
			// prompt the user to ignore or delete the secret
			options := []string{
				selectionIgnoreVars,
				selectionIgnoreAllVars,
				selectionUpdateVars,
				selectionUpdateAllVars,
			}
			selectionIndex, err := p.console.Select(ctx, input.ConsoleOptions{
				Message: fmt.Sprintf(
					"The variable %s already exists in the pipeline. What would you like azd to do?", existingVariable),
				Options:      options,
				DefaultValue: selectionIgnoreVars,
			})
			if err != nil {
				procErr = fmt.Errorf("prompting for variable update: %w", err)
				return nil, procErr
			}
			switch options[selectionIndex] {
			case selectionIgnoreVars:
				delete(toBeSetVariables, existingVariable)
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingVariable,
					Kind:   ux.GitHubVariable,
					Action: "Ignore",
				})
			case selectionIgnoreAllVars:
				ignoreAllDuplicatesVars = true
				delete(toBeSetVariables, existingVariable)
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingVariable,
					Kind:   ux.GitHubVariable,
					Action: "Ignore",
				})
			case selectionUpdateVars:
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingVariable,
					Kind:   ux.GitHubVariable,
					Action: "Update",
				})
			case selectionUpdateAllVars:
				updateAllDuplicatesVars = true
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingVariable,
					Kind:   ux.GitHubVariable,
					Action: "Update",
				})
			}
			continue
		}
		// only delete if the variable is defined in the project's secrets or variables (azure.yaml)
		if _, exists := variablesAndSecretsMap[existingVariable]; exists {
			if ignoreAllUnusedVars {
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingVariable,
					Kind:   ux.GitHubVariable,
					Action: "Ignore un-used",
				})
				continue
			}
			if deleteAllUnusedVars {
				deleteErr := p.ghCli.DeleteVariable(ctx, repoSlug, existingVariable)
				if deleteErr != nil {
					procErr = fmt.Errorf("failed deleting %s variable: %w", existingVariable, deleteErr)
					return nil, procErr
				}
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingVariable,
					Kind:   ux.GitHubVariable,
					Action: "Delete un-used",
				})
				continue
			}
			// prompt the user to ignore or delete the variable
			options := []string{
				selectionIgnoreUnusedVars,
				selectionIgnoreAllUnusedVars,
				selectionDeleteVars,
				selectionDeleteAllVars,
			}
			selectionIndex, err := p.console.Select(ctx, input.ConsoleOptions{
				Message: fmt.Sprintf(
					"The variable %s exists in the pipeline but is no longer required. What would you like azd to do?",
					existingVariable),
				Options:      options,
				DefaultValue: selectionIgnoreUnusedVars,
			})
			if err != nil {
				procErr = fmt.Errorf("prompting for variable update: %w", err)
				return nil, procErr
			}
			switch options[selectionIndex] {
			case selectionIgnoreUnusedVars:
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingVariable,
					Kind:   ux.GitHubVariable,
					Action: "Ignore un-used",
				})
			case selectionIgnoreAllUnusedVars:
				ignoreAllUnusedVars = true
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingVariable,
					Kind:   ux.GitHubVariable,
					Action: "Ignore un-used",
				})
			case selectionDeleteVars:
				deleteErr := p.ghCli.DeleteVariable(ctx, repoSlug, existingVariable)
				if deleteErr != nil {
					procErr = fmt.Errorf("failed deleting %s variable: %w", existingVariable, deleteErr)
					return nil, procErr
				}
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingVariable,
					Kind:   ux.GitHubVariable,
					Action: "Delete un-used",
				})
			case selectionDeleteAllVars:
				deleteAllUnusedVars = true
				deleteErr := p.ghCli.DeleteVariable(ctx, repoSlug, existingVariable)
				if deleteErr != nil {
					procErr = fmt.Errorf("failed deleting %s variable: %w", existingVariable, deleteErr)
					return nil, procErr
				}
				p.console.MessageUxItem(ctx, &ux.CreatedRepoValue{
					Name:   existingVariable,
					Kind:   ux.GitHubVariable,
					Action: "Delete un-used",
				})
			}
		}
	}

	// set the new variables and secrets
	for key, value := range toBeSetSecrets {
		if err := p.ghCli.SetSecret(ctx, repoSlug, key, value); err != nil {
			procErr = fmt.Errorf("failed setting %s secret: %w", key, err)
			return nil, procErr
		}
	}

	for key, value := range toBeSetVariables {
		if err := p.ghCli.SetVariable(ctx, repoSlug, key, value, nil); err != nil {
			procErr = fmt.Errorf("failed setting %s secret: %w", key, err)
			return nil, procErr
		}
	}

	return &workflow{
		repoDetails: repoDetails,
		file:        options.pipelineFile,
		ghCli:       p.ghCli,
	}, nil
}

// actionsSettingsUrl returns the GitHub Actions settings page for the repository. Secrets are only created for
// client credentials auth or project secrets, so the variables page is the better landing page when there are none.
func actionsSettingsUrl(repoSlug string, hasSecrets bool) string {
	page := "variables"
	if hasSecrets {
		page = "secrets"
	}
	return fmt.Sprintf("https://github.com/%s/settings/%s/actions", repoSlug, page)
}

// workflow is the implementation for a CiPipeline for GitHub
type workflow struct {
	repoDetails *gitRepositoryDetails
	ghCli       *github.Cli
	// file is the name of the default workflow file (azure-dev.yml or azure-dev.yaml) in the repository, if any.
	file string
}

func (w *workflow) name() string {
	return "actions"
}

func (w *workflow) url(ctx context.Context) string {
	overview := w.repoDetails.url + "/actions"
	if w.file == "" || !w.repoDetails.pushStatus {
		return overview
	}
	// Pushing a nested project may leave the root workflow untracked.
	path := fmt.Sprintf("/repos/%s/%s/actions/workflows/%s", w.repoDetails.owner, w.repoDetails.repoName, w.file)
	if _, err := w.ghCli.ApiCall(ctx, github.GitHubHostName, path, github.ApiCallOptions{}); err != nil {
		log.Printf("Could not confirm GitHub workflow %s; using the Actions overview: %v", w.file, err)
		return overview
	}
	return overview + "/workflows/" + w.file
}

// ensureGitHubLogin ensures the user is logged into the GitHub CLI. If not, it prompt the user
// if they would like to log in and if so runs `gh auth login` interactively.
func ensureGitHubLogin(
	ctx context.Context,
	projectPath string,
	ghCli *github.Cli,
	gitCli *git.Cli,
	hostname string,
	console input.Console) (bool, error) {
	authResult, err := ghCli.GetAuthStatus(ctx, hostname)
	if err != nil {
		return false, err
	}

	if authResult.LoggedIn {
		return false, nil
	}

	for {
		var accept bool
		accept, err := console.Confirm(ctx, input.ConsoleOptions{
			Message:      "This command requires you to be logged into GitHub. Log in using the GitHub CLI?",
			DefaultValue: true,
		})
		if err != nil {
			return false, fmt.Errorf("prompting to log in to github: %w", err)
		}

		if !accept {
			return false, errors.New("interactive GitHub login declined; use `gh auth login` to log into GitHub")
		}

		ghGitProtocol, err := ghCli.GetGitProtocolType(ctx)
		if err != nil {
			return false, err
		}

		if err := ghCli.Login(ctx, hostname); err == nil {
			if github.RunningOnCodespaces() && projectPath != "" && ghGitProtocol == github.GitHttpsProtocolType {
				// For HTTPS, using gh as credential helper will avoid git asking for password
				// Credential helper is only set for codespaces to improve the experience,
				// see more about this here: https://github.com/Azure/azure-dev/issues/2451
				if err := gitCli.SetGitHubAuthForRepo(
					ctx, projectPath, fmt.Sprintf("https://%s", hostname), ghCli.BinaryPath()); err != nil {
					return false, err
				}
			}
			return true, nil
		}

		fmt.Fprintln(console.Handles().Stdout, "There was an issue logging into GitHub.")
	}
}

// getRemoteUrlFromExisting let user to select an existing repository from his/her account and
// returns the remote url for that repository.
func getRemoteUrlFromExisting(ctx context.Context, ghCli *github.Cli, console input.Console) (string, error) {
	repos, err := ghCli.ListRepositories(ctx)
	if err != nil {
		return "", fmt.Errorf("listing existing repositories: %w", err)
	}

	options := make([]string, 0, len(repos))
	for _, repo := range repos {
		options = append(options, repo.NameWithOwner)
	}

	if len(options) == 0 {
		return "", errors.New("no existing GitHub repositories found")
	}

	repoIdx, err := console.Select(ctx, input.ConsoleOptions{
		Message: "Choose an existing GitHub repository",
		Options: options,
	})

	if err != nil {
		return "", fmt.Errorf("prompting for repository: %w", err)
	}

	return selectRemoteUrl(ctx, ghCli, repos[repoIdx])
}

// selectRemoteUrl let user to type and enter the url from an existing GitHub repo.
// If the url is valid, the remote url is returned. Otherwise an error is returned.
func selectRemoteUrl(ctx context.Context, ghCli *github.Cli, repo github.GhCliRepository) (string, error) {
	protocolType, err := ghCli.GetGitProtocolType(ctx)
	if err != nil {
		return "", fmt.Errorf("detecting default protocol: %w", err)
	}

	switch protocolType {
	case github.GitHttpsProtocolType:
		return repo.HttpsUrl, nil
	case github.GitSshProtocolType:
		return repo.SshUrl, nil
	default:
		panic(fmt.Sprintf("unexpected protocol type: %s", protocolType))
	}
}

// getRemoteUrlFromNewRepository creates a new repository on GitHub and returns its remote url
func getRemoteUrlFromNewRepository(
	ctx context.Context,
	ghCli *github.Cli,
	currentPathName string,
	console input.Console,
) (string, error) {
	var repoName string
	currentDirectoryName := filepath.Base(currentPathName)

	for {
		name, err := console.Prompt(ctx, input.ConsoleOptions{
			Message:      "Enter a new GitHub repository name:",
			DefaultValue: currentDirectoryName,
		})
		if err != nil {
			return "", fmt.Errorf("asking for new repository name: %w", err)
		}

		err = ghCli.CreatePrivateRepository(ctx, name)
		if errors.Is(err, github.ErrRepositoryNameInUse) {
			console.Message(ctx, fmt.Sprintf("error: the repository name '%s' is already in use\n", name))
			continue // try again
		} else if err != nil {
			return "", fmt.Errorf("creating repository: %w", err)
		} else {
			repoName = name
			break
		}
	}

	repo, err := ghCli.ViewRepository(ctx, repoName)
	if err != nil {
		return "", fmt.Errorf("fetching repository info: %w", err)
	}

	return selectRemoteUrl(ctx, ghCli, repo)
}

// getRemoteUrlFromPrompt interactively prompts the user for a URL for a GitHub repository. It validates
// that the URL is well formed and is in the correct format for a GitHub repository.
func getRemoteUrlFromPrompt(ctx context.Context, remoteName string, console input.Console) (string, error) {
	remoteUrl := ""

	for remoteUrl == "" {
		promptValue, err := console.Prompt(ctx, input.ConsoleOptions{
			Message: fmt.Sprintf("Enter the url to use for remote %s:", remoteName),
		})

		if err != nil {
			return "", fmt.Errorf("prompting for remote url: %w", err)
		}

		remoteUrl = promptValue

		if _, err := githubRemote.GetSlugForRemote(remoteUrl); errors.Is(err, githubRemote.ErrRemoteHostIsNotGitHub) {
			fmt.Fprintf(console.Handles().Stdout, "error: \"%s\" is not a valid GitHub URL.\n", remoteUrl)

			// So we retry from the loop.
			remoteUrl = ""
		}
	}

	return remoteUrl, nil
}
