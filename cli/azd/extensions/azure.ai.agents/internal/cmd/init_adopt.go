// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	osExec "os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"azureaiagent/internal/cmd/nextstep"
	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/inittelemetry"
	"azureaiagent/internal/pkg/agents/agent_api"
	"azureaiagent/internal/pkg/agents/agent_yaml"
	"azureaiagent/internal/pkg/paths"
	"azureaiagent/internal/project"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/config"
	"github.com/azure/azure-dev/cli/azd/pkg/exec"
	"github.com/azure/azure-dev/cli/azd/pkg/foundry"
	"github.com/azure/azure-dev/cli/azd/pkg/input"
	"github.com/azure/azure-dev/cli/azd/pkg/osutil"
	"github.com/azure/azure-dev/cli/azd/pkg/output"
	"github.com/azure/azure-dev/cli/azd/pkg/tools/github"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"gopkg.in/yaml.v3"
)

type azureYamlManifestInfo struct {
	hasServices       bool
	hasAgentService   bool
	hasPromptAgent    bool
	hasNonPromptAgent bool
	hasUnresolvedRefs bool
	promptHarness     string
}

type authenticatedManifestReader func(context.Context, string) ([]byte, error)

type initSourceKind int

const (
	initSourceLocal initSourceKind = iota
	initSourceHTTP
)

var windowsDrivePathPattern = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

func classifyInitSource(source string) (initSourceKind, error) {
	if windowsDrivePathPattern.MatchString(source) || strings.HasPrefix(source, `\\`) {
		return initSourceLocal, nil
	}

	parsed, err := url.Parse(source)
	if err != nil {
		return initSourceLocal, nil
	}
	if parsed.Scheme == "" {
		return initSourceLocal, nil
	}
	if strings.EqualFold(parsed.Scheme, "http") || strings.EqualFold(parsed.Scheme, "https") {
		return initSourceHTTP, nil
	}

	return initSourceLocal, exterrors.Validation(
		exterrors.CodeInvalidManifestPointer,
		fmt.Sprintf("unsupported manifest URI scheme %q", parsed.Scheme),
		"Use an existing local azure.yaml path or an HTTP(S) URL.",
	)
}

func safeInitSourceDisplay(source string) string {
	kind, err := classifyInitSource(source)
	if err != nil || kind == initSourceLocal {
		return source
	}

	parsed, err := url.Parse(source)
	if err != nil {
		return "provided URL"
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

func redactURLFromText(text, rawURL string) string {
	if rawURL == "" {
		return text
	}
	text = strings.ReplaceAll(text, rawURL, safeInitSourceDisplay(rawURL))
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return text
	}
	if parsed.User != nil {
		if password, ok := parsed.User.Password(); ok && password != "" {
			text = strings.ReplaceAll(text, password, "[redacted]")
		}
		if username := parsed.User.Username(); username != "" {
			text = strings.ReplaceAll(text, username, "[redacted]")
		}
	}
	for key, values := range parsed.Query() {
		text = strings.ReplaceAll(text, key, "[redacted]")
		for _, value := range values {
			if value != "" {
				text = strings.ReplaceAll(text, value, "[redacted]")
			}
		}
	}
	if parsed.Fragment != "" {
		text = strings.ReplaceAll(text, parsed.Fragment, "[redacted]")
	}
	return text
}

func redactNestedErrorURLs(text string, err error, depth int) string {
	if err == nil || depth > 64 {
		return text
	}

	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		text = redactURLFromText(text, urlErr.URL)
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, nested := range multi.Unwrap() {
			text = redactNestedErrorURLs(text, nested, depth+1)
		}
		return text
	}
	return redactNestedErrorURLs(text, errors.Unwrap(err), depth+1)
}

func safeInitSourceError(err error, source string) string {
	if err == nil {
		return ""
	}
	text := redactURLFromText(err.Error(), source)
	return redactNestedErrorURLs(text, err, 0)
}

func (i azureYamlManifestInfo) promptOnly() bool {
	return i.hasPromptAgent && !i.hasNonPromptAgent && !i.hasUnresolvedRefs
}

// inspectAzureYaml identifies unified manifests and Agent services.
//
// Local references are resolved against projectRoot. Remote references
// wait for the sample directory download.
func inspectAzureYaml(content []byte, projectRoot string) (azureYamlManifestInfo, error) {
	var info azureYamlManifestInfo
	var top map[string]any
	if err := yaml.Unmarshal(content, &top); err != nil {
		return info, nil
	}

	services, ok := top["services"].(map[string]any)
	if !ok {
		return info, nil
	}
	info.hasServices = true

	for serviceName, svc := range services {
		svcMap, ok := svc.(map[string]any)
		if !ok {
			continue
		}

		host, _ := svcMap["host"].(string)
		if hasAzureYamlFileRef(svcMap) {
			if projectRoot == "" {
				info.hasUnresolvedRefs = true
			} else {
				resolved, err := foundry.ResolveFileRefs(svcMap, projectRoot)
				if err != nil {
					return info, fmt.Errorf(
						"resolving $ref includes for service %q: %w",
						serviceName,
						err,
					)
				}
				svcMap = resolved
			}
		}

		if host == AiAgentHost {
			info.hasAgentService = true
			kind, _ := svcMap["kind"].(string)
			if strings.EqualFold(strings.TrimSpace(kind), string(agent_yaml.AgentKindPrompt)) {
				info.hasPromptAgent = true
				harness, _ := svcMap["harness"].(map[string]any)
				if harnessType, _ := harness["type"].(string); agent_api.IsCopilotHarness(harnessType) {
					info.promptHarness = harnessType
				}
			} else {
				info.hasNonPromptAgent = true
			}
		}
	}

	return info, nil
}

func hasAzureYamlFileRef(value any) bool {
	switch typed := value.(type) {
	case map[string]any:
		if _, ok := typed["$ref"]; ok {
			return true
		}
		for _, child := range typed {
			if hasAzureYamlFileRef(child) {
				return true
			}
		}
	case []any:
		if slices.ContainsFunc(typed, hasAzureYamlFileRef) {
			return true
		}
	}

	return false
}

func missingAgentServiceError(templatePointer string) error {
	templatePointer = safeInitSourceDisplay(templatePointer)
	return exterrors.Validation(
		exterrors.CodeInvalidManifestPointer,
		fmt.Sprintf(
			"manifest %q is an azure.yaml project document but does not declare an agent service",
			templatePointer,
		),
		fmt.Sprintf(
			"add a service with host: %s directly in azure.yaml, or use a root $ref from that service",
			AiAgentHost,
		),
	)
}

func loadExplicitAzureYaml(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	flags *initFlags,
	httpClient *http.Client,
) ([]byte, error) {
	defer inittelemetry.Start(ctx, inittelemetry.TemplateLoading)()

	if err := checkNotDirectory(flags.templatePointer); err != nil {
		return nil, err
	}

	content, err := readExplicitManifestContent(
		ctx,
		flags.templatePointer,
		httpClient,
		func(ctx context.Context, pointer string) ([]byte, error) {
			return readAuthenticatedManifestContent(ctx, azdClient, pointer)
		},
	)
	if err != nil {
		return nil, err
	}

	return validateExplicitAzureYamlContent(flags.templatePointer, content)
}

func validateExplicitAzureYamlContent(templatePointer string, content []byte) ([]byte, error) {
	display := safeInitSourceDisplay(templatePointer)
	projectRoot := ""
	if isLocalFilePath(templatePointer) {
		projectRoot = filepath.Dir(templatePointer)
	}
	info, err := inspectAzureYaml(content, projectRoot)
	if err != nil {
		return nil, err
	}
	if info.hasServices {
		if !info.hasAgentService && !info.hasUnresolvedRefs {
			return nil, missingAgentServiceError(templatePointer)
		}
		if !info.hasUnresolvedRefs {
			if _, err := findAzureYamlEnvironmentReferences(content, projectRoot); err != nil {
				return nil, err
			}
		}
		return content, nil
	}

	var document map[string]any
	if err := yaml.Unmarshal(content, &document); err != nil {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			fmt.Sprintf("parsing azure.yaml project document from %q: %s", display, err),
			"Provide a valid azure.yaml project document with an azure.ai.agent service.",
		)
	}

	if _, hasTemplate := document["template"]; hasTemplate {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			"AgentManifest documents with a top-level 'template:' field are no longer accepted by init",
			"Extract the template into an azure.ai.agent service in azure.yaml, "+
				"or reference the direct definition from that service with $ref.",
		)
	}
	if kind := strings.TrimSpace(fmt.Sprint(document["kind"])); kind != "" && kind != "<nil>" {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			fmt.Sprintf("standalone agent definition with kind %q is no longer accepted by init", kind),
			"Create an azure.yaml project document and place the definition on an azure.ai.agent service, "+
				"or reference the direct definition from that service with $ref.",
		)
	}

	return nil, exterrors.Validation(
		exterrors.CodeInvalidAgentManifest,
		fmt.Sprintf("%q is not an azure.yaml project document", display),
		"Provide an azure.yaml document with a services mapping and at least one azure.ai.agent service.",
	)
}

func validateLocalExplicitAzureYaml(ctx context.Context, templatePointer string) ([]byte, bool, error) {
	kind, err := classifyInitSource(templatePointer)
	if err != nil {
		return nil, false, err
	}
	if kind == initSourceHTTP {
		return nil, false, nil
	}
	defer inittelemetry.Start(ctx, inittelemetry.TemplateLoading)()

	if err := checkNotDirectory(templatePointer); err != nil {
		return nil, false, err
	}
	//nolint:gosec // the path is an explicit user-provided init source
	content, err := os.ReadFile(templatePointer)
	if err != nil {
		return nil, false, exterrors.Validation(
			exterrors.CodeInvalidManifestPointer,
			fmt.Sprintf(
				"could not read azure.yaml project document from %q: %s",
				safeInitSourceDisplay(templatePointer),
				err,
			),
			"Provide an existing local azure.yaml path.",
		)
	}
	content, err = validateExplicitAzureYamlContent(templatePointer, content)
	if err != nil {
		return nil, false, err
	}
	return content, true, nil
}

func readExplicitManifestContent(
	ctx context.Context,
	templatePointer string,
	httpClient *http.Client,
	readAuthenticated authenticatedManifestReader,
) ([]byte, error) {
	display := safeInitSourceDisplay(templatePointer)
	kind, err := classifyInitSource(templatePointer)
	if err != nil {
		return nil, err
	}
	if kind == initSourceLocal {
		//nolint:gosec // the path is an explicit user-provided init source
		content, err := os.ReadFile(templatePointer)
		if err != nil {
			return nil, exterrors.Validation(
				exterrors.CodeInvalidManifestPointer,
				fmt.Sprintf("could not read azure.yaml project document from %q: %s", display, err),
				"Provide an existing local azure.yaml path.",
			)
		}
		return content, nil
	}

	if content, cached := readCachedTemplateManifest(templatePointer); cached {
		return content, nil
	}

	if content, recognized, err := readPublicGitHubManifest(ctx, templatePointer, httpClient); recognized && err == nil {
		return content, nil
	} else if exterrors.IsCancellation(err) {
		return nil, exterrors.Cancelled("reading the azure.yaml project document was cancelled")
	}

	if readAuthenticated == nil {
		return nil, exterrors.Dependency(
			exterrors.CodeGitHubDownloadFailed,
			fmt.Sprintf("could not download azure.yaml project document from %q", display),
			"Verify the URL and authenticate with `gh auth login` if the repository is private.",
		)
	}
	content, err := readAuthenticated(ctx, templatePointer)
	if err == nil {
		return content, nil
	}
	if exterrors.IsCancellation(err) {
		return nil, exterrors.Cancelled("reading the azure.yaml project document was cancelled")
	}
	if localErr, ok := errors.AsType[*azdext.LocalError](err); ok {
		return nil, localErr
	}
	return nil, exterrors.Dependency(
		exterrors.CodeGitHubDownloadFailed,
		fmt.Sprintf(
			"could not download azure.yaml project document from %q: %s",
			display,
			safeInitSourceError(err, templatePointer),
		),
		"Verify the URL, repository access, and GitHub CLI authentication with `gh auth status`.",
	)
}

func readPublicGitHubManifest(
	ctx context.Context,
	templatePointer string,
	httpClient *http.Client,
) ([]byte, bool, error) {
	urlInfo := parseGitHubUrlNaive(templatePointer)
	if urlInfo == nil {
		return nil, false, nil
	}
	if httpClient == nil {
		return nil, true, errors.New("HTTP client is unavailable")
	}

	contentsURL := fmt.Sprintf("https://api.github.com/repos/%s/contents/%s", urlInfo.RepoSlug, urlInfo.FilePath)
	if urlInfo.Branch != "" {
		contentsURL += "?ref=" + url.QueryEscape(urlInfo.Branch)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, contentsURL, nil)
	if err != nil {
		return nil, true, err
	}
	req.Header.Set("Accept", "application/vnd.github.v3.raw")

	//nolint:gosec // URL is constrained to the GitHub contents API
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, true, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, true, fmt.Errorf("GitHub returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	return body, true, err
}

func readAuthenticatedManifestContent(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	templatePointer string,
) ([]byte, error) {
	if azdClient == nil {
		return nil, exterrors.Dependency(
			exterrors.CodeGitHubDownloadFailed,
			"authenticated GitHub download is unavailable",
			"Run this command through azd and authenticate with `gh auth login`.",
		)
	}
	urlInfo, err := parseGitHubUrlForAdopt(ctx, azdClient, templatePointer)
	if err != nil {
		return nil, err
	}
	commandRunner := exec.NewCommandRunner(&exec.RunnerOptions{
		Stdout: io.Discard,
		Stderr: io.Discard,
	})
	console := input.NewConsole(
		false,
		true,
		input.Writers{Output: io.Discard},
		input.ConsoleHandles{Stderr: io.Discard, Stdin: os.Stdin, Stdout: io.Discard},
		nil,
		nil,
	)
	ghCli := github.NewGitHubCli(console, commandRunner)
	if err := ghCli.EnsureInstalled(ctx); err != nil {
		if exterrors.IsCancellation(err) {
			return nil, err
		}
		return nil, exterrors.Dependency(
			exterrors.CodeGitHubDownloadFailed,
			"GitHub CLI is required to read a private azure.yaml",
			"Install GitHub CLI from https://cli.github.com and run `gh auth login`.",
		)
	}

	apiPath := fmt.Sprintf("/repos/%s/contents/%s", urlInfo.RepoSlug, urlInfo.FilePath)
	if urlInfo.Branch != "" {
		apiPath += "?ref=" + url.QueryEscape(urlInfo.Branch)
	}
	content, err := downloadGithubManifest(ctx, urlInfo, apiPath, ghCli)
	if err != nil {
		if exterrors.IsCancellation(err) {
			return nil, err
		}
		return nil, exterrors.Dependency(
			exterrors.CodeGitHubDownloadFailed,
			fmt.Sprintf(
				"GitHub could not download the requested azure.yaml: %s",
				safeInitSourceError(err, templatePointer),
			),
			"Verify repository access and GitHub CLI authentication with `gh auth status`.",
		)
	}
	return []byte(content), nil
}

func validateStagedAzureYaml(stagingDir, templatePointer string) error {
	manifestPath := filepath.Join(stagingDir, "azure.yaml")
	//nolint:gosec // stagingDir is created or selected by the init flow
	content, err := os.ReadFile(manifestPath)
	if err != nil {
		return fmt.Errorf("reading staged azure.yaml: %w", err)
	}

	info, err := inspectAzureYaml(content, stagingDir)
	if err != nil {
		return err
	}
	if !info.hasServices || (!info.hasAgentService && !info.hasUnresolvedRefs) {
		return missingAgentServiceError(templatePointer)
	}

	var document struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(content, &document); err != nil {
		return fmt.Errorf("parsing staged azure.yaml: %w", err)
	}
	hasResolvedAgentService := false
	for name, service := range document.Services {
		inlineHost, _ := service["host"].(string)
		resolvedService := service
		if hasAzureYamlFileRef(service) {
			resolvedService, err = foundry.ResolveFileRefs(service, stagingDir)
			if err != nil {
				return fmt.Errorf("resolving $ref includes for service %q: %w", name, err)
			}
		}

		if strings.TrimSpace(inlineHost) != AiAgentHost {
			continue
		}
		hasResolvedAgentService = true
		if config, hasConfig := resolvedService["config"]; hasConfig && config != nil {
			configMap, ok := config.(map[string]any)
			if !ok {
				return exterrors.Validation(
					exterrors.CodeInvalidAgentManifest,
					fmt.Sprintf("agent service %q has a malformed nested config value", name),
					"Remove config or replace it with direct azure.ai.agent service properties.",
				)
			}
			if len(configMap) > 0 {
				return exterrors.Validation(
					exterrors.CodeInvalidAgentManifest,
					fmt.Sprintf("agent service %q uses the unsupported nested config block", name),
					"Move the direct agent definition to the azure.ai.agent service properties.",
				)
			}
		}

		// Let the runtime-compatible resolver validate agent services so
		// implicit disk definitions cannot pass staging validation.
		props, err := structpb.NewStruct(service)
		if err != nil {
			return fmt.Errorf("encoding agent service %q: %w", name, err)
		}
		svc := &azdext.ServiceConfig{
			Name:                 name,
			Host:                 inlineHost,
			AdditionalProperties: props,
		}
		probe, err := probeAgentDefinitionForInit(svc, stagingDir)
		if err != nil {
			return fmt.Errorf("validating agent service %q: %w", name, err)
		}
		if !probe.found {
			return exterrors.Validation(
				exterrors.CodeInvalidAgentManifest,
				fmt.Sprintf("agent service %q does not contain a direct or root-$ref definition", name),
				"Put the agent definition directly on the azure.ai.agent service or use a root $ref.",
			)
		}
	}
	if !hasResolvedAgentService {
		return missingAgentServiceError(templatePointer)
	}

	_, err = findAzureYamlEnvironmentReferences(content, stagingDir)
	return err
}

// foundryProjectName returns the top-level `name:` of a unified azure.yaml, used
// to derive the project folder name. Returns "" when the name is absent or the
// content cannot be parsed.
func foundryProjectName(content []byte) string {
	var top map[string]any
	if err := yaml.Unmarshal(content, &top); err != nil {
		return ""
	}
	if name, ok := top["name"].(string); ok {
		return strings.TrimSpace(name)
	}
	return ""
}

type adoptedAgentNameResolver func(context.Context, string) (string, error)

func adoptedAgentNameConflictSuggestion() string {
	return "To create a separate agent, re-run init with --agent-name <unique-name> for single-agent samples, " +
		"or update each agent service's `name` in the adopted azure.yaml.\n"
}

// confirmAdoptedAgentNameConflicts checks every agent definition embedded in an
// adopted azure.yaml against the selected existing Foundry project. The shared
// resolver warns and asks for confirmation before reusing a name, or prompts
// for a replacement name and returns it.
func confirmAdoptedAgentNameConflicts(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	environment *azdext.Environment,
	credential azcore.TokenCredential,
	noPrompt bool,
) error {
	return updateAdoptedAgentNames(ctx, azdClient, func(ctx context.Context, agentName string) (string, error) {
		return resolveExistingAgentNameConflict(
			ctx,
			azdClient,
			environment,
			credential,
			noPrompt,
			agentName,
			withNoPromptAgentNameConflictSuggestion(adoptedAgentNameConflictSuggestion()),
		)
	})
}

// updateAdoptedAgentNames resolves name conflicts for adopted agent services
// and persists any replacement names in azure.yaml.
func updateAdoptedAgentNames(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	resolveName adoptedAgentNameResolver,
) error {
	resp, err := azdClient.Project().Get(ctx, &azdext.EmptyRequest{})
	if err != nil {
		return fmt.Errorf("reading adopted project for agent name conflicts: %w", err)
	}

	services := resp.GetProject().GetServices()
	serviceNames := make([]string, 0, len(services))
	for serviceName, svc := range services {
		if svc.GetHost() == AiAgentHost {
			serviceNames = append(serviceNames, serviceName)
		}
	}
	slices.Sort(serviceNames)

	for _, serviceName := range serviceNames {
		agentName, configPath, err := adoptedAgentNameConfig(
			services[serviceName],
			resp.GetProject().GetPath(),
		)
		if err != nil {
			if localErr, ok := errors.AsType[*azdext.LocalError](err); ok {
				return localErr
			}
			return fmt.Errorf(
				"resolving adopted agent name for service %q: %w",
				serviceName,
				err,
			)
		}
		if agentName == "" {
			continue
		}

		resolvedName, err := resolveName(ctx, agentName)
		if err != nil {
			return err
		}
		if resolvedName == agentName {
			continue
		}

		value, err := structpb.NewValue(resolvedName)
		if err != nil {
			return fmt.Errorf("encoding replacement name for agent service %q: %w", serviceName, err)
		}
		if _, err := azdClient.Project().SetServiceConfigValue(ctx, &azdext.SetServiceConfigValueRequest{
			ServiceName: serviceName,
			Path:        configPath,
			Value:       value,
		}); err != nil {
			return fmt.Errorf("updating agent name in azure.yaml for service %q: %w", serviceName, err)
		}
	}

	return nil
}

func applyAdoptedAgentNameOverride(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	agentName string,
) error {
	agentName, err := validateInitAgentName(agentName)
	if err != nil {
		return err
	}

	resp, err := azdClient.Project().Get(ctx, &azdext.EmptyRequest{})
	if err != nil {
		return fmt.Errorf("reading adopted project for agent name override: %w", err)
	}

	var serviceName string
	var configPath string
	for name, svc := range resp.GetProject().GetServices() {
		if svc.GetHost() != AiAgentHost {
			continue
		}
		if serviceName != "" {
			return exterrors.Validation(
				exterrors.CodeConflictingArguments,
				"--agent-name cannot be applied to an adopted azure.yaml with multiple agent services",
				"update each agent service's `name` in azure.yaml after init, or use a sample with a single agent service",
			)
		}
		serviceName = name
		configPath = "name"
	}
	if serviceName == "" {
		return exterrors.Validation(
			exterrors.CodeConflictingArguments,
			"--agent-name could not be applied because the adopted azure.yaml has no agent service",
			"update the agent service's `name` in azure.yaml after init, or use a sample with an agent service",
		)
	}

	value, err := structpb.NewValue(agentName)
	if err != nil {
		return fmt.Errorf("encoding agent name override for agent service %q: %w", serviceName, err)
	}
	if _, err := azdClient.Project().SetServiceConfigValue(ctx, &azdext.SetServiceConfigValueRequest{
		ServiceName: serviceName,
		Path:        configPath,
		Value:       value,
	}); err != nil {
		return fmt.Errorf("updating agent name in adopted azure.yaml for service %q: %w", serviceName, err)
	}

	return nil
}

// adoptedAgentNameConfig returns the Foundry agent name and the service-level
// path where a replacement must be written. Root $refs are resolved only to
// read the effective name; replacements remain service-level overrides so the
// referenced definition is not mutated.
func adoptedAgentNameConfig(
	svc *azdext.ServiceConfig,
	projectRoot string,
) (string, string, error) {
	if svc == nil {
		return "", "", nil
	}

	properties := svc.GetAdditionalProperties()
	if properties == nil {
		return "", "", nil
	}

	values := properties.AsMap()
	if _, hasRef := values["$ref"]; hasRef {
		resolved, err := foundry.ResolveFileRefs(values, projectRoot)
		if err != nil {
			return "", "", err
		}
		values = resolved
	}

	kind, _ := values["kind"].(string)
	if strings.TrimSpace(kind) == "" {
		return "", "", nil
	}

	name, _ := values["name"].(string)
	return strings.TrimSpace(name), "name", nil
}

type adoptedProjectPreflight struct {
	replacedDeployment string
	subscription       *azdext.AzureScope
}

// runInitFromAzureYaml adopts a sample's unified Foundry `azure.yaml` as the
// project-root manifest (#8798). The sample's `azure.yaml` and referenced files are placed at
// the project root via azd-core's native template adoption; the services it
// already declares (project, connections, toolboxes, agents) are not
// re-derived. `content` is the already-fetched azure.yaml used to derive the
// project folder name.
// A supplied stagingDir avoids downloading the sample again.
func runInitFromAzureYaml(
	ctx context.Context,
	flags *initFlags,
	azdClient *azdext.AzdClient,
	httpClient *http.Client,
	content []byte,
	stagingDir string,
	noticeWriter io.Writer,
) error {
	if err := validateInitModelSelectors(flags, true); err != nil {
		return err
	}
	projectName := foundryProjectName(content)
	recordInitProjectContent(ctx, content)
	agentNameOverride, err := adoptedAgentNameOverride(flags)
	if err != nil {
		return err
	}
	if agentNameOverride != "" {
		projectName = agentNameOverride
	}

	targetDir, folderDisplay := adoptTargetDir(flags, projectName)

	// Adoption is a fresh-project operation: it lays down the project-root
	// azure.yaml. When the target already contains an azd project manifest we
	// cannot adopt over it; merging the sample's services into an existing
	// azure.yaml is tracked separately (#8884).
	if projectManifestExists(targetDir) {
		return exterrors.Validation(
			exterrors.CodeConflictingArguments,
			fmt.Sprintf("a project azure.yaml already exists in %q, so the sample's "+
				"azure.yaml project document cannot be adopted there", targetDir),
			"run this command in an empty directory (or pass a new target directory) to "+
				"adopt the sample, or add the agent service directly to this project's azure.yaml",
		)
	}
	// Stage the sample as a local template directory (azure.yaml at its root
	// alongside referenced files) that azd-core can adopt with `azd init -t`.
	if stagingDir == "" {
		var cleanup func()
		stagingDir, cleanup, err = stageAzureYamlTemplate(ctx, flags, azdClient, httpClient)
		if err != nil {
			return err
		}
		defer cleanup()
	}

	if err := validateStagedAzureYaml(stagingDir, flags.templatePointer); err != nil {
		return err
	}
	if err := requireStagedPreviewFeatures(stagingDir, noticeWriter); err != nil {
		return err
	}
	//nolint:gosec // trusted staging directory
	stagedContent, err := os.ReadFile(filepath.Join(stagingDir, "azure.yaml"))
	if err != nil {
		return fmt.Errorf("reading staged azure.yaml: %w", err)
	}
	flags.acrTemplateTarget = true
	if err := validateInitACRManifest(ctx, azdClient, stagedContent, stagingDir, flags, targetDir); err != nil {
		return err
	}
	if err := validateInitACRProjectContent(ctx, azdClient, flags, stagedContent, stagingDir, targetDir); err != nil {
		return err
	}
	stagedInfo, err := inspectAzureYaml(stagedContent, stagingDir)
	if err != nil {
		return err
	}
	promptOnly := stagedInfo.promptOnly()
	recordInitProjectContent(ctx, stagedContent)
	if agentNameOverride != "" {
		// Validate against the fully staged template so services whose host lives
		// inside a local $ref are counted the same way azd-core will load them.
		if err := validateAdoptedAgentNameOverride(stagedContent, stagingDir); err != nil {
			return err
		}
	}

	replacedDeployment, err := preflightAdoptedDeploymentReplacement(ctx, azdClient, stagingDir, flags)
	if err != nil {
		return err
	}
	subscription, err := planInitACRSubscription(ctx, azdClient, flags, targetDir)
	if err != nil {
		return err
	}
	if err := ensureInitACRProjectsCapability(ctx, flags, azdClient); err != nil {
		return err
	}
	fmt.Println(output.WithGrayFormat("Adopting the sample's azure.yaml as your project manifest..."))

	envName := deriveEnvName(flags, targetDir)
	endScaffolding := inittelemetry.Start(ctx, inittelemetry.ProjectScaffolding)
	err = scaffoldProject(ctx, azdClient, targetDir, stagingDir, envName)
	endScaffolding()
	if err != nil {
		return err
	}

	return finalizeAdoptedProject(
		ctx,
		flags,
		azdClient,
		envName,
		folderDisplay,
		promptOnly,
		agentNameOverride,
		TemplateTypeAzureYaml,
		adoptedProjectPreflight{replacedDeployment: replacedDeployment, subscription: subscription},
	)
}

func runInitFromAzdTemplate(
	ctx context.Context,
	flags *initFlags,
	azdClient *azdext.AzdClient,
	httpClient *http.Client,
	selectedTemplate *AgentTemplate,
	noticeWriter io.Writer,
) error {
	if err := validateInitModelSelectors(flags, true); err != nil {
		return err
	}
	targetDir := strings.TrimSpace(flags.src)
	if targetDir == "" {
		targetDir = folderNameStrippingParenSuffix(selectedTemplate.Title)
	}
	if targetDir == "" {
		targetDir = "."
	}
	if projectManifestExists(targetDir) {
		return exterrors.Validation(
			exterrors.CodeConflictingArguments,
			fmt.Sprintf("a project azure.yaml already exists in %q", targetDir),
			"Choose an empty target directory for the repository template.",
		)
	}

	folderDisplay := folderDisplayForSubdir(targetDir)
	envName := deriveEnvName(flags, targetDir)
	plan, err := scaffoldAzdTemplateProject(
		ctx,
		azdClient,
		httpClient,
		targetDir,
		selectedTemplate.Source,
		envName,
		flags,
		noticeWriter,
	)
	if err != nil {
		return err
	}
	if err := validateStagedAzureYaml(".", selectedTemplate.Source); err != nil {
		return err
	}
	content, err := os.ReadFile("azure.yaml")
	if err != nil {
		return fmt.Errorf("reading scaffolded azure.yaml: %w", err)
	}
	info, err := inspectAzureYaml(content, ".")
	if err != nil {
		return err
	}
	recordInitProjectContent(ctx, content)

	agentNameOverride, err := adoptedAgentNameOverride(flags)
	if err != nil {
		return err
	}
	if agentNameOverride != "" {
		if err := validateAdoptedAgentNameOverride(content, "."); err != nil {
			return err
		}
	}

	return finalizeAdoptedProject(
		ctx,
		flags,
		azdClient,
		envName,
		folderDisplay,
		info.promptOnly(),
		agentNameOverride,
		TemplateTypeAzd,
		plan,
	)
}

func scaffoldAzdTemplateProject(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	httpClient *http.Client,
	targetDir string,
	templateSource string,
	envName string,
	flags *initFlags,
	noticeWriter io.Writer,
) (adoptedProjectPreflight, error) {
	plan, err := preflightAzdTemplate(ctx, azdClient, httpClient, templateSource, flags, targetDir, noticeWriter)
	if err != nil {
		return adoptedProjectPreflight{}, err
	}
	defer inittelemetry.Start(ctx, inittelemetry.ProjectScaffolding)()
	if err := scaffoldProject(ctx, azdClient, targetDir, templateSource, envName); err != nil {
		return adoptedProjectPreflight{}, err
	}
	return plan, nil
}

type azdTemplateRepositoryParser func(context.Context, string) (*GitHubUrlInfo, error)
type azdTemplateRepositoryDownloader func(context.Context, *GitHubUrlInfo, string) error

func preflightAzdTemplate(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	httpClient *http.Client,
	templateSource string,
	flags *initFlags,
	targetDir string,
	noticeWriter io.Writer,
) (adoptedProjectPreflight, error) {
	flags.acrTemplateTarget = true
	stagingDir, cleanup, err := stageAzdTemplateRepository(
		ctx,
		templateSource,
		func(ctx context.Context, source string) (*GitHubUrlInfo, error) {
			return parseGitHubRepositorySource(ctx, azdClient, source)
		},
		func(ctx context.Context, source *GitHubUrlInfo, stagingDir string) error {
			return downloadAzdTemplateRepository(ctx, httpClient, source, stagingDir)
		},
	)
	if err != nil {
		return adoptedProjectPreflight{}, err
	}
	defer cleanup()

	if err := validateStagedAzureYaml(stagingDir, safeInitSourceDisplay(templateSource)); err != nil {
		return adoptedProjectPreflight{}, err
	}
	if err := requireStagedPreviewFeatures(stagingDir, noticeWriter); err != nil {
		return adoptedProjectPreflight{}, err
	}
	//nolint:gosec // trusted staging directory
	content, err := os.ReadFile(filepath.Join(stagingDir, "azure.yaml"))
	if err != nil {
		return adoptedProjectPreflight{}, fmt.Errorf("read template registry configuration: %w", err)
	}
	if err := validateInitACRManifest(ctx, azdClient, content, stagingDir, flags, targetDir); err != nil {
		return adoptedProjectPreflight{}, err
	}
	if err := validateInitACRProjectContent(ctx, azdClient, flags, content, stagingDir, targetDir); err != nil {
		return adoptedProjectPreflight{}, err
	}
	replaced, err := preflightAdoptedDeploymentReplacement(ctx, azdClient, stagingDir, flags)
	if err != nil {
		return adoptedProjectPreflight{}, err
	}
	subscription, err := planInitACRSubscription(ctx, azdClient, flags, targetDir)
	if err != nil {
		return adoptedProjectPreflight{}, err
	}
	if err := ensureInitACRProjectsCapability(ctx, flags, azdClient); err != nil {
		return adoptedProjectPreflight{}, err
	}
	return adoptedProjectPreflight{replacedDeployment: replaced, subscription: subscription}, nil
}

func stageAzdTemplateRepository(
	ctx context.Context,
	templateSource string,
	parseSource azdTemplateRepositoryParser,
	downloadSource azdTemplateRepositoryDownloader,
) (string, func(), error) {
	defer inittelemetry.Start(ctx, inittelemetry.TemplateStaging)()

	noop := func() {}
	if !strings.Contains(templateSource, "://") {
		info, statErr := os.Stat(templateSource)
		if statErr == nil {
			if !info.IsDir() {
				return "", noop, exterrors.Validation(
					exterrors.CodeInvalidManifestPointer,
					fmt.Sprintf("full repository template source %q is not a directory", templateSource),
					"Provide a local template directory or a supported GitHub repository source.",
				)
			}
			return templateSource, noop, nil
		}
		if !errors.Is(statErr, fs.ErrNotExist) {
			return "", noop, fmt.Errorf("inspecting repository template source: %w", statErr)
		}
	}
	if parseSource == nil || downloadSource == nil {
		return "", noop, exterrors.Validation(
			exterrors.CodeInvalidManifestPointer,
			fmt.Sprintf("unsupported full repository template source %q", safeInitSourceDisplay(templateSource)),
			"Provide a local template directory or a supported GitHub repository source.",
		)
	}

	source, err := parseSource(ctx, templateSource)
	if err != nil {
		return "", noop, err
	}
	if source == nil || strings.TrimSpace(source.RepoSlug) == "" {
		return "", noop, exterrors.Validation(
			exterrors.CodeInvalidManifestPointer,
			fmt.Sprintf("unsupported full repository template source %q", safeInitSourceDisplay(templateSource)),
			"Provide a local template directory or a supported GitHub repository source.",
		)
	}
	if base := strings.ToLower(filepath.Base(source.FilePath)); base == "azure.yaml" || base == "azure.yml" {
		return "", noop, exterrors.Validation(
			exterrors.CodeInvalidManifestPointer,
			fmt.Sprintf("%q points to a file, not a full repository template", safeInitSourceDisplay(templateSource)),
			"Use -t for an azure.yaml project document, or choose a full repository template source.",
		)
	}

	stagingDir, err := os.MkdirTemp("", "azd-agent-template-preflight-*")
	if err != nil {
		return "", noop, fmt.Errorf("creating repository template staging directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(stagingDir) }
	if err := downloadSource(ctx, source, stagingDir); err != nil {
		cleanup()
		return "", noop, err
	}
	return stagingDir, cleanup, nil
}

func parseGitHubRepositorySource(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	templateSource string,
) (*GitHubUrlInfo, error) {
	if azdClient == nil {
		return nil, exterrors.Dependency(
			exterrors.CodeGitHubDownloadFailed,
			"GitHub repository parsing is unavailable",
			"Run this command through azd and retry.",
		)
	}
	source, err := azdClient.Project().ParseGitHubUrl(ctx, &azdext.ParseGitHubUrlRequest{
		Url: templateSource,
	})
	if err != nil {
		if exterrors.IsCancellation(err) {
			return nil, exterrors.Cancelled("repository template parsing was cancelled")
		}
		return nil, exterrors.Validation(
			exterrors.CodeInvalidManifestPointer,
			fmt.Sprintf(
				"could not parse repository template source %q: %s",
				safeInitSourceDisplay(templateSource),
				safeInitSourceError(err, templateSource),
			),
			"Provide a local template directory or a supported GitHub repository source.",
		)
	}
	return &GitHubUrlInfo{
		RepoSlug: source.RepoSlug,
		Branch:   source.Branch,
		FilePath: strings.Trim(source.FilePath, "/"),
		Hostname: source.Hostname,
	}, nil
}

func downloadAzdTemplateRepository(
	ctx context.Context,
	httpClient *http.Client,
	source *GitHubUrlInfo,
	stagingDir string,
) error {
	dirPath := strings.Trim(source.FilePath, "/")
	if strings.EqualFold(source.Hostname, "github.com") && httpClient != nil {
		err := downloadDirectoryContentsWithoutGhCli(
			ctx,
			source.RepoSlug,
			dirPath,
			dirPath,
			source.Branch,
			stagingDir,
			httpClient,
		)
		if err == nil {
			return nil
		}
		if exterrors.IsCancellation(err) || errors.Is(err, context.Canceled) {
			return exterrors.Cancelled("repository template download was cancelled")
		}
		if err := clearStagingDirectory(stagingDir); err != nil {
			return err
		}
	}

	ghCli, err := newInstalledGitHubContentAPI()
	if err != nil {
		return exterrors.Dependency(
			exterrors.CodeGitHubDownloadFailed,
			fmt.Sprintf("an installed GitHub CLI is required to stage the repository template: %s", err),
			"Install GitHub CLI from https://cli.github.com and run `gh auth login`.",
		)
	}
	console := input.NewConsole(
		false,
		true,
		input.Writers{Output: io.Discard},
		input.ConsoleHandles{Stderr: io.Discard, Stdin: os.Stdin, Stdout: io.Discard},
		nil,
		nil,
	)
	if err := downloadDirectoryContents(
		ctx,
		source.Hostname,
		source.RepoSlug,
		dirPath,
		dirPath,
		source.Branch,
		stagingDir,
		ghCli,
		console,
	); err != nil {
		if exterrors.IsCancellation(err) {
			return exterrors.Cancelled("repository template download was cancelled")
		}
		return exterrors.Dependency(
			exterrors.CodeGitHubDownloadFailed,
			fmt.Sprintf("could not download repository template: %s", err),
			"Verify repository access and GitHub CLI authentication with `gh auth status`.",
		)
	}
	return nil
}

type installedGitHubContentAPI struct {
	path string
}

func newInstalledGitHubContentAPI() (*installedGitHubContentAPI, error) {
	if override := strings.TrimSpace(os.Getenv("AZD_GH_TOOL_PATH")); override != "" {
		//nolint:gosec // the explicit tool override is an established user-controlled executable path
		if info, err := os.Stat(override); err == nil && !info.IsDir() {
			return &installedGitHubContentAPI{path: override}, nil
		}
	}

	executable := "gh"
	if runtime.GOOS == "windows" {
		executable += ".exe"
	}
	if configDir, err := config.GetUserConfigDir(); err == nil {
		bundled := filepath.Join(configDir, "bin", executable)
		if info, statErr := os.Stat(bundled); statErr == nil && !info.IsDir() {
			return &installedGitHubContentAPI{path: bundled}, nil
		}
	}
	if path, err := osExec.LookPath("gh"); err == nil {
		return &installedGitHubContentAPI{path: path}, nil
	}
	return nil, errors.New("gh executable was not found")
}

func (c *installedGitHubContentAPI) ApiCall(
	ctx context.Context,
	hostname string,
	apiPath string,
	options github.ApiCallOptions,
) (string, error) {
	args := []string{"api", "--hostname", hostname, apiPath}
	for _, header := range options.Headers {
		args = append(args, "-H", header)
	}
	command := osExec.CommandContext(ctx, c.path, args...)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return "", context.Canceled
		}
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			return "", fmt.Errorf("gh api failed: %w", err)
		}
		return "", fmt.Errorf("gh api failed: %w: %s", err, message)
	}
	return stdout.String(), nil
}

func finalizeAdoptedProject(
	ctx context.Context,
	flags *initFlags,
	azdClient *azdext.AzdClient,
	envName string,
	folderDisplay string,
	promptOnly bool,
	agentNameOverride string,
	templateType string,
	plan adoptedProjectPreflight,
) error {
	if err := validateInitModelSelectors(flags, true); err != nil {
		return err
	}
	replacedDeployment := plan.replacedDeployment
	env := getExistingEnvironment(ctx, envName, azdClient)
	if env == nil {
		var err error
		env, err = createNewEnvironment(ctx, azdClient, envName)
		if err != nil {
			return err
		}
	}
	azureContext, err := loadAzureContext(ctx, azdClient, env.Name)
	if err != nil {
		return err
	}
	if plan.subscription != nil {
		azureContext.Scope.SubscriptionId = plan.subscription.SubscriptionId
		azureContext.Scope.TenantId = plan.subscription.TenantId
	}
	if err := validateInitACRSubscription(initACRResourceID(flags), azureContext.Scope.SubscriptionId); err != nil {
		return err
	}
	// Defensive: the sample should already declare `infra.provider:
	// microsoft.foundry`, but stamp it if missing so provisioning stays
	// bicep-less by default.
	if shouldEnsureFoundryProvider(templateType) {
		if err := ensureFoundryProviderDeclared(ctx, azdClient); err != nil {
			return err
		}
	}

	if agentNameOverride != "" {
		if err := applyAdoptedAgentNameOverride(ctx, azdClient, agentNameOverride); err != nil {
			return err
		}
	}

	// Apply deploy-mode configuration to the adopted agent
	// service(s) before configuring the Foundry project. Whether an
	// Azure Container Registry must be wired (skipACR) depends on the
	// resolved deploy mode: a container agent on an existing project
	// needs AZURE_CONTAINER_REGISTRY_ENDPOINT set here, while a code
	// agent (or a user-supplied --image) does not.
	projectNeedsACR := false
	var configuredSourceContainers []string
	if !promptOnly {
		projectNeedsACR, configuredSourceContainers, err = applyDeployModeToAdoptedProjectWithSources(
			ctx, flags, azdClient,
		)
		if err != nil {
			return err
		}
	}

	// Only source-container deploys require an ACR. Code deploy and pre-built
	// images skip it.
	skipACR := !projectNeedsACR
	// Hosted-region filtering is independent from ACR setup. Prompt agents are
	// managed by Foundry and must not inherit hosted-agent region constraints.
	filterHostedRegions := true
	projectRoot := resolveProjectPath(ctx, azdClient)
	manifestContent, err := os.ReadFile(filepath.Join(projectRoot, "azure.yaml"))
	if err != nil {
		return fmt.Errorf("reading adopted agent definitions: %w", err)
	}
	manifestInfo, err := inspectAzureYaml(manifestContent, projectRoot)
	if err != nil {
		return err
	}
	ctx = withHarnessRegionPolicy(ctx, manifestInfo.promptHarness)
	allowedLocations, err := promptHarnessRegionsForInit(ctx, manifestInfo.promptHarness)
	if err != nil {
		return err
	}
	environmentValues, err := getAgentEnvironmentValues(ctx, azdClient, env.Name)
	if err != nil {
		return fmt.Errorf("reading environment values: %w", err)
	}
	preserveDeferredProjectState, err := projectServiceHasEndpoint(
		ctx,
		azdClient,
		projectRoot,
		environmentValues,
	)
	if err != nil {
		return err
	}
	deferredAzureContext := shouldDeferAdoptedModelAuthoring(
		flags, azureContext,
	)

	result, err := configureFoundryProject(
		ctx, azdClient, azureContext, env.Name,
		flags.projectResourceId, flags.acrConnection, flags.noPrompt,
		skipACR,
		filterHostedRegions && !promptOnly,
		preserveDeferredProjectState,
		allowedLocations,
		initACRResourceID(flags),
	)
	if err != nil {
		if exterrors.IsCancellation(err) {
			return exterrors.Cancelled("initialization was cancelled")
		}
		return err
	}
	if deferredAzureContext && strings.TrimSpace(flags.model) != "" {
		fmt.Printf("%s", output.WithWarningFormat(
			"Model configuration was deferred because Azure environment values are missing.\n",
		))
		fmt.Println(output.WithGrayFormat(
			"Set the missing values, then re-run init to author the model deployment.",
		))
	}
	if err := validateAdoptedModelDeploymentTarget(
		flags,
		result.FoundryProject,
	); err != nil {
		return err
	}
	projectRoot, err = os.Getwd()
	if err != nil {
		return fmt.Errorf(
			"resolving the adopted project directory: %w",
			err,
		)
	}

	// When an existing project was selected, record its endpoint in the azd
	// environment, then let the projects extension reconcile the project
	// service. Agents preserve that service but do not author its shape.
	if result.FoundryProject != nil {
		if err := recordFoundryProjectEnv(
			ctx,
			azdClient,
			env.Name,
			result.FoundryProject,
		); err != nil {
			return err
		}
		if err := authorSelectedFoundryProject(
			ctx,
			azdClient,
			env.Name,
			result.FoundryProject,
			projectRoot,
			projectAuthoringExisting,
			adoptedProjectAddNoPrompt(flags),
			initACRResourceID(flags),
		); err != nil {
			return err
		}
		if err := finalizeAdoptedSourceContainerNetwork(
			ctx,
			azdClient,
			configuredSourceContainers,
			result.FoundryProject.NetworkInjected,
		); err != nil {
			return err
		}
		projectResponse, err := azdClient.Project().Get(ctx, &azdext.EmptyRequest{})
		if err != nil {
			return fmt.Errorf("reading adopted project registry connections: %w", err)
		}
		externalConnections, err := adoptedExternalRegistryConnections(
			projectResponse.GetProject(), flags.registryConnection,
		)
		if err != nil {
			return err
		}
		for _, connectionRef := range externalConnections {
			if err := verifyRegistryConnectionOnProject(
				ctx,
				result.Credential,
				*result.FoundryProject,
				connectionRef,
			); err != nil {
				return err
			}
		}
		if err := confirmAdoptedAgentNameConflicts(
			ctx,
			azdClient,
			env,
			result.Credential,
			flags.noPrompt,
		); err != nil {
			return err
		}
	}
	if result.FoundryProject == nil {
		if err := authorSelectedFoundryProject(
			ctx,
			azdClient,
			env.Name,
			nil,
			projectRoot,
			result.AuthoringMode,
			flags.noPrompt,
			initACRResourceID(flags),
		); err != nil {
			return err
		}
	}
	if err := wireAdoptedProjectDependency(ctx, azdClient); err != nil {
		return err
	}

	// The projects extension owns project deployments. When the user
	// names a model, delegate its authoring. Existing deployment lookup
	// remains limited to --model-deployment.
	if !deferredAzureContext {
		if err := configureAdoptedModel(
			ctx,
			azdClient,
			projectRoot,
			flags,
		); err != nil {
			return err
		}
	}
	if result.FoundryProject != nil && result.Credential != nil {
		if err := configureAdoptedExistingDeployment(
			ctx,
			azdClient,
			env.Name,
			result.Credential,
			result.FoundryProject,
			flags,
			replacedDeployment,
		); err != nil {
			if exterrors.IsCancellation(err) {
				return exterrors.Cancelled("initialization was cancelled")
			}
			return err
		}
	}

	// scaffoldProject changes the extension process into the adopted project root.
	if err := configureAzureYamlEnvironmentVariables(
		ctx,
		azdClient,
		env.Name,
		".",
		flags.noPrompt,
	); err != nil {
		return err
	}

	if err := syncAdoptedPendingModelDeploymentSignal(
		ctx,
		azdClient,
		env.Name,
		flags,
		deferredAzureContext,
	); err != nil {
		log.Printf(
			"warning: failed to update model_deployment provision signal: %v",
			err,
		)
	}

	fmt.Printf(
		"\nAdopted the sample's azure.yaml as the project manifest at %s.\n",
		output.WithHighLightFormat("azure.yaml"),
	)

	warnInitAdoptedServicesPolicyIfBlocked(
		ctx,
		azdClient,
		result.Credential,
		env,
		result.FoundryProject,
		projectRoot,
	)

	printAdoptionNextSteps(ctx, azdClient, folderDisplay, promptOnly)
	return nil
}

func shouldEnsureFoundryProvider(templateType string) bool {
	return templateType == TemplateTypeAzureYaml
}

func wireAdoptedProjectDependency(
	ctx context.Context,
	azdClient *azdext.AzdClient,
) error {
	projectServiceName, err := resolveProjectServiceKey(ctx, azdClient)
	if err != nil {
		return err
	}
	response, err := azdClient.Project().Get(ctx, &azdext.EmptyRequest{})
	if err != nil {
		return fmt.Errorf("reading adopted agent services: %w", err)
	}
	if response.GetProject() == nil {
		return missingServiceDependencyError(projectServiceName, AiProjectHost)
	}
	services := response.GetProject().GetServices()
	for _, name := range slices.Sorted(maps.Keys(services)) {
		if services[name].GetHost() != AiAgentHost {
			continue
		}
		if _, err := addAgentServiceDependency(
			ctx, azdClient, name, projectServiceName, "project", AiProjectHost,
		); err != nil {
			return err
		}
	}
	return nil
}

// adoptedProjectAddNoPrompt keeps project authoring headless when
// --model-deployment already names the model, so Projects does not prompt
// for template deployments before the override is applied.
func adoptedProjectAddNoPrompt(flags *initFlags) bool {
	return flags.noPrompt || strings.TrimSpace(flags.modelDeployment) != ""
}

func validateInitModelSelectors(flags *initFlags, adopting bool) error {
	suggestion := "pass an existing deployment name with --model-deployment, or use --model to deploy a new model"
	if flags.modelDeploymentExplicit && strings.TrimSpace(flags.modelDeployment) == "" {
		return exterrors.Validation(
			exterrors.CodeInvalidParameter, "--model-deployment was set to an empty value", suggestion,
		)
	}
	if flags.modelExplicit && strings.TrimSpace(flags.model) == "" {
		return exterrors.Validation(
			exterrors.CodeInvalidParameter, "--model was set to an empty value", suggestion,
		)
	}
	if adopting && strings.TrimSpace(flags.modelDeployment) != "" && strings.TrimSpace(flags.model) != "" {
		return exterrors.Validation(
			exterrors.CodeConflictingArguments,
			"--model-deployment and --model cannot be used together",
			"use --model-deployment to reuse an existing deployment, or --model to deploy a new model",
		)
	}
	return nil
}

func validateAdoptedModelDeploymentTarget(
	flags *initFlags,
	projectInfo *FoundryProjectInfo,
) error {
	if strings.TrimSpace(flags.modelDeployment) == "" ||
		projectInfo != nil {
		return nil
	}
	return exterrors.Validation(
		exterrors.CodeConflictingArguments,
		"--model-deployment requires an existing Foundry project",
		"select an existing project or use --model to deploy a new model",
	)
}

func configureAdoptedModel(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	projectRoot string,
	flags *initFlags,
) error {
	if strings.TrimSpace(flags.modelDeployment) != "" {
		return nil
	}
	model := strings.TrimSpace(flags.model)
	if model == "" {
		return nil
	}
	return authorFoundryDeployments(
		ctx,
		azdClient,
		projectRoot,
		[]project.Deployment{
			{Model: project.DeploymentModel{Name: model}},
		},
	)
}

func shouldDeferAdoptedModelAuthoring(
	flags *initFlags,
	azureContext *azdext.AzureContext,
) bool {
	return flags.projectResourceId == "" &&
		shouldDeferInitAzureContext(flags.noPrompt, azureContext)
}

func configureAdoptedExistingDeployment(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	envName string,
	credential azcore.TokenCredential,
	projectInfo *FoundryProjectInfo,
	flags *initFlags,
	replacedDeployment string,
) error {
	requested := strings.TrimSpace(flags.modelDeployment)
	if requested == "" {
		return nil
	}

	deployments, err := listProjectDeployments(
		ctx,
		credential,
		projectInfo.SubscriptionId,
		projectInfo.ResourceGroupName,
		projectInfo.AccountName,
	)
	if err != nil {
		return fmt.Errorf("listing model deployments for Foundry project: %w", err)
	}

	var selected *FoundryDeploymentInfo
	for i := range deployments {
		deployment := &deployments[i]
		if requested != "" &&
			strings.EqualFold(deployment.Name, requested) {
			selected = deployment
			break
		}
	}
	if selected == nil {
		return exterrors.Validation(
			exterrors.CodeModelDeploymentNotFound,
			fmt.Sprintf(
				"model deployment %q not found in Foundry project",
				requested,
			),
			"verify the deployment name or omit --model-deployment",
		)
	}
	return replaceAdoptedTemplateDeployment(
		ctx, azdClient, envName, selected.Name, replacedDeployment,
	)
}

func validateAdoptedAgentNameOverride(content []byte, projectRoot string) error {
	var doc map[string]any
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return fmt.Errorf("parsing adopted azure.yaml for agent name override: %w", err)
	}

	services, ok := doc["services"].(map[string]any)
	if !ok {
		services = map[string]any{}
	}

	agentServices := 0
	for serviceName, svc := range services {
		svcMap, ok := svc.(map[string]any)
		if !ok {
			continue
		}
		if hasAzureYamlFileRef(svcMap) && projectRoot != "" {
			resolved, err := foundry.ResolveFileRefs(svcMap, projectRoot)
			if err != nil {
				return fmt.Errorf("resolving $ref includes for service %q: %w", serviceName, err)
			}
			svcMap = resolved
		}

		host, _ := svcMap["host"].(string)
		if host != AiAgentHost {
			continue
		}
		agentServices++
		if agentServices > 1 {
			return exterrors.Validation(
				exterrors.CodeConflictingArguments,
				"--agent-name cannot be applied to an adopted azure.yaml with multiple agent services",
				"update each agent service's `name` in azure.yaml after init, or use a sample with a single agent service",
			)
		}
	}
	if agentServices == 0 {
		return exterrors.Validation(
			exterrors.CodeConflictingArguments,
			"--agent-name could not be applied because the adopted azure.yaml has no agent service",
			"update the agent service's `name` in azure.yaml after init, or use a sample with an agent service",
		)
	}

	return nil
}

func adoptedAgentNameOverride(flags *initFlags) (string, error) {
	if !flags.agentNameExplicit {
		return "", nil
	}
	agentNameOverride := strings.TrimSpace(flags.agentName)
	if agentNameOverride == "" {
		return "", nil
	}
	validatedName, err := validateInitAgentName(agentNameOverride)
	if err != nil {
		return "", err
	}
	flags.agentName = validatedName
	return validatedName, nil
}

// adoptTargetDir resolves the directory the adopted project is created in and
// the display path for the project folder next-step hint. An explicit --src
// (or positional directory) wins; otherwise a folder named after the
// sample's project name is used, falling back to the current directory when the
// sample has no name.
func adoptTargetDir(flags *initFlags, projectName string) (targetDir string, folderDisplay string) {
	if flags.src != "" {
		return flags.src, folderDisplayForSubdir(flags.src)
	}
	if projectName == "" {
		return ".", ""
	}
	folder := sanitizeAgentName(projectName)
	if folder == "" {
		return ".", ""
	}
	return folder, folderDisplayForSubdir(folder)
}

// folderDisplayForSubdir returns a slash-formatted display path whenever init
// scaffolds outside the user's current directory, excluding equivalent paths to it.
func folderDisplayForSubdir(dir string) string {
	if dir == "" {
		return ""
	}
	if filepath.Clean(dir) == "." {
		return ""
	}
	if dirInfo, err := os.Stat(dir); err == nil {
		if cwdInfo, err := os.Stat("."); err == nil && os.SameFile(dirInfo, cwdInfo) {
			return ""
		}
	}
	return filepath.ToSlash(dir)
}

func projectManifestExists(dir string) bool {
	for _, name := range []string{"azure.yaml", "azure.yml"} {
		if info, err := fs.Stat(os.DirFS(dir), name); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// stageAzureYamlTemplate produces a local directory that azd-core can adopt as a
// template (`azd init -t <dir>`): it contains the sample's azure.yaml at its
// root alongside the sibling files/dirs the project file references.
//
// For a local pointer the pointer's parent directory is used directly when the
// file is already named azure.yaml(.yml); otherwise a temp copy of the
// directory is staged with the project file written as azure.yaml. For a remote
// GitHub pointer the azure.yaml's containing directory is downloaded into a temp
// staging dir. The returned cleanup removes any temp directory created.
func stageAzureYamlTemplate(
	ctx context.Context,
	flags *initFlags,
	azdClient *azdext.AzdClient,
	httpClient *http.Client,
) (string, func(), error) {
	defer inittelemetry.Start(ctx, inittelemetry.TemplateStaging)()

	noop := func() {}
	pointer := flags.templatePointer

	if isLocalFilePath(pointer) {
		dir := filepath.Dir(pointer)
		base := strings.ToLower(filepath.Base(pointer))
		if base == "azure.yaml" {
			return dir, noop, nil
		}

		// The pointer file isn't named azure.yaml: stage a temp copy of the
		// directory and write the manifest as azure.yaml so azd-core adopts it.
		staging, err := os.MkdirTemp("", "azd-foundry-adopt-*")
		if err != nil {
			return "", noop, fmt.Errorf("creating staging dir: %w", err)
		}
		cleanup := func() { _ = os.RemoveAll(staging) }
		// Staging is all-or-nothing: without azure.yaml at the template root,
		// azd-core would generate a default manifest instead of adopting this
		// sample, so every error path removes the partial copy.
		if err := copyDirectory(dir, staging); err != nil {
			cleanup()
			return "", noop, fmt.Errorf("staging sample directory: %w", err)
		}
		//nolint:gosec // manifest path is an explicit user-provided local path
		data, err := os.ReadFile(pointer)
		if err != nil {
			cleanup()
			return "", noop, fmt.Errorf("reading sample azure.yaml: %w", err)
		}
		//nolint:gosec // staging dir is from os.MkdirTemp and the filename is a constant
		if err := os.WriteFile(filepath.Join(staging, "azure.yaml"), data, osutil.PermissionFile); err != nil {
			cleanup()
			return "", noop, fmt.Errorf("writing staged azure.yaml: %w", err)
		}
		if err := os.Remove(filepath.Join(staging, filepath.Base(pointer))); err != nil && !errors.Is(err, fs.ErrNotExist) {
			cleanup()
			return "", noop, fmt.Errorf("removing staged source manifest: %w", err)
		}
		return staging, cleanup, nil
	}

	// Remote GitHub pointer: download the directory containing the azure.yaml.
	staging, err := os.MkdirTemp("", "azd-foundry-adopt-*")
	if err != nil {
		return "", noop, fmt.Errorf("creating staging dir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(staging) }
	if err := stageRemoteAzureYaml(ctx, azdClient, httpClient, pointer, staging); err != nil {
		cleanup()
		return "", noop, err
	}
	return staging, cleanup, nil
}

// ensureStagedAzureYaml normalizes a staged template so azd-core sees
// azure.yaml at the template root. azd-core only adopts azure.yaml; if a sample
// ships azure.yml, copy it to azure.yaml and remove the alias to avoid leaving
// duplicate project manifests in the initialized project.
func ensureStagedAzureYaml(staging string) (bool, error) {
	azureYaml := filepath.Join(staging, "azure.yaml")
	if fileExists(azureYaml) {
		return true, nil
	}

	azureYml := filepath.Join(staging, "azure.yml")
	if !fileExists(azureYml) {
		return false, nil
	}

	//nolint:gosec // azure.yml is in a temp staging dir produced by this command
	data, err := os.ReadFile(azureYml)
	if err != nil {
		return false, fmt.Errorf("reading staged azure.yml: %w", err)
	}
	//nolint:gosec // staging dir is from os.MkdirTemp and the filename is a constant
	if err := os.WriteFile(azureYaml, data, osutil.PermissionFile); err != nil {
		return false, fmt.Errorf("writing staged azure.yaml: %w", err)
	}
	if err := os.Remove(azureYml); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("removing staged azure.yml: %w", err)
	}
	return true, nil
}

func clearStagingDirectory(staging string) error {
	if err := os.RemoveAll(staging); err != nil {
		return fmt.Errorf("clearing staging directory: %w", err)
	}
	if err := os.MkdirAll(staging, osutil.PermissionDirectory); err != nil {
		return fmt.Errorf("recreating staging directory: %w", err)
	}
	return nil
}

// stageRemoteAzureYaml downloads the directory containing the remote azure.yaml
// into staging. It first tries an unauthenticated public download (no gh CLI),
// then falls back to the GitHub CLI for private repositories or URL forms the
// naive parser cannot handle.
func stageRemoteAzureYaml(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	httpClient *http.Client,
	pointer string,
	staging string,
) error {
	fmt.Println(output.WithGrayFormat("Downloading sample from GitHub..."))

	triedPublicDownload := false
	var publicDownloadErr error
	if urlInfo := parseGitHubUrlNaive(pointer); urlInfo != nil {
		triedPublicDownload = true
		dirPath := parentDirOf(urlInfo.FilePath)
		err := downloadDirectoryContentsWithoutGhCli(
			ctx, urlInfo.RepoSlug, dirPath, dirPath, urlInfo.Branch, staging, httpClient,
		)
		if err == nil {
			hasAzureYaml, normalizeErr := ensureStagedAzureYaml(staging)
			if normalizeErr != nil {
				return normalizeErr
			}
			if hasAzureYaml {
				if cacheErr := refreshTemplateCache(pointer, staging); cacheErr != nil {
					emitTemplateCacheWarning(fmt.Sprintf("Unable to refresh the sample cache: %s", cacheErr))
				}
				return nil
			}
			publicDownloadErr = errors.New("downloaded sample did not contain azure.yaml")
		} else {
			publicDownloadErr = err
		}
	}

	if triedPublicDownload {
		if err := clearStagingDirectory(staging); err != nil {
			return err
		}
		if publicDownloadErr != nil && templateCacheRoot() != "" {
			return useCachedTemplateOnDownloadError(pointer, staging, publicDownloadErr)
		}
	}

	// Fall back to the GitHub CLI (handles private repos and complex URLs).
	commandRunner := exec.NewCommandRunner(&exec.RunnerOptions{
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	})
	console := input.NewConsole(
		false, // noPrompt
		true,  // isTerminal
		input.Writers{Output: os.Stdout},
		input.ConsoleHandles{
			Stderr: os.Stderr,
			Stdin:  os.Stdin,
			Stdout: os.Stdout,
		},
		nil, // formatter
		nil, // externalPromptCfg
	)
	ghCli := github.NewGitHubCli(console, commandRunner)
	if err := ghCli.EnsureInstalled(ctx); err != nil {
		return exterrors.Dependency(
			exterrors.CodeGitHubDownloadFailed,
			fmt.Sprintf("ensuring gh is installed: %s", err),
			"install the GitHub CLI (gh) from https://cli.github.com",
		)
	}

	urlInfo, err := parseGitHubUrlForAdopt(ctx, azdClient, pointer)
	if err != nil {
		return err
	}
	dirPath := parentDirOf(urlInfo.FilePath)
	if err := downloadDirectoryContents(
		ctx, urlInfo.Hostname, urlInfo.RepoSlug, dirPath, dirPath, urlInfo.Branch, staging, ghCli, console,
	); err != nil {
		return exterrors.Dependency(
			exterrors.CodeGitHubDownloadFailed,
			fmt.Sprintf("downloading sample directory: %s", err),
			"verify the URL points to a valid azure.yaml in the repository and you have access",
		)
	}

	hasAzureYaml, err := ensureStagedAzureYaml(staging)
	if err != nil {
		return err
	}
	if !hasAzureYaml {
		return exterrors.Validation(
			exterrors.CodeInvalidManifestPointer,
			"no azure.yaml was found in the downloaded sample directory",
			"verify the URL points to a directory that contains an azure.yaml",
		)
	}
	return nil
}

// parseGitHubUrlForAdopt resolves GitHub repository info for a pointer using the
// azd host (no InitAction required), mirroring (*InitAction).parseGitHubUrl.
func parseGitHubUrlForAdopt(
	ctx context.Context, azdClient *azdext.AzdClient, pointer string,
) (*GitHubUrlInfo, error) {
	urlInfo, err := azdClient.Project().ParseGitHubUrl(ctx, &azdext.ParseGitHubUrlRequest{
		Url: pointer,
	})
	if err != nil {
		if exterrors.IsCancellation(err) {
			return nil, err
		}
		return nil, exterrors.Dependency(
			exterrors.CodeGitHubDownloadFailed,
			fmt.Sprintf(
				"could not parse GitHub source %q: %s",
				safeInitSourceDisplay(pointer),
				safeInitSourceError(err, pointer),
			),
			"verify the URL points to an azure.yaml file in a GitHub repository",
		)
	}
	return &GitHubUrlInfo{
		RepoSlug: urlInfo.RepoSlug,
		Branch:   urlInfo.Branch,
		FilePath: urlInfo.FilePath,
		Hostname: urlInfo.Hostname,
	}, nil
}

// parentDirOf returns the directory portion of a repo-relative file path, or ""
// when the file lives at the repository root (so the download lists the root).
func parentDirOf(filePath string) string {
	parts := strings.Split(filePath, "/")
	if len(parts) <= 1 {
		return ""
	}
	return strings.Join(parts[:len(parts)-1], "/")
}

// stagedAzureYamlExists reports whether the staging directory contains an
// adopted azure.yaml (or azure.yml) at its root.
func stagedAzureYamlExists(staging string) bool {
	return fileExists(filepath.Join(staging, "azure.yaml")) ||
		fileExists(filepath.Join(staging, "azure.yml"))
}

// ensureFoundryProviderDeclared stamps `infra.provider: microsoft.foundry` onto
// the adopted azure.yaml when the sample didn't already declare it, keeping
// provisioning bicep-less by default.
func ensureFoundryProviderDeclared(ctx context.Context, azdClient *azdext.AzdClient) error {
	resp, err := azdClient.Project().Get(ctx, &azdext.EmptyRequest{})
	if err != nil {
		return exterrors.Dependency(
			exterrors.CodeProjectNotFound,
			fmt.Sprintf("failed to get project after adoption: %s", err),
			"",
		)
	}
	if hasFoundryProviderDeclared(resp.Project) {
		return nil
	}
	return writeFoundryProvider(ctx, azdClient)
}

// printAdoptionNextSteps emits context-aware next-step guidance after adoption,
// reusing the shared nextstep resolver. State-assembly errors are intentionally
// ignored: the resolver degrades gracefully on partial state.
func printAdoptionNextSteps(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	folderDisplay string,
	promptOnly bool,
) {
	var stateOpts []nextstep.Option
	if folderDisplay != "" {
		stateOpts = append(stateOpts, nextstep.WithCreatedFolder(folderDisplay))
	}
	var state *nextstep.State
	if azdClient != nil {
		state, _ = nextstep.AssembleState(ctx, azdClient, stateOpts...)
	}
	if promptOnly {
		needsProvision := state == nil ||
			len(state.PendingProvisionReasons) > 0 ||
			!state.HasProjectEndpoint ||
			len(state.MissingInfraVars) > 0
		printPromptInitNextSteps(folderDisplay, needsProvision)
		return
	}
	_ = printAllNextIfTerminal(os.Stdout, nextstep.ResolveAfterInit(state, readmeExistsForProject(ctx, azdClient)))
}

// applyDeployModeToAdoptedProject locates the azure.ai.agent service in the
// adopted project and applies deploy-mode configuration (code or container)
// based on the --deploy-mode, --runtime, and --entry-point flags. When no
// explicit flag is passed and the service already has a codeConfiguration or
// docker property, the service is left unchanged (the sample is pre-configured).
//
// It reports whether any agent service requires an Azure Container Registry
// for a source-container build.
func applyDeployModeToAdoptedProject(
	ctx context.Context,
	flags *initFlags,
	azdClient *azdext.AzdClient,
) (bool, error) {
	projectNeedsACR, _, err := applyDeployModeToAdoptedProjectWithSources(ctx, flags, azdClient)
	return projectNeedsACR, err
}

func applyDeployModeToAdoptedProjectWithSources(
	ctx context.Context,
	flags *initFlags,
	azdClient *azdext.AzdClient,
) (bool, []string, error) {
	// Validate --image flag early (incompatible with --deploy-mode code).
	if err := validateImageFlag(flags.image, flags.deployMode); err != nil {
		return false, nil, err
	}

	resp, err := azdClient.Project().Get(ctx, &azdext.EmptyRequest{})
	if err != nil {
		return false, nil, fmt.Errorf("reading adopted project: %w", err)
	}

	// Collect all agent services in the adopted project.
	type agentEntry struct {
		name string
		svc  *azdext.ServiceConfig
	}
	var agentServices []agentEntry
	for name, svc := range resp.GetProject().GetServices() {
		if svc.GetHost() == AiAgentHost {
			agentServices = append(agentServices, agentEntry{name: name, svc: svc})
		}
	}
	if len(agentServices) == 0 {
		// No agent service found -- nothing to configure.
		return false, nil, nil
	}

	// Apply configuration to each agent service, tracking whether the project
	// contains any source container that requires an ACR. Record only source
	// containers configured by this init so their remote-build decision can be
	// finalized after Foundry project network discovery.
	projectNeedsACR := false
	var configuredSourceContainers []string
	for _, agent := range agentServices {
		kind, err := adoptedAgentKind(agent.svc, resp.GetProject().GetPath())
		if err != nil {
			return false, nil, err
		}
		if kind != "" && kind != "hosted" {
			continue
		}
		hadDockerConfig := adoptedServiceHasDocker(agent.svc)
		if flags.acrResourceIDSet || flags.effectiveACRResourceID != "" {
			hadDockerConfig, err = adoptedServiceHasSourceDocker(ctx, azdClient, agent.name, agent.svc)
			if err != nil {
				return false, nil, err
			}
		}
		serviceNeedsACR, err := applyDeployModeToService(
			ctx,
			flags,
			azdClient,
			resp.GetProject().GetPath(),
			agent.name,
			agent.svc,
		)
		if err != nil {
			return false, nil, err
		}
		projectNeedsACR = projectNeedsACR || serviceNeedsACR
		configuredSource := flags.deployMode != "" || !hadDockerConfig
		if initACRResourceID(flags) != "" && hadDockerConfig {
			configuredSource = false
		}
		if serviceNeedsACR && configuredSource {
			configuredSourceContainers = append(configuredSourceContainers, agent.name)
		}
	}
	return projectNeedsACR, configuredSourceContainers, nil
}

func adoptedAgentKind(svc *azdext.ServiceConfig, projectRoot string) (string, error) {
	kind, err := probeAgentKindForInit(svc, projectRoot)
	if err != nil {
		return "", fmt.Errorf("resolving adopted agent kind for service %q: %w", svc.GetName(), err)
	}
	return string(kind), nil
}

func finalizeAdoptedSourceContainerNetwork(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	serviceNames []string,
	networkInjected bool,
) error {
	if len(serviceNames) == 0 {
		return nil
	}
	dockerMap, err := dockerProjectMapForHostedContainer("", networkInjected)
	if err != nil {
		return err
	}
	for _, serviceName := range serviceNames {
		dockerValue, err := structpb.NewValue(dockerMap)
		if err != nil {
			return fmt.Errorf("encoding finalized docker configuration: %w", err)
		}
		if _, err := azdClient.Project().SetServiceConfigValue(ctx, &azdext.SetServiceConfigValueRequest{
			ServiceName: serviceName,
			Path:        "docker",
			Value:       dockerValue,
		}); err != nil {
			return fmt.Errorf("finalizing docker property on agent service %q: %w", serviceName, err)
		}
	}
	return nil
}

func adoptedExternalRegistryConnections(
	projectConfig *azdext.ProjectConfig,
	flagConnection string,
) ([]string, error) {
	if projectConfig == nil {
		return nil, nil
	}

	siblingConnections := map[string]struct{}{}
	for serviceName, service := range projectConfig.GetServices() {
		if service.GetHost() != AiConnectionHost {
			continue
		}
		siblingConnections[serviceName] = struct{}{}
		props, err := resolvedResourceServiceProps(service, projectConfig.GetPath())
		if err != nil {
			return nil, fmt.Errorf("resolving connection service %q: %w", serviceName, err)
		}
		if props == nil {
			continue
		}
		var connection *project.Connection
		if err := project.UnmarshalStruct(props, &connection); err != nil {
			return nil, fmt.Errorf("parsing connection service %q: %w", serviceName, err)
		}
		if connection != nil && strings.TrimSpace(connection.Name) != "" {
			siblingConnections[strings.TrimSpace(connection.Name)] = struct{}{}
		}
	}

	externalConnections := map[string]struct{}{}
	flagConnection = strings.TrimSpace(flagConnection)
	for serviceName, service := range projectConfig.GetServices() {
		if service.GetHost() != AiAgentHost {
			continue
		}
		connectionRef := flagConnection
		if connectionRef == "" {
			probe, err := probeAgentDefinitionForInit(service, projectConfig.GetPath())
			if err != nil {
				return nil, fmt.Errorf("reading adopted agent service %q: %w", serviceName, err)
			}
			if !probe.found {
				return nil, fmt.Errorf("reading adopted agent service %q: agent definition not found", serviceName)
			}
			connectionRef = strings.TrimSpace(probe.definition.RegistryConnectionID)
		}
		if connectionRef == "" {
			continue
		}
		if _, ok := siblingConnections[connectionRef]; !ok {
			externalConnections[connectionRef] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(externalConnections)), nil
}

// applyDeployModeToService applies deploy-mode configuration to a
// single agent service and reports whether the resolved mode requires an ACR.
// Source-container builds require one; code deploy and pre-built images do not.
func applyDeployModeToService(
	ctx context.Context,
	flags *initFlags,
	azdClient *azdext.AzdClient,
	projectPath string,
	serviceName string,
	svc *azdext.ServiceConfig,
) (bool, error) {
	probe, err := probeAgentDefinitionForInit(svc, projectPath)
	if err != nil {
		return false, fmt.Errorf("reading adopted agent service %q: %w", serviceName, err)
	}
	hasCodeConfig := adoptedServiceHasCodeConfig(svc) ||
		(probe.found && probe.definition.CodeConfiguration != nil)

	effectiveImage := strings.TrimSpace(flags.image)
	if effectiveImage == "" {
		effectiveImage = strings.TrimSpace(svc.GetImage())
	}
	if effectiveImage == "" && probe.found {
		effectiveImage = strings.TrimSpace(probe.definition.Image)
	}

	connectionRef := strings.TrimSpace(flags.registryConnection)
	if flags.registryConnection != "" {
		if connectionRef == "" {
			return false, exterrors.Validation(
				exterrors.CodeInvalidParameter,
				"registry connection cannot be empty or whitespace",
				"provide the name or ID of an existing Foundry project connection",
			)
		}
		if probe.found && !probe.isHosted {
			return false, exterrors.Validation(
				exterrors.CodeInvalidParameter,
				"a registry connection is only valid for hosted container agents",
				"use a registry connection with a hosted agent that supplies a pre-built image",
			)
		}
		if flags.deployMode == "code" ||
			(flags.deployMode == "" && flags.image == "" && hasCodeConfig) {
			return false, exterrors.Validation(
				exterrors.CodeInvalidParameter,
				"a registry connection cannot be used with code deploy",
				"use the registry connection with a pre-built image or remove it",
			)
		}

		if effectiveImage == "" {
			return false, exterrors.Validation(
				exterrors.CodeInvalidParameter,
				"a registry connection requires a pre-built image",
				"pass --image <registry/image:tag> or provide an image on the hosted agent service",
			)
		}
		if err := validateHostedContainerImage(effectiveImage); err != nil {
			return false, err
		}
	}

	writeRegistryConnection := func() error {
		if connectionRef == "" {
			return nil
		}
		connectionValue, err := structpb.NewValue(connectionRef)
		if err != nil {
			return fmt.Errorf("encoding registry connection value: %w", err)
		}
		if _, err := azdClient.Project().SetServiceConfigValue(ctx, &azdext.SetServiceConfigValueRequest{
			ServiceName: serviceName,
			Path:        "registryConnectionId",
			Value:       connectionValue,
		}); err != nil {
			return fmt.Errorf("writing registry connection to agent service %q: %w", serviceName, err)
		}
		return nil
	}

	// Apply --image override to the agent service when provided.
	if flags.image != "" {
		imageValue, err := structpb.NewValue(flags.image)
		if err != nil {
			return false, fmt.Errorf("encoding image value: %w", err)
		}
		if _, err := azdClient.Project().SetServiceConfigValue(ctx, &azdext.SetServiceConfigValueRequest{
			ServiceName: serviceName,
			Path:        "image",
			Value:       imageValue,
		}); err != nil {
			return false, fmt.Errorf("writing image to agent service %q: %w", serviceName, err)
		}
		log.Printf("Applied --image %q to agent service %q", flags.image, serviceName)

		// --image implies container deploy; apply image passthrough and return.
		if err := applyContainerDeployToService(ctx, azdClient, serviceName, svc, flags.image); err != nil {
			return false, err
		}
		if err := writeRegistryConnection(); err != nil {
			return false, err
		}
		return false, nil
	}

	// Check whether the service already specifies its deploy mode. Code deploy
	// takes precedence over stale image or docker properties when no override
	// is requested.
	hasDocker := adoptedServiceHasDocker(svc)
	if initACRResourceID(flags) != "" {
		hasDocker, err = adoptedServiceHasSourceDocker(ctx, azdClient, serviceName, svc)
		if err != nil {
			return false, err
		}
	}
	if flags.deployMode == "" && hasCodeConfig {
		return false, nil
	}

	// An adopted service that already declares an image also uses passthrough,
	// even when --image was not supplied during this init. Legacy definitions
	// may carry the image in extension properties, so promote the resolved value
	// to the core service image field. An explicit code mode overrides a leftover image.
	if effectiveImage != "" && flags.deployMode != "code" {
		if (flags.acrResourceIDSet || flags.effectiveACRResourceID != "") && !hasCodeConfig {
			if svc.GetDocker().GetImagePassthrough() ||
				strings.TrimSpace(probe.definition.RegistryConnectionID) != "" {
				return false, nil
			}
			if !hasDocker {
				if err := applyContainerDeployToService(ctx, azdClient, serviceName, svc, ""); err != nil {
					return false, err
				}
			} else if err := ensureSourceBuildProjectPath(ctx, azdClient, serviceName, svc); err != nil {
				return false, err
			}
			return true, nil
		}
		if err := validateHostedContainerImage(effectiveImage); err != nil {
			return false, err
		}
		if strings.TrimSpace(svc.GetImage()) == "" {
			imageValue, err := structpb.NewValue(effectiveImage)
			if err != nil {
				return false, fmt.Errorf("encoding resolved image value: %w", err)
			}
			if _, err := azdClient.Project().SetServiceConfigValue(ctx, &azdext.SetServiceConfigValueRequest{
				ServiceName: serviceName,
				Path:        "image",
				Value:       imageValue,
			}); err != nil {
				return false, fmt.Errorf("promoting resolved image on agent service %q: %w", serviceName, err)
			}
		}
		if err := applyContainerDeployToService(ctx, azdClient, serviceName, svc, effectiveImage); err != nil {
			return false, err
		}
		if err := writeRegistryConnection(); err != nil {
			return false, err
		}
		return false, nil
	}

	// When no explicit --deploy-mode flag is passed and the service is already
	// configured for a source-container build, respect that configuration.
	if (flags.deployMode == "" || initACRResourceID(flags) != "") && hasDocker {
		if initACRResourceID(flags) != "" {
			return true, ensureSourceBuildProjectPath(ctx, azdClient, serviceName, svc)
		}
		return true, nil
	}

	// Use the service's subdirectory for language detection (not project root).
	targetDir := svc.GetRelativePath()
	if targetDir == "" {
		targetDir = "."
	}
	serviceDir, err := paths.JoinAllowRoot(projectPath, targetDir)
	if err != nil {
		return false, exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("invalid service path for %s: %s", serviceName, err),
			"update azure.yaml so the agent service path stays within the project directory",
		)
	}
	showCodeDeploy := supportsCodeDeploy(serviceDir)
	// The final argument is true because -t supplied unified project input.
	requestedMode := flags.deployMode
	if initACRResourceID(flags) != "" {
		requestedMode = "container"
	}
	deployMode, err := promptDeployMode(
		ctx, azdClient, flags.noPrompt, showCodeDeploy, requestedMode, true,
	)
	if err != nil {
		return false, fmt.Errorf("resolving deploy mode for adopted project: %w", err)
	}

	if deployMode == "code" {
		return false, applyCodeDeployToService(
			ctx, flags, azdClient, serviceName, serviceDir, svc,
		)
	}
	if err := applyContainerDeployToService(ctx, azdClient, serviceName, svc, ""); err != nil {
		return false, err
	}
	return true, nil
}

// adoptedServiceHasCodeConfig checks whether the adopted agent service already
// declares a codeConfiguration in its properties.
func adoptedServiceHasCodeConfig(svc *azdext.ServiceConfig) bool {
	props := svc.GetAdditionalProperties()
	if props == nil {
		return false
	}
	fields := props.GetFields()
	if fields == nil {
		return false
	}
	v, ok := fields["codeConfiguration"]
	if !ok {
		return false
	}
	// A null value doesn't count as having a codeConfiguration.
	return v != nil && v.GetStructValue() != nil
}

// adoptedServiceHasDocker checks whether the adopted agent service already
// declares a docker configuration in its properties. We check
// additionalProperties rather than svc.GetDocker() because the gRPC mapper
// always returns a non-nil Docker pointer (even for the zero-value struct).
func adoptedServiceHasDocker(svc *azdext.ServiceConfig) bool {
	props := svc.GetAdditionalProperties()
	if props == nil {
		return false
	}
	fields := props.GetFields()
	if fields == nil {
		return false
	}
	v, ok := fields["docker"]
	if !ok {
		return false
	}
	// A null value doesn't count as having docker configured.
	return v != nil && v.GetStructValue() != nil
}

func adoptedServiceHasSourceDocker(
	ctx context.Context, azdClient *azdext.AzdClient, serviceName string, svc *azdext.ServiceConfig,
) (bool, error) {
	if adoptedServiceHasDocker(svc) ||
		svc.GetDocker() != nil && !proto.Equal(svc.GetDocker(), &azdext.DockerProjectOptions{}) {
		return true, nil
	}
	// The typed mapper loses a false-only Docker block's presence.
	// This API reads the raw service mapping from azure.yaml.
	resp, err := azdClient.Project().GetServiceConfigValue(ctx, &azdext.GetServiceConfigValueRequest{
		ServiceName: serviceName,
		Path:        "docker",
	})
	if err != nil {
		return false, fmt.Errorf("reading authored docker configuration for service %q: %w", serviceName, err)
	}
	return resp.GetFound() && resp.GetValue().GetStructValue() != nil, nil
}

// applyCodeDeployToService writes codeConfiguration onto the adopted agent
// service and updates the service language from "docker" to the appropriate
// language for the selected runtime.
func applyCodeDeployToService(
	ctx context.Context,
	flags *initFlags,
	azdClient *azdext.AzdClient,
	serviceName string,
	targetDir string,
	svc *azdext.ServiceConfig,
) error {
	codeConfig, err := promptCodeConfig(ctx, azdClient, targetDir, flags.noPrompt, codeDeployOptions{
		runtime:       flags.runtime,
		entryPoint:    flags.entryPoint,
		depResolution: flags.depResolution,
	}, true)
	if err != nil {
		return fmt.Errorf("resolving code configuration for adopted project: %w", err)
	}

	// Write codeConfiguration onto the service (camelCase keys match the
	// azure.yaml inline format read by the deploy path via JSON unmarshal).
	codeConfigMap := map[string]any{
		"runtime":    codeConfig.Runtime,
		"entryPoint": codeConfig.EntryPoint,
	}
	if codeConfig.DependencyResolution != nil {
		codeConfigMap["dependencyResolution"] = *codeConfig.DependencyResolution
	}

	codeConfigValue, err := structpb.NewValue(codeConfigMap)
	if err != nil {
		return fmt.Errorf("encoding codeConfiguration: %w", err)
	}

	if _, err := azdClient.Project().SetServiceConfigValue(ctx, &azdext.SetServiceConfigValueRequest{
		ServiceName: serviceName,
		Path:        "codeConfiguration",
		Value:       codeConfigValue,
	}); err != nil {
		return fmt.Errorf("writing codeConfiguration to agent service: %w", err)
	}

	// Update the service language to match the runtime.
	language := "python"
	if strings.HasPrefix(codeConfig.Runtime, "dotnet_") {
		language = "csharp"
	}
	langValue, err := structpb.NewValue(language)
	if err != nil {
		return fmt.Errorf("encoding language value: %w", err)
	}
	if _, err := azdClient.Project().SetServiceConfigValue(ctx, &azdext.SetServiceConfigValueRequest{
		ServiceName: serviceName,
		Path:        "language",
		Value:       langValue,
	}); err != nil {
		return fmt.Errorf("updating service language to %s: %w", language, err)
	}

	// Remove docker property if it was previously set (switching from container to code).
	if adoptedServiceHasDocker(svc) {
		if _, err := azdClient.Project().UnsetServiceConfig(ctx, &azdext.UnsetServiceConfigRequest{
			ServiceName: serviceName,
			Path:        "docker",
		}); err != nil {
			log.Printf("warning: could not clear docker property on service %q: %v", serviceName, err)
		}
	}

	log.Printf("Applied code deploy configuration (runtime=%s, entryPoint=%s) to service %q",
		codeConfig.Runtime, codeConfig.EntryPoint, serviceName)
	return nil
}

// applyContainerDeployToService sets the docker property on the adopted agent
// service and ensures the language is "docker". Removes any codeConfiguration
// if present.
func applyContainerDeployToService(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	serviceName string,
	svc *azdext.ServiceConfig,
	image string,
) error {
	dockerMap, err := dockerProjectMapForHostedContainer(image, false)
	if err != nil {
		return err
	}
	if image == "" {
		if err := ensureSourceBuildProjectPath(ctx, azdClient, serviceName, svc); err != nil {
			return err
		}
	}
	dockerValue, err := structpb.NewValue(dockerMap)
	if err != nil {
		return fmt.Errorf("encoding docker configuration: %w", err)
	}

	if _, err := azdClient.Project().SetServiceConfigValue(ctx, &azdext.SetServiceConfigValueRequest{
		ServiceName: serviceName,
		Path:        "docker",
		Value:       dockerValue,
	}); err != nil {
		return fmt.Errorf("writing docker property to agent service: %w", err)
	}

	// Set language to docker.
	langValue, err := structpb.NewValue("docker")
	if err != nil {
		return fmt.Errorf("encoding language value: %w", err)
	}
	if _, err := azdClient.Project().SetServiceConfigValue(ctx, &azdext.SetServiceConfigValueRequest{
		ServiceName: serviceName,
		Path:        "language",
		Value:       langValue,
	}); err != nil {
		return fmt.Errorf("updating service language to docker: %w", err)
	}

	// Remove codeConfiguration if present (switching from code to container).
	if adoptedServiceHasCodeConfig(svc) {
		if _, err := azdClient.Project().UnsetServiceConfig(ctx, &azdext.UnsetServiceConfigRequest{
			ServiceName: serviceName,
			Path:        "codeConfiguration",
		}); err != nil {
			log.Printf("warning: could not clear codeConfiguration on service %q: %v", serviceName, err)
		}
	}

	log.Printf("Applied container deploy configuration to service %q", serviceName)
	return nil
}

func ensureSourceBuildProjectPath(
	ctx context.Context, client *azdext.AzdClient, serviceName string, svc *azdext.ServiceConfig,
) error {
	if strings.TrimSpace(svc.GetRelativePath()) != "" {
		return nil
	}
	value, err := structpb.NewValue(".")
	if err != nil {
		return fmt.Errorf("encoding source build project path: %w", err)
	}
	if _, err := client.Project().SetServiceConfigValue(ctx, &azdext.SetServiceConfigValueRequest{
		ServiceName: serviceName, Path: "project", Value: value,
	}); err != nil {
		return fmt.Errorf("writing source build project path: %w", err)
	}
	return nil
}
