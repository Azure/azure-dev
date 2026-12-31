// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package provisioning

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"azure.ai.projects/internal/exterrors"
	"azure.ai.projects/internal/phasetelemetry"
	"azure.ai.projects/synthesis"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/cognitiveservices/armcognitiveservices/v3"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeployments"
	resources "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources/v4"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/environment/azdcontext"
	"github.com/azure/azure-dev/cli/azd/pkg/foundry"
	"github.com/azure/azure-dev/cli/azd/pkg/grpcbroker"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.yaml.in/yaml/v3"
)

// Compile-time interface check.
var _ azdext.ProvisioningProvider = (*FoundryProvisioningProvider)(nil)

// Env keys consumed and produced by the Foundry provisioning provider.
const (
	envKeySubscriptionID = "AZURE_SUBSCRIPTION_ID"
	envKeyLocation       = "AZURE_LOCATION"
	envKeyResourceGroup  = "AZURE_RESOURCE_GROUP"
	envKeyFoundryRG      = "AZURE_FOUNDRY_RESOURCE_GROUP"
	envKeyFoundryRGOwner = "AZD_FOUNDRY_RESOURCE_GROUP_ID"
	envKeyTenantID       = "AZURE_TENANT_ID"
	envKeyProjectID      = "AZURE_AI_PROJECT_ID"
	envKeyProjectName    = "AZURE_AI_PROJECT_NAME"
)

const (
	// deploymentNamePrefix is prepended to the azd environment name so re-runs
	// update the same ARM deployment record.
	deploymentNamePrefix    = "azd-foundry-"
	maxDeploymentNameLength = 64
)

// FoundryProvisioningProvider implements azdext.ProvisioningProvider for
// the service whose host is FoundryProjectHost. By default it deploys
// the extension's pre-compiled ARM template (no bicep CLI required). When
// the configured <path>/<module>.bicep or .bicepparam exists on disk (e.g.
// after `azd ai agent init --infra`), it compiles that Bicep at runtime instead
// and the user owns the parameter contract. See ondisk_template.go.
type FoundryProvisioningProvider struct {
	azdClient *azdext.AzdClient

	// Populated by Initialize.
	projectPath      string
	projectYAML      []byte
	infraPath        string
	infraModule      string
	infraName        string
	isLayer          bool
	virtualEnv       map[string]string
	synthesisEnv     map[string]string
	synthResult      *synthesis.Result
	envName          string
	subID            string
	location         string
	rgName           string
	rgExplicit       bool // active resource-group env key came from env, not the default
	foundryRGOwnerID string
	foundryName      string
	credential       azcore.TokenCredential
	armClientOptions *arm.ClientOptions
	tenantID         string          // resolved lazily by ensureCredential; surfaced as AZURE_TENANT_ID
	armTemplate      map[string]any  // embedded ARM JSON; nil when on-disk Bicep is configured
	onDiskSource     *templateSource // non-nil after on-disk Bicep has been compiled and validated

	// brownfieldEndpoint is the existing project endpoint when the foundry
	// service sets endpoint: (bring-your-own). The existing project is reused;
	// only declared model deployments and supporting ACR resources are provisioned.
	brownfieldEndpoint        string
	existingProjectReuseOnly  bool
	reuseOnlyDeclarations     []synthesis.Deployment
	existingProjectID         string
	existingAcrMode           string
	greenfieldAcrMode         string
	greenfieldAcrResourceID   string
	existingAcrEndpoint       string
	existingAcrResourceID     string
	existingAcrConnectionName string
	existingAcrPullAssigned   bool
	resourceTokenSalt         string
	resourceGroupState        func(context.Context) (map[string]*string, bool, error)
	acrBinding                *synthesis.ACRBinding
	acrPending                *acrPendingOperation
	acrDeploymentSalt         string
	acrBindingRecovered       bool
	acrExistingProjectID      string
	acrExistingPrincipalID    string
	acrExistingProjectSalt    string
	accountPurge              *accountPurgeRecord
	teardownDeployment        string // ARM deployment selected for this Destroy call
	acrRemoteBuild            bool
	acrDeferPromptedEnv       bool
	acrPromptedEnv            map[string]string
	acrRequest                func(context.Context, string, string, string, any) error
	byoHostingEnabled         bool
	modelPolicyCheck          func(
		ctx context.Context,
		cred azcore.TokenCredential,
		projectResourceID string,
		deployments []synthesis.Deployment,
		env map[string]string,
	) error

	// Lazily constructed on first compile. nil until needed.
	bicepCliInstance bicepCompiler
}

func readProjectFile(projectRoot string) ([]byte, string, error) {
	for _, name := range azdcontext.ProjectFileNames {
		path := filepath.Join(projectRoot, name)
		// projectRoot is supplied by azd as the user's project root.
		data, err := os.ReadFile(path) //nolint:gosec
		if err == nil {
			return data, path, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, path, fmt.Errorf("read %s: %w", path, err)
		}
	}
	return nil, "", nil
}

// NewFoundryProvisioningProvider constructs the provider with a live
// AzdClient. The host calls Initialize before any other method.
func NewFoundryProvisioningProvider(azdClient *azdext.AzdClient) azdext.ProvisioningProvider {
	return &FoundryProvisioningProvider{
		azdClient:        azdClient,
		modelPolicyCheck: CheckProjectModelDeploymentsPolicy,
	}
}

// Initialize loads azure.yaml, decides between the embedded ARM template
// and the on-disk Bicep path, and resolves required project env values.
// Connection service payloads and environments belong to azure.ai.connection.
//
// Initialize is cheap and performs no Azure network I/O.
// Credentials are created lazily by ensureCredential.
// The bicep CLI is built only when an on-disk template needs it.
// azd-core may initialize providers it never deploys with, so this
// keeps metadata calls unauthenticated.
func (p *FoundryProvisioningProvider) Initialize(
	ctx context.Context,
	projectPath string,
	options *azdext.ProvisioningOptions,
) error {
	if options.GetProvider() != FoundryProviderName {
		// Defensive: azd routes by name, so this should never fire.
		return exterrors.Internal(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("foundry provider received provider=%q (expected %q)",
				options.GetProvider(), FoundryProviderName),
		)
	}
	projectRoot, err := filepath.Abs(projectPath)
	if err != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("resolve project path %q: %s", projectPath, err),
			"verify the project path and Foundry infrastructure layer path",
		)
	}
	projectRoot = filepath.Clean(projectRoot)
	p.projectPath = projectRoot
	configuredInfraPath := strings.TrimSpace(options.GetPath())
	if configuredInfraPath == "" {
		configuredInfraPath = onDiskInfraDir
	}
	if filepath.IsAbs(configuredInfraPath) {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("Foundry infrastructure path %q must be project-relative", options.GetPath()),
			"set infra.layers[].path to a project-relative directory",
		)
	}
	if slices.Contains(strings.FieldsFunc(filepath.ToSlash(configuredInfraPath), func(r rune) bool { return r == '/' }), "..") {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("Foundry infrastructure path %q must not contain '..'", options.GetPath()),
			"set infra.layers[].path to a directory inside the project",
		)
	}
	infraPath := filepath.Join(projectRoot, configuredInfraPath)
	relInfraPath, err := filepath.Rel(projectRoot, infraPath)
	if err != nil || relInfraPath == "." || relInfraPath == ".." ||
		strings.HasPrefix(relInfraPath, ".."+string(filepath.Separator)) {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("Foundry infrastructure path %q must be inside the project", options.GetPath()),
			"set infra.layers[].path to a project-relative directory",
		)
	}
	rootReal, rootErr := filepath.EvalSymlinks(projectRoot)
	existingPath := infraPath
	for {
		if _, statErr := os.Lstat(existingPath); statErr == nil {
			break
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return exterrors.Validation(
				exterrors.CodeInvalidServiceConfig,
				fmt.Sprintf("inspect Foundry infrastructure path %q: %s", options.GetPath(), statErr),
				"verify the Foundry infrastructure layer path",
			)
		}
		parent := filepath.Dir(existingPath)
		if parent == existingPath {
			break
		}
		existingPath = parent
	}
	existingReal, existingErr := filepath.EvalSymlinks(existingPath)
	if rootErr != nil || existingErr != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("resolve Foundry infrastructure path %q", options.GetPath()),
			"verify the project and Foundry infrastructure layer paths",
		)
	}
	relRealPath, err := filepath.Rel(rootReal, existingReal)
	if err != nil || relRealPath == ".." || strings.HasPrefix(relRealPath, ".."+string(filepath.Separator)) {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("Foundry infrastructure path %q escapes the project through a symbolic link", options.GetPath()),
			"set infra.layers[].path to a directory inside the project",
		)
	}
	p.infraPath = infraPath
	p.infraModule = strings.TrimSpace(options.GetModule())
	if p.infraModule == "" {
		p.infraModule = onDiskModule
	}
	if p.infraModule == "." || p.infraModule == ".." ||
		filepath.Base(p.infraModule) != p.infraModule ||
		strings.ContainsAny(p.infraModule, `/\\`) {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("Foundry infrastructure module %q must be a file name", p.infraModule),
			"set infra.layers[].module to a file name without path separators",
		)
	}
	if filepath.Ext(p.infraModule) != "" {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("Foundry infrastructure module %q must not include a file extension", p.infraModule),
			"set infra.layers[].module to the module base name",
		)
	}
	p.virtualEnv = maps.Clone(options.GetVirtualEnv())

	rawYAML, azureYamlPath, err := readProjectFile(projectRoot)
	if err != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("read %s: %s", azureYamlPath, err),
			"verify azure.yaml or azure.yml exists at the project root",
		)
	}
	if azureYamlPath == "" {
		return exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("no azure.yaml or azure.yml found in %s", projectPath),
			"verify azure.yaml or azure.yml exists at the project root",
		)
	}
	if err := validateFoundryProviderLayers(rawYAML); err != nil {
		return err
	}
	config, err := parseFoundryInfraConfig(rawYAML)
	if err != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("parse azure.yaml infrastructure layers: %s", err),
			"verify azure.yaml is valid YAML",
		)
	}
	p.isLayer = config.hasFoundryLayer(strings.TrimSpace(options.GetName()))
	p.infraName = ""
	if p.isLayer {
		p.infraName = strings.TrimSpace(options.GetName())
	}
	p.projectYAML = rawYAML
	env, err := p.synthesisEnvMap(ctx)
	if err != nil {
		return err
	}

	svcName, err := findFoundryProjectService(rawYAML)
	if err != nil {
		return err
	}

	// endpoint: selects the existing-project graph. Both project graphs deploy
	// at subscription scope and use the same embedded/on-disk template pipeline.
	endpoint, err := foundryServiceEndpointAtRoot(rawYAML, projectRoot, svcName)
	if err != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf(
				"read Foundry project service configuration: %s",
				err,
			),
			"fix the project service configuration in azure.yaml",
		)
	}
	if endpoint != "" {
		endpoint, err = resolvedFoundryServiceEndpointAtRoot(
			rawYAML,
			projectRoot,
			svcName,
			env,
		)
		if err != nil {
			return exterrors.Validation(
				exterrors.CodeInvalidAzureYaml,
				fmt.Sprintf("resolve Foundry project endpoint: %s", err),
				"fix the project service endpoint in azure.yaml",
			)
		}
	}

	onDisk := p.onDiskTemplatePresent()
	p.acrDeferPromptedEnv = onDisk
	p.greenfieldAcrResourceID = ""
	if p.azdClient != nil {
		if err := p.loadACRLifecycle(ctx); err != nil {
			return err
		}
	}
	if endpoint == "" {
		// Validate greenfield config before any interactive prompts.
		validationInput := synthesis.Input{
			RawAzureYAML:              rawYAML,
			ServiceName:               svcName,
			AcceptedHosts:             FoundryProvisioningServiceHosts,
			Env:                       env,
			PreserveVarRefs:           true,
			ProjectRoot:               projectRoot,
			ACRBinding:                p.acrBinding,
			ACRPending:                p.acrPending != nil,
			DeferACRNetworkValidation: onDisk,
		}
		p.acrRemoteBuild, err = synthesis.RequiresRemoteACRBuild(validationInput)
		if err != nil {
			return foundrySynthesisError(svcName, err)
		}
		validationResult, validationErr := synthesis.Synthesize(validationInput)
		if validationErr != nil &&
			!errors.Is(validationErr, synthesis.ErrEndpointBrownfield) {
			return foundrySynthesisError(svcName, validationErr)
		}
		if validationErr == nil {
			p.greenfieldAcrMode = validationResult.ACRMode
			mode, id, err := synthesis.ResolveGreenfieldACRSelection(validationInput)
			if err != nil {
				return foundrySynthesisError(svcName, err)
			}
			if mode == "reuse-connect" {
				p.greenfieldAcrResourceID = id
			}
			p.acrDeferPromptedEnv = onDisk || mode == "reuse-connect"
		}
	}

	if endpoint != "" && !onDisk {
		existingResult, synthErr := synthesis.SynthesizeExistingProject(synthesis.Input{
			RawAzureYAML:    rawYAML,
			ServiceName:     svcName,
			AcceptedHosts:   FoundryProvisioningServiceHosts,
			Env:             env,
			PreserveVarRefs: true,
			ProjectRoot:     projectRoot,
		})
		if synthErr != nil {
			return foundrySynthesisError(svcName, synthErr)
		}
		p.reuseOnlyDeclarations, _ = existingResult.Parameters["deployments"].([]synthesis.Deployment)
		if deployments, present, err := p.projectDeployments(ctx); err != nil {
			return err
		} else if present {
			existingResult.Parameters["deployments"] = deployments
		}
		if !existingProjectHasMutations(existingResult) {
			owner, err := p.envValue(ctx, envKeyFoundryRGOwner)
			if err != nil {
				return fmt.Errorf("read existing Foundry resource-group ownership: %w", err)
			}
			if owner == "" {
				p.brownfieldEndpoint = endpoint
				p.existingProjectReuseOnly = true
				p.synthResult = existingResult
				p.foundryName = projectNameFromEndpoint(endpoint)
				return nil
			}
		}
	}
	return p.initializeInfrastructure(ctx, rawYAML, projectRoot, svcName, endpoint, onDisk)
}

func (p *FoundryProvisioningProvider) initializeInfrastructure(
	ctx context.Context, rawYAML []byte, projectRoot, svcName, endpoint string, onDisk bool,
) error {
	// Resolve environment values before synthesizing inputs.
	err := p.resolveEnv(ctx)
	if err != nil {
		return err
	}
	if endpoint != "" {
		if err := p.resolveExistingProjectResourceGroup(ctx); err != nil {
			return err
		}
	}

	input := synthesis.Input{
		RawAzureYAML:                 rawYAML,
		ServiceName:                  svcName,
		AcceptedHosts:                FoundryProvisioningServiceHosts,
		Env:                          maps.Clone(p.synthesisEnv),
		ProjectRoot:                  projectRoot,
		ResourceGroupName:            p.rgName,
		ACRBinding:                   p.acrBinding,
		ACRPending:                   p.acrPending != nil,
		DeferACRNetworkValidation:    onDisk,
		InfrastructureOwnsMonitoring: onDisk,
	}
	input.Env[envKeySubscriptionID] = p.subID
	input.Env[envKeyLocation] = p.location
	// Evaluate build conditions using the final prompted values.
	if endpoint == "" {
		p.acrRemoteBuild, err = synthesis.RequiresRemoteACRBuild(input)
		if err != nil {
			return foundrySynthesisError(svcName, err)
		}
		mode, id, selErr := synthesis.ResolveGreenfieldACRSelection(input)
		if selErr != nil {
			return foundrySynthesisError(svcName, selErr)
		}
		if mode == "reuse-connect" {
			p.greenfieldAcrResourceID = id
		} else {
			p.greenfieldAcrResourceID = ""
		}
		p.acrDeferPromptedEnv = onDisk || mode == "reuse-connect"
	}
	var res *synthesis.Result
	if endpoint != "" {
		if err := warnNetworkIgnoredInBrownfield(
			rawYAML,
			projectRoot,
			svcName,
		); err != nil {
			return exterrors.Validation(
				exterrors.CodeInvalidAzureYaml,
				fmt.Sprintf("resolve Foundry service configuration: %s", err),
				"fix the project service configuration in azure.yaml",
			)
		}
		p.brownfieldEndpoint = endpoint
		res, err = synthesis.SynthesizeExistingProject(input)
	} else {
		res, err = synthesis.Synthesize(input)
	}
	if err != nil {
		return foundrySynthesisError(svcName, err)
	}
	p.synthResult = res
	if endpoint == "" {
		p.greenfieldAcrMode = res.ACRMode
	}
	if endpoint != "" {
		if err := p.resolveExistingProjectInputs(ctx); err != nil {
			return err
		}
	}
	if onDisk {
		log.Printf("[debug] foundry provider: on-disk Bicep detected under %s", p.infraPath)
		return nil
	}

	var tmplBytes []byte
	if endpoint != "" {
		tmplBytes, err = synthesis.ExistingProjectARMTemplate()
	} else {
		tmplBytes, err = synthesis.ARMTemplate()
	}
	if err != nil {
		return exterrors.Internal(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("load embedded ARM template: %s", err),
		)
	}
	var tmpl map[string]any
	if err := json.Unmarshal(tmplBytes, &tmpl); err != nil {
		return exterrors.Internal(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("parse embedded ARM template: %s", err),
		)
	}
	p.armTemplate = tmpl

	return nil
}

func (p *FoundryProvisioningProvider) refreshReuseOnlyDeployments(ctx context.Context) error {
	if !p.existingProjectReuseOnly {
		return nil
	}
	defer phasetelemetry.Start(ctx, phasetelemetry.DeploymentReconciliation)()
	deployments, present, err := p.projectDeployments(ctx)
	if err != nil {
		return err
	}
	if !present {
		deployments = p.reuseOnlyDeclarations
	}
	if len(deployments) == 0 {
		return nil
	}
	raw, _, err := readProjectFile(p.projectPath)
	if err != nil {
		return err
	}
	serviceName, err := findFoundryProjectService(raw)
	if err != nil {
		return err
	}
	if err := p.initializeInfrastructure(
		ctx, raw, p.projectPath, serviceName, p.brownfieldEndpoint, false,
	); err != nil {
		return err
	}
	p.existingProjectReuseOnly = false
	return nil
}

func existingProjectHasMutations(result *synthesis.Result) bool {
	includeAcr, _ := result.Parameters["includeAcr"].(bool)
	deployments, _ := result.Parameters["deployments"].([]synthesis.Deployment)
	monitoringMode, _ := result.Parameters["monitoringMode"].(string)
	return includeAcr || len(deployments) > 0 || (monitoringMode != "" && monitoringMode != "none")
}

func (p *FoundryProvisioningProvider) resolveExistingProjectResourceGroup(ctx context.Context) error {
	value, err := p.envValue(ctx, envKeyFoundryRG)
	if err != nil {
		return exterrors.Dependency(
			exterrors.CodeEnvironmentValuesFailed,
			fmt.Sprintf("read %s from azd environment %q: %s", envKeyFoundryRG, p.envName, err),
			"verify the azd environment is accessible, then retry",
		)
	}
	p.rgName = value
	p.rgExplicit = value != ""
	if p.rgName == "" {
		p.rgName = defaultResourceGroupName(p.envName) + "-foundry"
	}
	owner, err := p.envValue(ctx, envKeyFoundryRGOwner)
	if err != nil {
		return err
	}
	p.foundryRGOwnerID = owner
	return nil
}

func (p *FoundryProvisioningProvider) resolveExistingProjectInputs(ctx context.Context) error {
	projectID, err := p.envValue(ctx, "AZURE_AI_PROJECT_ID")
	if err != nil {
		return fmt.Errorf("read AZURE_AI_PROJECT_ID: %w", err)
	}
	if projectID == "" {
		return exterrors.Dependency(
			exterrors.CodeInvalidServiceConfig,
			"AZURE_AI_PROJECT_ID is required for an existing Foundry project",
			"re-run `azd ai agent init` against the existing project, or set AZURE_AI_PROJECT_ID",
		)
	}
	resourceID, err := arm.ParseResourceID(projectID)
	if err != nil || resourceID.Parent == nil || resourceID.ResourceType.String() !=
		"Microsoft.CognitiveServices/accounts/projects" {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("AZURE_AI_PROJECT_ID %q is not a Foundry project resource ID", projectID),
			"set AZURE_AI_PROJECT_ID to /subscriptions/<sub>/resourceGroups/<rg>/providers/"+
				"Microsoft.CognitiveServices/accounts/<account>/projects/<project>",
		)
	}
	p.existingProjectID = projectID
	normalized, err := synthesis.ValidateFoundryProjectEndpoint(p.brownfieldEndpoint)
	if err != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("invalid existing Foundry project endpoint: %s", err),
			"set a valid Azure Foundry project endpoint in azure.yaml",
		)
	}
	_, endpointProject := existingProjectEndpointIdentity(normalized)
	if endpointProject == "" ||
		!strings.EqualFold(endpointProject, resourceID.Name) {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"AZURE_AI_PROJECT_ID does not identify the project configured by the azure.yaml endpoint",
			"re-run `azd ai agent init` against the configured existing project",
		)
	}
	envEndpoint, err := p.envValue(ctx, "FOUNDRY_PROJECT_ENDPOINT")
	if err != nil {
		return fmt.Errorf("read FOUNDRY_PROJECT_ENDPOINT: %w", err)
	}
	if envEndpoint == "" || !sameExistingProjectEndpoint(p.brownfieldEndpoint, envEndpoint) {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"FOUNDRY_PROJECT_ENDPOINT does not match the existing project configured in azure.yaml",
			"re-run `azd ai agent init` against the configured existing project",
		)
	}
	inputs := []struct {
		key   string
		value *string
	}{
		{"AZURE_CONTAINER_REGISTRY_ENDPOINT", &p.existingAcrEndpoint},
		{"AZURE_CONTAINER_REGISTRY_RESOURCE_ID", &p.existingAcrResourceID},
		{"AZURE_AI_PROJECT_ACR_CONNECTION_NAME", &p.existingAcrConnectionName},
		{"AZD_FOUNDRY_ACR_MODE", &p.existingAcrMode},
		{"AZD_RESOURCE_TOKEN_SALT", &p.resourceTokenSalt},
	}
	acrPullAssigned, err := p.envValue(ctx, "AZD_FOUNDRY_ACR_PULL_ASSIGNED")
	if err != nil {
		return fmt.Errorf("read AZD_FOUNDRY_ACR_PULL_ASSIGNED: %w", err)
	}
	p.existingAcrPullAssigned = strings.EqualFold(acrPullAssigned, "true")
	for _, input := range inputs {
		value, err := p.envValue(ctx, input.key)
		if err != nil {
			return fmt.Errorf("read %s: %w", input.key, err)
		}
		*input.value = value
	}
	includeAcr, _ := p.synthResult.Parameters["includeAcr"].(bool)
	if !includeAcr || strings.EqualFold(p.virtualEnv["AZD_AGENT_SKIP_ACR"], "true") {
		p.existingAcrMode = "none"
	} else if p.existingAcrMode == "" {
		p.existingAcrMode = p.inferExistingProjectAcrMode()
	}
	switch p.existingAcrMode {
	case "none", "create":
	case "reuse-connect", "already-connected":
		if p.existingAcrEndpoint == "" || p.existingAcrResourceID == "" {
			return exterrors.Validation(
				exterrors.CodeInvalidServiceConfig,
				fmt.Sprintf("%s requires both container registry endpoint and resource ID", p.existingAcrMode),
				"re-run `azd ai agent init` to select the container registry",
			)
		}
	default:
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("AZD_FOUNDRY_ACR_MODE has unsupported value %q", p.existingAcrMode),
			"re-run `azd ai agent init` to select the container registry behavior",
		)
	}
	if p.existingAcrMode == "already-connected" && p.existingAcrConnectionName == "" {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"already-connected requires AZURE_AI_PROJECT_ACR_CONNECTION_NAME",
			"re-run `azd ai agent init` and select the existing project connection",
		)
	}
	return nil
}

func (p *FoundryProvisioningProvider) validateExistingProjectIdentity(ctx context.Context) error {
	if p.brownfieldEndpoint == "" || p.existingProjectReuseOnly {
		return nil
	}
	return p.validateProjectIdentity(ctx, p.existingProjectID, p.brownfieldEndpoint)
}

func (p *FoundryProvisioningProvider) validateExistingProjectTemplateIdentity(
	ctx context.Context, source *templateSource,
) error {
	if p.brownfieldEndpoint == "" {
		return nil
	}
	projectID, err := projectIdentityParameter(source, "projectResourceId")
	if err != nil {
		return err
	}
	endpoint, err := projectIdentityParameter(source, "projectEndpoint")
	if err != nil {
		return err
	}
	return p.validateProjectIdentity(ctx, projectID, endpoint)
}

func projectIdentityParameter(source *templateSource, name string) (string, error) {
	supplied := false
	for key, parameter := range source.parameters {
		if !strings.EqualFold(key, name) {
			continue
		}
		if supplied {
			return "", exterrors.Validation(exterrors.CodeConflictingArguments,
				fmt.Sprintf("multiple %s deployment parameters differ only by case", name),
				fmt.Sprintf("supply %s only once using the template's parameter name", name))
		}
		supplied = true
		envelope, ok := parameter.(map[string]any)
		if !ok || len(envelope) != 1 || envelope["value"] == nil {
			return "", exterrors.Validation(exterrors.CodeInvalidParameter,
				fmt.Sprintf("%s deployment parameter must use a value envelope", name),
				fmt.Sprintf("supply parameters.%s.value as a literal string", name))
		}
	}
	value, ok := parameterValue(source, name).(string)
	if !ok || strings.TrimSpace(value) == "" || strings.HasPrefix(strings.TrimSpace(value), "[") {
		return "", exterrors.Validation(exterrors.CodeInvalidParameter,
			fmt.Sprintf("%s must resolve to a non-empty literal string before provisioning", name),
			"set matching projectResourceId and projectEndpoint values in the infrastructure parameters")
	}
	return value, nil
}

func (p *FoundryProvisioningProvider) validateProjectIdentity(
	ctx context.Context, projectID, endpoint string,
) error {
	id, err := arm.ParseResourceID(projectID)
	if err != nil || id.Parent == nil || id.SubscriptionID == "" || id.ResourceGroupName == "" ||
		!strings.EqualFold(id.ResourceType.String(), "Microsoft.CognitiveServices/accounts/projects") {
		return exterrors.Validation(exterrors.CodeInvalidServiceConfig,
			"the configured project resource ID is not a Foundry project resource ID",
			"set projectResourceId to a Microsoft.CognitiveServices/accounts/projects resource ID")
	}
	if p.existingProjectID != "" && !strings.EqualFold(strings.TrimSpace(projectID), strings.TrimSpace(p.existingProjectID)) {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"projectResourceId must match the existing Foundry project selected during initialization",
			"set projectResourceId to AZURE_AI_PROJECT_ID or rerun `azd ai project add --project-id <resource-id>`",
		)
	}
	if _, err := synthesis.ValidateFoundryProjectEndpoint(endpoint); err != nil {
		return exterrors.Validation(exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("invalid existing Foundry project endpoint: %s", err),
			"set projectEndpoint to a valid Azure Foundry project endpoint")
	}
	if p.brownfieldEndpoint != "" && !sameExistingProjectEndpoint(endpoint, p.brownfieldEndpoint) {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"projectEndpoint must match the existing Foundry project selected during initialization",
			"set projectEndpoint to FOUNDRY_PROJECT_ENDPOINT or rerun `azd ai project add --project-id <resource-id>`",
		)
	}
	if err := p.ensureCredential(ctx); err != nil {
		return err
	}
	metadata, err := synthesis.LookupFoundryProject(ctx, id, p.credential, p.armClientOptions)
	if err != nil {
		if synthesis.IsFoundryProjectMetadataValidationError(err) {
			return exterrors.Validation(
				exterrors.CodeInvalidServiceConfig,
				err.Error(),
				"verify the selected Foundry project metadata and retry",
			)
		}
		return exterrors.ServiceFromAzure(err, exterrors.OpCognitiveAccountList)
	}
	if !sameExistingProjectEndpoint(endpoint, metadata.Endpoint) {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"the configured project resource ID does not identify the project configured by the endpoint",
			"set matching projectResourceId and projectEndpoint values, or rerun "+
				"`azd ai project add --project-id <resource-id>` to select the intended project",
		)
	}
	return nil
}

func (p *FoundryProvisioningProvider) inferExistingProjectAcrMode() string {
	includeAcr := false
	if p.synthResult != nil {
		includeAcr, _ = p.synthResult.Parameters["includeAcr"].(bool)
	}
	if !includeAcr || strings.EqualFold(p.virtualEnv["AZD_AGENT_SKIP_ACR"], "true") {
		return "none"
	}
	if p.existingAcrEndpoint == "" && p.existingAcrResourceID == "" {
		return "create"
	}
	if p.existingAcrConnectionName == "" {
		return "reuse-connect"
	}
	return "already-connected"
}

func foundrySynthesisError(serviceName string, err error) error {
	if local, ok := errors.AsType[*azdext.LocalError](err); ok {
		return local
	}
	if errors.Is(err, synthesis.ErrServiceNotFound) {
		return exterrors.Dependency(
			exterrors.CodeProvisioningServiceNotFound,
			fmt.Sprintf(
				"no service in azure.yaml has host in %v",
				FoundryProjectServiceHosts,
			),
			fmt.Sprintf(
				"add a service with `host: %s` to azure.yaml",
				FoundryProjectHost,
			),
		)
	}
	return exterrors.Validation(
		exterrors.CodeInvalidAzureYaml,
		fmt.Sprintf(
			"synthesize foundry project service %q: %s",
			serviceName,
			err,
		),
		"check the endpoint, deployments, and network fields "+
			"under your azure.ai.project service",
	)
}

// synthesisEnvMap pins a complete environment for template selection.
func (p *FoundryProvisioningProvider) synthesisEnvMap(ctx context.Context) (map[string]string, error) {
	if p.synthesisEnv != nil {
		return p.synthesisEnv, nil
	}
	out := map[string]string{}
	if p.azdClient != nil {
		if p.envName == "" {
			if err := p.resolveEnvName(ctx); err != nil {
				return nil, err
			}
		}
		resp, err := p.azdClient.Environment().GetValues(ctx, &azdext.GetEnvironmentRequest{Name: p.envName})
		if err != nil {
			return nil, exterrors.Dependency(
				exterrors.CodeEnvironmentValuesFailed,
				fmt.Sprintf("read azd environment %q before template selection: %s", p.envName, err),
				"verify the azd environment is accessible, then retry",
			)
		}
		for _, kv := range resp.GetKeyValues() {
			if kv != nil {
				out[kv.Key] = kv.Value
			}
		}
		out["AZURE_ENV_NAME"] = p.envName
	}
	maps.Copy(out, p.virtualEnv)
	p.synthesisEnv = out
	return out, nil
}

// warnNetworkIgnoredInBrownfield logs a warning when a service declares both
// endpoint: (brownfield) and network:. The account's network posture is fixed
// by whoever created it, so the network: block has no effect.
func warnNetworkIgnoredInBrownfield(
	rawYAML []byte,
	projectRoot string,
	svcName string,
) error {
	type svc struct {
		Endpoint string    `yaml:"endpoint,omitempty"`
		Network  yaml.Node `yaml:"network,omitempty"`
	}
	type root struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	var r root
	if err := yaml.Unmarshal(rawYAML, &r); err != nil {
		return err
	}
	values := r.Services[svcName]
	if values == nil {
		return nil
	}
	if projectRoot != "" {
		resolved, err := foundry.ResolveFileRefs(values, projectRoot)
		if err != nil {
			return err
		}
		values = resolved
	}
	data, err := yaml.Marshal(values)
	if err != nil {
		return err
	}
	var service svc
	if err := yaml.Unmarshal(data, &service); err != nil {
		return err
	}
	if strings.TrimSpace(service.Endpoint) != "" && !service.Network.IsZero() {
		log.Printf("[warn] foundry provider: service %q sets both endpoint: and network:; "+
			"network: is ignored in brownfield mode (the account's network posture is fixed)", svcName)
	}
	return nil
}

// or <module>.bicep exists under the configured layer path. Stat-only.
func (p *FoundryProvisioningProvider) onDiskTemplatePresent() bool {
	infraPath := p.onDiskInfraPath()
	module := p.onDiskModuleName()
	return fileExistsAt(filepath.Join(infraPath, module+".bicepparam")) ||
		fileExistsAt(filepath.Join(infraPath, module+".bicep"))
}

// onDiskInfraPath returns the path supplied for the active provisioning layer,
// falling back to the legacy root infra directory for older callers and tests.
func (p *FoundryProvisioningProvider) onDiskInfraPath() string {
	if p.infraPath != "" {
		return p.infraPath
	}
	return filepath.Join(p.projectPath, onDiskInfraDir)
}

// onDiskModuleName returns the active layer module or the legacy main module.
func (p *FoundryProvisioningProvider) onDiskModuleName() string {
	if p.infraModule != "" {
		return p.infraModule
	}
	return onDiskModule
}

func foundryServiceEndpointAtRoot(
	rawYAML []byte,
	projectRoot string,
	svcName string,
) (string, error) {
	type svc struct {
		Endpoint string `yaml:"endpoint,omitempty"`
	}
	type root struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	var r root
	if err := yaml.Unmarshal(rawYAML, &r); err != nil {
		return "", err
	}
	values := r.Services[svcName]
	if values == nil {
		return "", nil
	}
	if projectRoot != "" {
		resolved, err := foundry.ResolveFileRefs(
			values,
			projectRoot,
		)
		if err != nil {
			return "", err
		}
		values = resolved
	}
	var node yaml.Node
	if err := node.Encode(values); err != nil {
		return "", err
	}
	if err := synthesis.ValidateAgentHostingInputs(node, svcName); err != nil {
		return "", err
	}
	data, err := yaml.Marshal(values)
	if err != nil {
		return "", err
	}
	var service svc
	if err := yaml.Unmarshal(data, &service); err != nil {
		return "", err
	}
	return strings.TrimSpace(service.Endpoint), nil
}

func resolvedFoundryServiceEndpointAtRoot(
	rawYAML []byte,
	projectRoot string,
	svcName string,
	env map[string]string,
) (string, error) {
	return synthesis.ProjectEndpoint(rawYAML, svcName, projectRoot, env)
}

// defaultResourceGroupName returns the default resource group azd provisions
// into, matching azd's standard rg-<env> convention.
func defaultResourceGroupName(envName string) string {
	return "rg-" + envName
}

// withTenantOutput adds AZURE_TENANT_ID to provisioning outputs so azd persists
// it to the environment. Standard azd provision sets this value; the Foundry
// provider must too, otherwise downstream steps that need the tenant (e.g. the
// postdeploy hook) fail with "AZURE_TENANT_ID is not set in the environment".
// No-op until ensureCredential has resolved the tenant.
func (p *FoundryProvisioningProvider) withTenantOutput(
	outputs map[string]*azdext.ProvisioningOutputParameter,
) map[string]*azdext.ProvisioningOutputParameter {
	if outputs == nil {
		outputs = map[string]*azdext.ProvisioningOutputParameter{}
	}
	if p.tenantID != "" {
		if _, ok := outputs[envKeyTenantID]; !ok {
			outputs[envKeyTenantID] = &azdext.ProvisioningOutputParameter{Type: "string", Value: p.tenantID}
		}
	}
	return outputs
}

func (p *FoundryProvisioningProvider) normalizeOutputs(
	outputs map[string]*azdext.ProvisioningOutputParameter,
) map[string]*azdext.ProvisioningOutputParameter {
	monitoringMode := ""
	if output := outputs["AZD_FOUNDRY_MONITORING_MODE"]; output != nil {
		monitoringMode = output.Value
	}
	if p.tracksSupportingResourceGroup(monitoringMode) {
		if outputs == nil {
			outputs = map[string]*azdext.ProvisioningOutputParameter{}
		}
		if p.isLayer {
			delete(outputs, envKeyResourceGroup)
		}
		outputs[envKeyFoundryRGOwner] = &azdext.ProvisioningOutputParameter{
			Type: "string", Value: p.foundryRGOwnerID,
		}
		// Incremental deployments retain the group after setup is disabled.
		// Keep its existing ownership binding available for a later azd down.
		if resourceGroupIDMatches(p.foundryRGOwnerID, p.subID, p.rgName) {
			outputs[envKeyFoundryRG] = &azdext.ProvisioningOutputParameter{
				Type: "string", Value: p.rgName,
			}
		}
	}
	return outputs
}

func (p *FoundryProvisioningProvider) tracksSupportingResourceGroup(monitoringMode string) bool {
	return p.isLayer ||
		(p.brownfieldEndpoint == "" && p.greenfieldAcrMode == "reuse-connect") ||
		(p.brownfieldEndpoint != "" &&
			(p.existingAcrMode == "create" || monitoringMode == "create" || p.foundryRGOwnerID != ""))
}

// projectNameFromEndpoint extracts the project name from a Foundry project
// endpoint of the form https://<account>.services.ai.azure.com/api/projects/<name>.
// Returns "" when the path does not carry a project segment.
func projectNameFromEndpoint(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "projects" {
			return parts[i+1]
		}
	}
	return ""
}

func existingProjectEndpointIdentity(endpoint string) (string, string) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return "", ""
	}
	const hostSuffix = ".services.ai.azure.com"
	host := strings.ToLower(u.Hostname())
	if !strings.HasSuffix(host, hostSuffix) {
		return "", ""
	}
	return strings.TrimSuffix(host, hostSuffix), projectNameFromEndpoint(endpoint)
}

func sameExistingProjectEndpoint(a, b string) bool {
	normalizedA, errA := synthesis.ValidateFoundryProjectEndpoint(a)
	normalizedB, errB := synthesis.ValidateFoundryProjectEndpoint(b)
	if errA != nil || errB != nil {
		return false
	}
	aAccount, aProject := existingProjectEndpointIdentity(normalizedA)
	bAccount, bProject := existingProjectEndpointIdentity(normalizedB)
	return strings.EqualFold(aAccount, bAccount) && strings.EqualFold(aProject, bProject)
}

// resolveEnv pulls the env values the provider needs from azd-core. It does
// no Azure work; credentials are deferred until needed.
func (p *FoundryProvisioningProvider) resolveEnv(ctx context.Context) error {
	defer phasetelemetry.Start(ctx, phasetelemetry.ConfigurationLoading)()

	envClient := p.azdClient.Environment()

	if p.envName == "" {
		if err := p.resolveEnvName(ctx); err != nil {
			return err
		}
	}

	get := func(key string) (string, error) {
		if value := strings.TrimSpace(p.virtualEnv[key]); value != "" {
			return value, nil
		}
		resp, err := envClient.GetValue(ctx, &azdext.GetEnvRequest{
			EnvName: p.envName,
			Key:     key,
		})
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(resp.Value), nil
	}

	// A read error (env not found / corrupted / transport) is distinct from a
	// key that is simply unset: GetValue returns ("", nil) for an absent key.
	// Surface read failures; only prompt when the value is present-but-empty.
	var err error
	if p.subID, err = get(envKeySubscriptionID); err != nil {
		return exterrors.Dependency(
			exterrors.CodeEnvironmentValuesFailed,
			fmt.Sprintf("read %s from azd environment %q: %s", envKeySubscriptionID, p.envName, err),
			"verify the azd environment is accessible, then retry",
		)
	}
	if p.subID == "" {
		// Not set yet: prompt for a subscription (matching core `azd up`) and
		// persist it, instead of failing. Under `--no-prompt` this surfaces an
		// actionable "run `azd env set ...`" error so CI/scripts stay deterministic.
		if err := p.promptSubscription(ctx); err != nil {
			return err
		}
	} else if err := p.validateACRSubscription(p.subID); err != nil {
		return err
	}

	if p.location, err = get(envKeyLocation); err != nil {
		return exterrors.Dependency(
			exterrors.CodeEnvironmentValuesFailed,
			fmt.Sprintf("read %s from azd environment %q: %s", envKeyLocation, p.envName, err),
			"verify the azd environment is accessible, then retry",
		)
	}
	if p.location == "" {
		// Not set yet: prompt for a location and persist it, instead of failing.
		if err := p.promptLocation(ctx); err != nil {
			return err
		}
	}

	rgKey := envKeyResourceGroup
	if p.isLayer {
		rgKey = envKeyFoundryRG
	}
	if p.rgName, err = get(rgKey); err != nil {
		return exterrors.Dependency(
			exterrors.CodeEnvironmentValuesFailed,
			fmt.Sprintf("read %s from azd environment %q: %s", rgKey, p.envName, err),
			"verify the azd environment is accessible, then retry",
		)
	}
	if p.rgName == "" {
		// Default to rg-<env>, matching azd's standard Bicep provisioning,
		// instead of failing. The subscription-scoped template creates the
		// resource group when it doesn't exist yet. rgExplicit stays false so
		// Destroy refuses to delete a group this provider never provisioned.
		p.rgName = defaultResourceGroupName(p.envName)
		if p.isLayer {
			p.rgName += "-foundry"
		}
		log.Printf("[debug] %s not set; defaulting to %q", rgKey, p.rgName)
	} else {
		p.rgExplicit = true
	}
	if p.foundryRGOwnerID, err = get(envKeyFoundryRGOwner); err != nil {
		return exterrors.Dependency(
			exterrors.CodeEnvironmentValuesFailed,
			fmt.Sprintf("read %s from azd environment %q: %s", envKeyFoundryRGOwner, p.envName, err),
			"verify the azd environment is accessible, then retry",
		)
	}

	if p.foundryName, err = get(envKeyProjectName); err != nil {
		return exterrors.Dependency(
			exterrors.CodeEnvironmentValuesFailed,
			fmt.Sprintf("read %s from azd environment %q: %s", envKeyProjectName, p.envName, err),
			"verify the azd environment is accessible, then retry",
		)
	}
	if p.foundryName == "" {
		// Default to the azd environment name.
		p.foundryName = sanitizeFoundryName(p.envName)
		log.Printf("[debug] %s not set; defaulting to %q", envKeyProjectName, p.foundryName)
	}

	return nil
}

func (p *FoundryProvisioningProvider) resolveEnvName(ctx context.Context) error {
	name, err := p.selectedEnvironmentName(ctx)
	if err != nil {
		return exterrors.Dependency(
			exterrors.CodeEnvironmentNotFound,
			fmt.Sprintf("get current azd environment: %s", err),
			"run 'azd env new' to create an environment",
		)
	}
	p.envName = name
	return nil
}

func (p *FoundryProvisioningProvider) selectedEnvironmentName(ctx context.Context) (string, error) {
	// The host forwards -e through AZD_ENVIRONMENT; GetCurrent returns the persisted default.
	if name := strings.TrimSpace(os.Getenv("AZD_ENVIRONMENT")); name != "" {
		return name, nil
	}
	current, err := p.azdClient.Environment().GetCurrent(ctx, &azdext.EmptyRequest{})
	if err != nil {
		return "", err
	}
	name := current.GetEnvironment().GetName()
	if name == "" {
		return "", fmt.Errorf("current azd environment is empty")
	}
	return name, nil
}

// promptSubscription selects the missing subscription, like azd up.
// On-disk templates and external registries save after validation.
// Other flows persist the choice immediately.
//
// Under `--no-prompt` the azd host returns a "prompt required" error; that case
// is surfaced as an actionable Dependency error naming the env var to set so
// headless callers stay deterministic. Tenant resolution is left to
// ensureCredential, which looks up the user access tenant from the subscription.
func (p *FoundryProvisioningProvider) promptSubscription(ctx context.Context) error {
	resp, err := p.azdClient.Prompt().PromptSubscription(ctx, &azdext.PromptSubscriptionRequest{})
	if err != nil {
		if exterrors.IsCancellation(err) {
			return exterrors.Cancelled("subscription selection was cancelled")
		}
		if exterrors.IsPromptRequired(err) {
			return exterrors.Dependency(
				exterrors.CodeMissingAzureSubscription,
				fmt.Sprintf("%s is required but not set in azd environment %q", envKeySubscriptionID, p.envName),
				fmt.Sprintf("run `azd env set %s <subscription-id>`, or run interactively to pick one",
					envKeySubscriptionID),
			)
		}
		return exterrors.Dependency(
			exterrors.CodeMissingAzureSubscription,
			fmt.Sprintf("failed to select an Azure subscription: %s", err),
			"retry, or run interactively to pick one",
		)
	}

	subID := strings.TrimSpace(resp.GetSubscription().GetId())
	if subID == "" {
		return exterrors.Dependency(
			exterrors.CodeMissingAzureSubscription,
			"subscription selection returned an empty subscription id",
			fmt.Sprintf("retry, or run `azd env set %s <subscription-id>`", envKeySubscriptionID),
		)
	}
	if err := p.validateACRSubscription(subID); err != nil {
		return err
	}
	p.subID = subID
	return p.setPromptedEnv(ctx, envKeySubscriptionID, p.subID)
}

func (p *FoundryProvisioningProvider) validateACRSubscription(subID string) error {
	if p.greenfieldAcrResourceID != "" {
		if err := synthesis.ValidateACRSelector(p.greenfieldAcrResourceID, subID, ""); err != nil {
			return exterrors.Validation(
				exterrors.CodeInvalidParameter, err.Error(),
				"select the external registry's subscription, or use a registry in the selected subscription",
			)
		}
	}
	return nil
}

// promptLocation asks the user to select an Azure location when AZURE_LOCATION
// is not set, then persists the choice and updates p.location. It mirrors
// promptSubscription's cancellation and `--no-prompt` handling. The prompt is
// scoped to the resolved subscription; no region allow-list is applied, matching
// core `azd up`.
func (p *FoundryProvisioningProvider) promptLocation(ctx context.Context) error {
	resp, err := p.azdClient.Prompt().PromptLocation(ctx, &azdext.PromptLocationRequest{
		AzureContext: &azdext.AzureContext{
			Scope: &azdext.AzureScope{SubscriptionId: p.subID, TenantId: p.tenantID},
		},
	})
	if err != nil {
		if exterrors.IsCancellation(err) {
			return exterrors.Cancelled("location selection was cancelled")
		}
		if exterrors.IsPromptRequired(err) {
			return exterrors.Dependency(
				exterrors.CodeMissingAzureLocation,
				fmt.Sprintf("%s is required but not set in azd environment %q", envKeyLocation, p.envName),
				fmt.Sprintf("run `azd env set %s <region>`, or run interactively to pick one", envKeyLocation),
			)
		}
		return exterrors.Dependency(
			exterrors.CodeMissingAzureLocation,
			fmt.Sprintf("failed to select an Azure location: %s", err),
			"retry, or run interactively to pick one",
		)
	}

	location := strings.TrimSpace(resp.GetLocation().GetName())
	if location == "" {
		return exterrors.Dependency(
			exterrors.CodeMissingAzureLocation,
			"location selection returned an empty location name",
			fmt.Sprintf("retry, or run `azd env set %s <region>`", envKeyLocation),
		)
	}
	p.location = location
	return p.setPromptedEnv(ctx, envKeyLocation, p.location)
}

func (p *FoundryProvisioningProvider) setPromptedEnv(ctx context.Context, key, value string) error {
	if !p.acrDeferPromptedEnv {
		return p.setEnv(ctx, key, value)
	}
	if p.acrPromptedEnv == nil {
		p.acrPromptedEnv = map[string]string{}
	}
	p.acrPromptedEnv[key] = value
	return nil
}

func (p *FoundryProvisioningProvider) persistACRPromptedEnv(ctx context.Context) error {
	for _, key := range []string{envKeySubscriptionID, envKeyLocation} {
		if value, present := p.acrPromptedEnv[key]; present {
			if err := p.setEnv(ctx, key, value); err != nil {
				return err
			}
			delete(p.acrPromptedEnv, key)
		}
	}
	p.acrDeferPromptedEnv = false
	return nil
}

// setEnv persists a single key/value to the active azd environment.
func (p *FoundryProvisioningProvider) setEnv(ctx context.Context, key, value string) error {
	if _, err := p.azdClient.Environment().SetValue(ctx, &azdext.SetEnvRequest{
		EnvName: p.envName,
		Key:     key,
		Value:   value,
	}); err != nil {
		return fmt.Errorf("persist %s to azd environment %q: %w", key, p.envName, err)
	}
	return nil
}

// ensureCredential lazily looks up the subscription's tenant and builds the
// azd-CLI credential, caching it for subsequent calls.
func (p *FoundryProvisioningProvider) ensureCredential(ctx context.Context) error {
	if p.credential != nil {
		return nil
	}
	defer phasetelemetry.Start(ctx, phasetelemetry.CredentialAcquisition)()

	tenantResp, err := p.azdClient.Account().LookupTenant(ctx, &azdext.LookupTenantRequest{
		SubscriptionId: p.subID,
	})
	if err != nil {
		return exterrors.Auth(
			exterrors.CodeTenantLookupFailed,
			fmt.Sprintf("look up tenant for subscription %s: %s", p.subID, err),
			"run 'azd auth login' and verify access to the subscription",
		)
	}
	// Cache the tenant so Deploy/State can surface it as AZURE_TENANT_ID.
	p.tenantID = tenantResp.TenantId

	cred, err := azidentity.NewAzureDeveloperCLICredential(&azidentity.AzureDeveloperCLICredentialOptions{
		TenantID:                   tenantResp.TenantId,
		AdditionallyAllowedTenants: []string{"*"},
	})
	if err != nil {
		return exterrors.Auth(
			exterrors.CodeCredentialCreationFailed,
			fmt.Sprintf("create azd CLI credential: %s", err),
			"run 'azd auth login' to authenticate",
		)
	}
	p.credential = cred
	return nil
}

// EnsureEnv is a no-op; Initialize already verified the env values exist.
func (p *FoundryProvisioningProvider) EnsureEnv(ctx context.Context) error {
	return nil
}

// State returns the most recent deployment's outputs as the current state,
// or empty state when no deployment exists yet.
func (p *FoundryProvisioningProvider) State(
	ctx context.Context,
	options *azdext.ProvisioningStateOptions,
) (*azdext.ProvisioningStateResult, error) {
	if err := p.requireACRReuse(); err != nil {
		return nil, err
	}
	if err := p.refreshReuseOnlyDeployments(ctx); err != nil {
		return nil, err
	}
	if p.existingProjectReuseOnly {
		if err := p.resolveReuseOnlyTenant(ctx); err != nil {
			return nil, err
		}
		return &azdext.ProvisioningStateResult{State: &azdext.ProvisioningState{
			Outputs: p.existingProjectReuseOutputs(),
		}}, nil
	}
	if err := p.validateExistingProjectIdentity(ctx); err != nil {
		return nil, err
	}
	client, err := p.deploymentsClient(ctx)
	if err != nil {
		return nil, err
	}
	name := p.deploymentName()
	resp, err := client.GetAtSubscriptionScope(ctx, name, nil)
	if err != nil {
		if isNotFound(err) {
			// No deployment yet - empty state is the right answer.
			return &azdext.ProvisioningStateResult{
				State: &azdext.ProvisioningState{
					Outputs:   map[string]*azdext.ProvisioningOutputParameter{},
					Resources: []*azdext.ProvisioningResource{},
				},
			}, nil
		}
		return nil, exterrors.ServiceFromAzure(err, exterrors.OpArmDeploymentGet)
	}

	outputs := p.normalizeOutputs(p.withTenantOutput(armOutputsToProto(deploymentOutputs(resp.Properties))))
	if err := p.preserveACROutputs(ctx, outputs); err != nil {
		return nil, err
	}
	return &azdext.ProvisioningStateResult{
		State: &azdext.ProvisioningState{
			Outputs:   outputs,
			Resources: armResourcesToProto(deploymentResources(resp.Properties)),
		},
	}, nil
}

// Deploy runs an ARM deployment of the resolved template (embedded ARM JSON
// or the user's on-disk Bicep) with the appropriate parameters, streaming
// progress to the caller.
func (p *FoundryProvisioningProvider) Deploy(
	ctx context.Context,
	progress grpcbroker.ProgressFunc,
) (phaseResult0 *azdext.ProvisioningDeployResult, phaseErr error) {
	ctx, timing := phasetelemetry.Begin(ctx, phasetelemetry.Provision, phasetelemetry.Provider, phasetelemetry.Reporter(p.azdClient))
	defer func() { timing.End(ctx, phaseErr) }()

	if err := p.requireACRReuse(); err != nil {
		return nil, err
	}
	if err := p.refreshReuseOnlyDeployments(ctx); err != nil {
		return nil, err
	}
	if p.existingProjectReuseOnly {
		if err := p.resolveReuseOnlyTenant(ctx); err != nil {
			return nil, err
		}
		progress("Using existing Foundry project")
		return &azdext.ProvisioningDeployResult{Deployment: &azdext.ProvisioningDeployment{
			Outputs: p.existingProjectReuseOutputs(),
		}}, nil
	}
	if err := p.confirmProvisionWithAccountPurge(ctx); err != nil {
		return nil, err
	}
	progress("Preparing Foundry provisioning template...")

	// provision.network_mode telemetry: none | byo | managed. Lets us measure
	// secured-agent adoption and the BYO-vs-managed split.
	networkMode := synthesis.NetworkModeNone
	if p.synthResult != nil && p.synthResult.NetworkMode != "" {
		networkMode = p.synthResult.NetworkMode
	}
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("provision.network_mode", networkMode))

	src, err := p.resolveTemplateSource(ctx, progress)
	if err != nil {
		return nil, err
	}
	p.reportAgentHosting(ctx, src)
	if err := p.validateTemplate(src); err != nil {
		return nil, err
	}
	byoLocal, err := p.prepareBYOLocal(src)
	if err != nil {
		return nil, err
	}
	if err := p.validateExistingProjectTemplateIdentity(ctx, src); err != nil {
		return nil, err
	}
	if projectID, deployments := effectiveModelPolicyTarget(
		src,
		p.existingProjectID,
		p.synthResult,
	); projectID != "" && len(deployments) > 0 && !ShouldSkipModelPolicyChecks(p.synthesisEnv) {
		if err := p.ensureCredential(ctx); err != nil {
			return nil, err
		}
		if p.modelPolicyCheck != nil {
			if err := p.modelPolicyCheck(
				ctx,
				p.credential,
				projectID,
				deployments,
				p.synthesisEnv,
			); err != nil {
				return nil, err
			}
		}
	}
	if err := p.validateACRRemoteBuild(ctx, src); err != nil {
		return nil, err
	}
	if err := p.prepareBYOWithLocal(ctx, src, byoLocal, progress); err != nil {
		return nil, err
	}
	if err := p.recoverDeployedACRBinding(ctx); err != nil {
		return nil, err
	}
	if p.byoHostingEnabled && !byoLocal.standardHosting {
		if err := p.rejectFallbackBYORegistry(src); err != nil {
			return nil, err
		}
	}
	if err := p.prepareACRAccess(ctx, src); err != nil {
		return nil, err
	}
	if err := p.persistACRPromptedEnv(ctx); err != nil {
		return nil, err
	}

	parameters, err := deploymentParameters(src.parameters)
	if err != nil {
		return nil, err
	}
	dep := armdeployments.Deployment{
		Location: new(p.location),
		Properties: &armdeployments.DeploymentProperties{
			Template:   src.armTemplate,
			Parameters: parameters,
			Mode:       new(armdeployments.DeploymentModeIncremental),
		},
		Tags: map[string]*string{
			"azd-env-name":                  new(p.envName),
			"azd-provision-template-source": new(src.mode.String()),
		},
	}
	if err := p.retainManagedACREvidence(ctx, src, dep.Tags); err != nil {
		return nil, err
	}

	client, err := p.deploymentsClient(ctx)
	if err != nil {
		return nil, err
	}
	if err := p.prepareMonitoring(ctx, src, client, progress); err != nil {
		return nil, err
	}
	dep.Properties.Parameters, err = deploymentParameters(src.parameters)
	if err != nil {
		return nil, err
	}
	monitoringMode, err := monitoringParameter(src, "monitoringMode")
	if err != nil {
		return nil, err
	}
	resourceGroupExisted := false
	trackSupportingResourceGroup := p.tracksSupportingResourceGroup(monitoringMode)
	if trackSupportingResourceGroup && monitoringMode == "create" {
		group, err := monitoringParameter(src, "resourceGroupName")
		if err != nil {
			return nil, err
		}
		if group == "" {
			return nil, fmt.Errorf("monitoring creation requires the actual supporting resourceGroupName")
		}
		if p.foundryRGOwnerID != "" && !resourceGroupIDMatches(p.foundryRGOwnerID, p.subID, group) {
			return nil, fmt.Errorf("the authored monitoring graph selects a different owned supporting resource group; " +
				"retain the existing group binding or explicitly clean it up before changing groups")
		}
		p.rgName = group
	}
	if trackSupportingResourceGroup && !resourceGroupIDMatches(p.foundryRGOwnerID, p.subID, p.rgName) {
		resourceGroupExisted, err = p.resourceGroupExists(ctx)
		if err != nil {
			return nil, err
		}
	}

	name := p.deploymentName()
	progress(fmt.Sprintf("Starting ARM deployment %q...", name))

	endSubmit := phasetelemetry.Start(ctx, phasetelemetry.ResourceDeploymentSubmit)
	poller, err := client.BeginCreateOrUpdateAtSubscriptionScope(ctx, name, dep, nil)
	endSubmit()
	if err != nil {
		return nil, p.recoverDeploymentFailure(ctx, err, trackSupportingResourceGroup && !resourceGroupExisted)
	}

	endWait := phasetelemetry.Start(ctx, phasetelemetry.ResourceDeploymentWait)
	resp, err := pollWithProgress(ctx, poller, progress, "Foundry deployment in progress")
	if err != nil && p.acrPending != nil && acrRoleAssignmentConflict(err) {
		if checkErr := p.prepareACRAccess(ctx, src); checkErr != nil {
			err = errors.Join(err, checkErr)
		} else if parameterValue(src, "acrPullAssigned") == true {
			dep.Properties.Parameters, err = deploymentParameters(src.parameters)
			if err == nil {
				poller, retryErr := client.BeginCreateOrUpdateAtSubscriptionScope(ctx, name, dep, nil)
				if retryErr != nil {
					err = retryErr
				} else {
					resp, err = pollWithProgress(ctx, poller, progress, "Foundry deployment in progress")
				}
			}
		}
	}
	endWait()
	if err != nil {
		return nil, p.recoverDeploymentFailure(ctx, err, trackSupportingResourceGroup && !resourceGroupExisted)
	}

	if trackSupportingResourceGroup {
		p.foundryRGOwnerID = resolveLayerResourceGroupOwnership(
			p.foundryRGOwnerID, p.subID, p.rgName, resourceGroupExisted, resp.Properties)
		if p.foundryRGOwnerID == "" && !resourceGroupExisted {
			if err := p.persistCreatedResourceGroupOwnership(ctx); err != nil {
				return nil, err
			}
		}
	}

	outputs := p.normalizeOutputs(p.withTenantOutput(armOutputsToProto(deploymentOutputs(resp.Properties))))
	if err := p.persistACRBinding(ctx, src, outputs); err != nil {
		return nil, err
	}
	if err := p.verifyDeployedACRAccess(ctx, src); err != nil {
		return nil, err
	}
	progress("Foundry deployment complete")
	return &azdext.ProvisioningDeployResult{
		Deployment: &azdext.ProvisioningDeployment{
			Parameters: armInputsToProto(src.parameters),
			Outputs:    outputs,
		},
	}, nil
}

func (p *FoundryProvisioningProvider) recoverDeploymentFailure(
	ctx context.Context, deploymentErr error, recoverGroup bool,
) error {
	var ownershipErr error
	if recoverGroup {
		ownershipErr = p.persistCreatedResourceGroupOwnership(ctx)
	}
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	assignmentErr := p.recoverACRAssignment(recoveryCtx)
	failure := exterrors.ServiceFromAzure(deploymentErr, exterrors.OpArmDeploymentCreate)
	if recoveryErr := errors.Join(ownershipErr, assignmentErr); recoveryErr != nil {
		message := fmt.Sprintf("%s\nRecovering deployment ownership: %s", failure, recoveryErr)
		if classified, ok := errors.AsType[*azdext.ServiceError](failure); ok {
			classified.Message = message
		} else if classified, ok := errors.AsType[*azdext.LocalError](failure); ok {
			classified.Message = message
		} else {
			return errors.Join(failure, recoveryErr)
		}
	}
	return failure
}

func (p *FoundryProvisioningProvider) existingProjectReuseOutputs() map[string]*azdext.ProvisioningOutputParameter {
	return p.withTenantOutput(map[string]*azdext.ProvisioningOutputParameter{
		"AZURE_AI_PROJECT_NAME":    {Type: "string", Value: p.foundryName},
		"FOUNDRY_PROJECT_ENDPOINT": {Type: "string", Value: p.brownfieldEndpoint},
	})
}

func (p *FoundryProvisioningProvider) resolveReuseOnlyTenant(ctx context.Context) error {
	subscriptionID, err := p.envValue(ctx, envKeySubscriptionID)
	if err != nil {
		return fmt.Errorf("read %s: %w", envKeySubscriptionID, err)
	}
	if subscriptionID == "" {
		tenantID, err := p.envValue(ctx, envKeyTenantID)
		if err != nil {
			return fmt.Errorf("read %s: %w", envKeyTenantID, err)
		}
		p.tenantID = tenantID
		return nil
	}
	tenant, err := p.azdClient.Account().LookupTenant(ctx, &azdext.LookupTenantRequest{SubscriptionId: subscriptionID})
	if err != nil {
		return exterrors.Auth(
			exterrors.CodeTenantLookupFailed,
			fmt.Sprintf("look up tenant for subscription %s: %s", subscriptionID, err),
			"run 'azd auth login' and verify access to the subscription",
		)
	}
	p.tenantID = tenant.TenantId
	return nil
}

// envValue reads a single value from the active azd environment, trimmed.
func (p *FoundryProvisioningProvider) envValue(ctx context.Context, key string) (string, error) {
	if value := strings.TrimSpace(p.virtualEnv[key]); value != "" {
		return value, nil
	}
	resp, err := p.azdClient.Environment().GetValue(ctx, &azdext.GetEnvRequest{
		EnvName: p.envName,
		Key:     key,
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(resp.Value), nil
}

// resolveTemplate returns the on-disk Bicep source if present, else the
// embedded ARM JSON. Lazy: compiles on-disk Bicep on first call and caches
// the result on the provider so re-runs skip the bicep CLI.
//
// On the on-disk path the user's parameters are layered OVER host-derived
// parameters (location, project name, etc.), so azd-provided values still
// flow through for keys the user's file doesn't declare. The user wins on
// keys present in both.
func (p *FoundryProvisioningProvider) resolveTemplate(
	ctx context.Context,
	progress grpcbroker.ProgressFunc,
) (*templateSource, error) {
	src, err := p.resolveTemplateSource(ctx, progress)
	if err != nil {
		return nil, err
	}
	if err := p.validateTemplate(src); err != nil {
		return nil, err
	}
	return src, nil
}

func (p *FoundryProvisioningProvider) validateTemplate(source *templateSource) error {
	if err := p.validateBYOHostingTemplate(source); err != nil {
		return err
	}
	return p.validateACRTemplate(source)
}

func (p *FoundryProvisioningProvider) resolveTemplateSource(
	ctx context.Context,
	progress grpcbroker.ProgressFunc,
) (*templateSource, error) {
	defer phasetelemetry.Start(ctx, phasetelemetry.TemplateResolution)()

	if p.onDiskSource == nil && p.onDiskTemplatePresent() {
		progress("Compiling on-disk Bicep templates...")
		env, err := p.envValues(ctx)
		if err != nil {
			return nil, err
		}
		endCompilation := phasetelemetry.Start(ctx, phasetelemetry.TemplateCompilation)
		src, err := loadOnDiskTemplateAt(
			ctx,
			p.onDiskInfraPath(),
			p.onDiskModuleName(),
			p.bicepCli(),
			env,
		)
		endCompilation()
		if err != nil {
			return nil, err
		}
		if src == nil {
			// Raced with the user deleting the file mid-call; fall back to embedded.
			log.Printf("[debug] on-disk template disappeared between presence check and load; " +
				"falling back to embedded template")
		} else {
			p.onDiskSource = src
		}
	}

	if p.onDiskSource != nil {
		log.Printf("[debug] foundry provider: using on-disk template at %s", p.onDiskSource.sourcePath)
		hostParameters := parametersDeclaredByTemplate(p.armParameters(), p.onDiskSource.armTemplate)
		for _, name := range []string{
			"monitoringMode", "applicationInsightsResourceId", "monitoringCreateConnection", "monitoringConnectionName",
		} {
			delete(hostParameters, name)
		}
		merged := mergeParameters(p.onDiskSource.parameters, hostParameters)
		source := &templateSource{
			mode:        p.onDiskSource.mode,
			armTemplate: p.onDiskSource.armTemplate,
			parameters:  merged,
			sourcePath:  p.onDiskSource.sourcePath,
		}
		return source, nil
	}

	if p.armTemplate == nil {
		// On-disk init skips loading the embedded template.
		// If the on-disk Bicep disappeared between presence check and load there
		// is nothing to deploy; error out instead of sending an empty template.
		return nil, exterrors.Validation(
			exterrors.CodeOnDiskTemplateMissing,
			"on-disk Bicep template is no longer present and no embedded template is loaded",
			fmt.Sprintf("restore %s (or its .bicepparam file) or re-run init without --infra",
				filepath.Join(p.onDiskInfraPath(), p.onDiskModuleName()+".bicep")),
		)
	}

	parameters := p.armParameters()
	if deployments, present, err := p.projectDeployments(ctx); err != nil {
		return nil, err
	} else if present {
		parameters["deployments"] = map[string]any{"value": deployments}
	}
	src := &templateSource{
		mode:        templateModeEmbedded,
		armTemplate: p.armTemplate,
		parameters:  parameters,
	}
	return src, nil
}

func (p *FoundryProvisioningProvider) projectDeployments(
	ctx context.Context,
) ([]synthesis.Deployment, bool, error) {
	if p.azdClient == nil {
		return DecodeProjectDeployments(p.virtualEnv[ProjectDeploymentsEnvKey])
	}
	return ReadProjectDeployments(ctx, p.azdClient, p.envName)
}

// bicepCli lazily constructs the normal download-on-demand compiler.
func (p *FoundryProvisioningProvider) bicepCli() bicepCompiler {
	if p.bicepCliInstance != nil {
		return p.bicepCliInstance
	}
	p.bicepCliInstance = synthesis.NewBicepCompiler()
	return p.bicepCliInstance
}

// envValues returns the resolved name -> value map of the azd environment,
// used for ${VAR} substitution in main.parameters.json and as the env passed
// to `bicep build-params`. Initialize-resolved values are surfaced under their
// canonical names so a user's ${AZURE_LOCATION} reference works even before
// their azd env file persists them.
func (p *FoundryProvisioningProvider) envValues(ctx context.Context) (map[string]string, error) {
	env, err := p.synthesisEnvMap(ctx)
	if err != nil {
		return nil, err
	}
	out := maps.Clone(env)
	out[envKeySubscriptionID] = p.subID
	out[envKeyLocation] = p.location
	out[envKeyResourceGroup] = p.rgName
	out[envKeyFoundryRG] = p.rgName
	out[envKeyProjectName] = p.foundryName
	return out, nil
}

// Preview runs an ARM what-if against the resolved template (same template
// and parameter selection as Deploy, but read-only). It returns a structured
// diff in ProvisioningPreviewResult.Summary AND emits that summary via the
// progress callback, because azd-core's extension preview adapter currently
// drops the Summary field. The progress emission becomes redundant once the
// core proto exposes the change set.
//
// What-if runs at subscription scope so it works without creating the resource
// group first; the group appears in the change set as a Create.
//
// Inline what-if failures (HTTP 200 with Properties.Error populated) are
// surfaced as CodeArmWhatIfFailed; without that check ARM preflight failures
// would silently look like "0 changes".
func (p *FoundryProvisioningProvider) Preview(
	ctx context.Context,
	progress grpcbroker.ProgressFunc,
) (*azdext.ProvisioningPreviewResult, error) {
	if err := p.requireACRReuse(); err != nil {
		return nil, err
	}
	if err := p.refreshReuseOnlyDeployments(ctx); err != nil {
		return nil, err
	}
	if p.existingProjectReuseOnly {
		progress("Using existing Foundry project; nothing to provision")
		return &azdext.ProvisioningPreviewResult{
			Preview: &azdext.ProvisioningDeploymentPreview{},
		}, nil
	}
	progress("Computing deployment plan...")

	src, err := p.resolveTemplate(ctx, progress)
	if err != nil {
		return nil, err
	}
	byoLocal, err := p.prepareBYOLocal(src)
	if err != nil {
		return nil, err
	}
	if err := p.validateExistingProjectTemplateIdentity(ctx, src); err != nil {
		return nil, err
	}
	if err := p.prepareBYOWithLocal(ctx, src, byoLocal, progress); err != nil {
		return nil, err
	}
	fallbackBYO := p.byoHostingEnabled && !byoLocal.standardHosting
	reuseACR := p.greenfieldAcrMode == "reuse-connect"
	if fallbackBYO || reuseACR {
		purpose := acrRecoveryProvision
		if fallbackBYO {
			purpose = acrRecoveryFallbackPreview
		}
		if err := p.recoverACRBinding(ctx, purpose); err != nil {
			return nil, err
		}
	}
	if fallbackBYO {
		if err := p.rejectFallbackBYORegistry(src); err != nil {
			return nil, err
		}
	}
	if reuseACR {
		if err := p.validateACRTemplate(src); err != nil {
			return nil, err
		}
	}
	if _, err := p.planACRAccess(ctx, src); err != nil {
		return nil, err
	}

	parameters, err := deploymentParameters(src.parameters)
	if err != nil {
		return nil, err
	}
	client, err := p.deploymentsClient(ctx)
	if err != nil {
		return nil, err
	}

	if err := p.prepareMonitoring(ctx, src, client, progress); err != nil {
		return nil, err
	}
	parameters, err = deploymentParameters(src.parameters)
	if err != nil {
		return nil, err
	}

	whatIf := armdeployments.DeploymentWhatIf{
		Location: new(p.location),
		Properties: &armdeployments.DeploymentWhatIfProperties{
			Template:   src.armTemplate,
			Parameters: parameters,
			Mode:       new(armdeployments.DeploymentModeIncremental),
		},
	}

	poller, err := client.BeginWhatIfAtSubscriptionScope(ctx, p.deploymentName(), whatIf, nil)
	if err != nil {
		return nil, exterrors.ServiceFromAzure(err, exterrors.OpArmDeploymentWhatIf)
	}

	resp, err := pollWithProgress(ctx, poller, progress, "What-if analysis in progress")
	if err != nil {
		return nil, exterrors.ServiceFromAzure(err, exterrors.OpArmDeploymentWhatIf)
	}

	// Inline what-if failure: ARM returns HTTP 200 but populates Properties.Error.
	if err := whatIfFailure(resp.WhatIfOperationResult); err != nil {
		return nil, err
	}

	// Summary is kept for diagnostics/telemetry; the core preview UX renders
	// the structured Changes (colored per change type).
	return &azdext.ProvisioningPreviewResult{
		Preview: &azdext.ProvisioningDeploymentPreview{
			Summary: summarizeWhatIf(resp.WhatIfOperationResult),
			Changes: whatIfChanges(resp.WhatIfOperationResult),
		},
	}, nil
}

// Destroy tears down the Foundry deployment.
//
//   - Force == false (default): prompt the user for confirmation before
//     deleting, mirroring the built-in bicep provider. Under --no-prompt (or
//     with no azd host attached) there is nothing to prompt, so deletion falls
//     back to requiring an explicit --force choice via a structured error.
//   - A named infra.layers entry uses its isolated Foundry resource group, so
//     teardown cannot remove resources owned by sibling layers.
//   - Force == true on the legacy root provider: delete every model deployment
//     under the resource group's
//     Cognitive Services accounts, then delete the resource group (Foundry
//     account, project, and any ACR). Deployments must go first: Azure refuses
//     to delete an account that still has them, which would roll the RG delete
//     back. Idempotent: a missing RG is a no-op success.
//   - A BYO AKS account whose hosting-management identity is in the target
//     resource group has its projects and account deleted explicitly, with
//     completion polling, before resource-group deletion removes the identity.
//   - Purge == true: in addition to deleting the RG, purge each soft-deleted
//     Cognitive Services account that was inside it. Without --purge the
//     account stays soft-deleted and Azure refuses to re-create one with the
//     same name until the soft-delete retention expires (~48h), causing the
//     next `azd provision` to fail with FlagMustBeSetForRestore. Mirrors the
//     built-in bicep provider's purge flow: enumerate live accounts BEFORE
//     RG delete (capturing name+location), delete the RG (which soft-deletes
//     them), then purge each via DeletedAccountsClient.
//
// Hard-fails on purge errors: if the user asked to purge and we can't, the
// silent alternative is to leave a leftover that reproduces this same bug
// on the next provision. BYO AKS ordered deletion saves the account purge scope
// before deleting Projects or accounts, so retries can also purge accounts that
// are no longer live, including after the resource group has gone.
func (p *FoundryProvisioningProvider) Destroy(
	ctx context.Context,
	options *azdext.ProvisioningDestroyOptions,
	progress grpcbroker.ProgressFunc,
) (*azdext.ProvisioningDestroyResult, error) {
	p.teardownDeployment = ""
	if err := p.requireACRReuse(); err != nil {
		return nil, err
	}
	if p.brownfieldEndpoint == "" {
		if err := p.loadAccountPurge(ctx); err != nil {
			return nil, err
		}
	} else {
		p.accountPurge = nil
	}
	if p.brownfieldEndpoint != "" {
		progress("Warning: Agents in the existing Foundry project are left in place. " +
			"Delete them in the Foundry portal, or use `azd ai agent delete \"<service-name>\" --force` " +
			"for a service deployed by azd.")
		if p.existingProjectReuseOnly {
			progress("Existing Foundry project is not owned by azd; leaving it in place")
			return &azdext.ProvisioningDestroyResult{}, nil
		}
		mode := p.existingProjectAcrMode(ctx)
		if (mode == "none" || mode == "already-connected") && p.foundryRGOwnerID == "" {
			progress("Existing Foundry project resources are not owned by azd; leaving them in place")
			return &azdext.ProvisioningDestroyResult{}, nil
		}
		if mode != "create" && p.foundryRGOwnerID == "" {
			return nil, exterrors.Validation(
				exterrors.CodeInvalidServiceConfig,
				"azd down cannot safely remove resources created inside an existing Foundry project",
				"remove the model deployments and the registry connection added to the existing project explicitly",
			)
		}
		// Only the ownership-tracked adjunct resource group can be deleted safely.
		// The reused Foundry project and its children remain user-owned.
		p.isLayer = true
	}

	recordedGroupMissing := false
	if p.accountPurge != nil {
		if err := p.ensureCredential(ctx); err != nil {
			return nil, err
		}
		exists, err := p.resourceGroupExists(ctx)
		if err != nil {
			return nil, err
		}
		recordedGroupMissing = !exists
	}
	if recordedGroupMissing && p.acrBinding == nil && p.accountPurge.ACRBinding != nil {
		p.acrBinding = p.accountPurge.ACRBinding
		p.acrBindingRecovered = true
	}
	if p.brownfieldEndpoint == "" {
		mode, recorded, err := synthesis.ResolveGreenfieldACRSelection(synthesis.Input{
			RawAzureYAML: p.projectYAML, Env: p.synthesisEnv, ResourceGroupName: p.rgName, ACRBinding: p.acrBinding,
		})
		if err != nil {
			return nil, err
		}
		if mode == "reuse-connect" && recorded != "" {
			if scopeErr := p.validateACRTeardownScopes(recorded, p.rgName); scopeErr != nil {
				if p.acrBinding != nil ||
					p.synthesisEnv["AZD_FOUNDRY_ACR_MODE"] == "reuse-connect" {
					return nil, scopeErr
				}
				// Legacy ownership needs deployed creation proof.
				if err := p.recoverACRBinding(ctx, acrRecoveryDestroy); err != nil {
					return nil, err
				}
				if p.acrBinding == nil || p.acrBinding.Mode != "create" {
					return nil, scopeErr
				}
				mode = "create"
			}
		}
		if p.acrPending != nil {
			if err := p.validateACRTeardownScopes(p.acrPending.RegistryResourceID, p.rgName); err != nil {
				return nil, err
			}
		}
		if mode == "create" && recorded != "" {
			if err := p.recoverACRBinding(ctx, acrRecoveryDestroy); err != nil {
				return nil, err
			}
			if err := p.validateACRCreateBinding(recorded); err != nil {
				return nil, err
			}
		}
	}

	// Fail closed when the active resource-group key was never set: rgName is the rg-<env>
	// default the provider made up, not a group it provisioned. Deleting it could
	// wipe an unrelated group that happens to match a common env name like "dev".
	// Check this before prompting so we never ask the user to confirm a deletion
	// we are going to refuse anyway.
	if !p.rgExplicit && resourceGroupIDMatches(p.foundryRGOwnerID, p.subID, p.rgName) {
		if err := p.verifyLayerResourceGroupAzureOwnership(ctx); err != nil {
			return nil, err
		}
		p.rgExplicit = true
	}
	if !p.rgExplicit {
		if p.accountPurge == nil && (p.acrPending != nil || p.acrBinding != nil) {
			return p.destroyOrphanACRAccess(ctx, options)
		}
		rgKey := envKeyResourceGroup
		if p.isLayer {
			rgKey = envKeyFoundryRG
		}
		return nil, exterrors.Validation(
			exterrors.CodeMissingResourceGroup,
			fmt.Sprintf("%s is not set, so this provider has no record of a resource group "+
				"it provisioned; refusing to delete the assumed default %q", rgKey, p.rgName),
			fmt.Sprintf("set the group to delete with `azd env set %s <name>` if it was provisioned here",
				rgKey),
		)
	}
	if p.isLayer {
		if err := verifyLayerResourceGroupOwnership(p.foundryRGOwnerID, p.subID, p.rgName); err != nil {
			if p.accountPurge == nil && (p.acrPending != nil || p.acrBinding != nil) {
				return p.destroyOrphanACRAccess(ctx, options)
			}
			return nil, err
		}
		if err := p.verifyLayerResourceGroupAzureOwnership(ctx); err != nil {
			return nil, err
		}
	}

	if !options.GetForce() {
		confirmed, err := p.confirmDestroy(ctx)
		if err != nil {
			return nil, err
		}
		if !confirmed {
			return nil, exterrors.Cancelled("destroy cancelled")
		}
	}
	if err := p.ensureCredential(ctx); err != nil {
		return nil, err
	}
	if recordedGroupMissing {
		if err := p.persistAccountPurge(ctx, nil); err != nil {
			return nil, err
		}
		if err := p.cleanupACRAccess(ctx); err != nil {
			return nil, err
		}
		return p.completeAccountCleanup(ctx, options, progress, p.recordedPurgeAccounts())
	}
	existingProjectMissing := false
	if err := p.validateExistingProjectIdentity(ctx); err != nil {
		if !isNotFound(err) {
			return nil, err
		}
		existingProjectMissing = true
		progress("Existing Foundry project or account was not found; leaving project connections untouched")
	}
	if err := p.recoverACRBinding(ctx, acrRecoveryDestroy); err != nil {
		return nil, err
	}
	if err := p.cleanupACRAccess(ctx); err != nil {
		return nil, err
	}
	if p.brownfieldEndpoint != "" && !existingProjectMissing {
		if p.existingAcrMode == "create" {
			if err := p.deleteExistingProjectAcrConnection(ctx, progress); err != nil {
				return nil, err
			}
		}
	}
	factory, err := resources.NewClientFactory(p.subID, p.credential, p.armClientOptions)
	if err != nil {
		return nil, exterrors.Internal(
			exterrors.CodeAzdClientFailed,
			fmt.Sprintf("create armresources client: %s", err),
		)
	}
	rgClient := factory.NewResourceGroupsClient()

	// Enumerate the live Cognitive Services accounts in the RG up front. We
	// need them for two reasons: (1) Azure refuses to delete an account that
	// still has model deployments, so those must be removed before the RG
	// delete; (2) once the RG is gone only DeletedAccountsClient can see the
	// accounts, so --purge must capture name+location now. Returns nil if the
	// RG is already gone (the BeginDelete below handles the idempotent no-op).
	accounts, err := p.listAccountsInRG(ctx, progress)
	if err != nil {
		return nil, err
	}
	if p.accountPurge != nil {
		if err := p.persistAccountPurge(ctx, accounts); err != nil {
			return nil, err
		}
	}

	// Delete model deployments before the RG delete; otherwise the account
	// delete fails with CannotDeleteAccountWithDeployments and rolls the
	// whole RG deletion back.
	if err := p.deleteModelDeployments(ctx, progress, accounts); err != nil {
		return nil, err
	}

	var toPurge []purgeableAccount
	if options.GetPurge() {
		toPurge = collectPurgeableAccounts(accounts)
	}

	resourceClient := factory.NewClient()
	aksTargets, err := p.planAccountsBeforeHostingIdentities(ctx, accounts, resourceClient)
	if err != nil {
		return nil, err
	}

	// Finish fallible ARM prerequisites before deleting agents, while the
	// Foundry projects, accounts, and hosting identities are still available.
	p.cleanupProjectAgents(ctx, accounts, aksTargets, progress)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := p.deleteAccountsBeforeHostingIdentities(ctx, progress, aksTargets, resourceClient); err != nil {
		return nil, err
	}
	if p.accountPurge != nil {
		toPurge = p.recordedPurgeAccounts()
	}

	progress(fmt.Sprintf("Deleting resource group %s...", p.rgName))
	poller, err := rgClient.BeginDelete(ctx, p.rgName, nil)
	if err != nil {
		if isNotFound(err) {
			if p.accountPurge != nil {
				return p.completeAccountCleanup(ctx, options, progress, toPurge)
			}
			// Already gone; treat as success so re-runs are idempotent. If
			// --purge was requested but the RG never existed there's nothing
			// to purge (we never enumerated anything). A soft-deleted
			// account from a prior incomplete cleanup is out of scope --
			// the user can purge it manually via `az cognitiveservices
			// account purge`.
			return p.completeDestroy(ctx)
		}
		return nil, exterrors.ServiceFromAzure(err, exterrors.OpResourceGroupDelete)
	}
	if _, err := pollWithProgress(ctx, poller, progress,
		fmt.Sprintf("Deleting resource group %s (this can take several minutes)", p.rgName),
	); err != nil {
		return nil, exterrors.ServiceFromAzure(err, exterrors.OpResourceGroupDelete)
	}

	// After the RG is gone the accounts are in the soft-deleted state.
	// Purge each one so the next `azd provision` can re-use the same name.
	return p.completeAccountCleanup(ctx, options, progress, toPurge)
}

func (p *FoundryProvisioningProvider) deleteExistingProjectAcrConnection(
	ctx context.Context,
	progress grpcbroker.ProgressFunc,
) error {
	acrID, err := arm.ParseResourceID(p.existingAcrResourceID)
	if err != nil || acrID.ResourceType.String() != "Microsoft.ContainerRegistry/registries" ||
		!strings.EqualFold(acrID.SubscriptionID, p.subID) ||
		!strings.EqualFold(acrID.ResourceGroupName, p.rgName) || acrID.Name == "" {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"AZURE_CONTAINER_REGISTRY_RESOURCE_ID does not identify a registry in the azd-owned resource group",
			"re-run `azd provision` to restore the create-mode registry state",
		)
	}
	expectedConnectionName := acrID.Name + "-conn"
	connectionName := strings.TrimSpace(p.existingAcrConnectionName)
	if connectionName != "" && !strings.EqualFold(connectionName, expectedConnectionName) {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"AZURE_AI_PROJECT_ACR_CONNECTION_NAME does not match the azd-created container registry",
			"re-run `azd provision` to restore the create-mode registry connection state",
		)
	}
	connectionName = expectedConnectionName
	projectID, err := arm.ParseResourceID(p.existingProjectID)
	if err != nil || projectID.Parent == nil {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"AZURE_AI_PROJECT_ID is not a valid Foundry project resource ID",
			"re-run `azd ai agent init` against the configured existing project",
		)
	}
	client, err := armcognitiveservices.NewProjectConnectionsClient(projectID.SubscriptionID, p.credential, p.armClientOptions)
	if err != nil {
		return exterrors.Internal(
			exterrors.CodeAzdClientFailed,
			fmt.Sprintf("create Foundry project connections client: %s", err),
		)
	}
	connection, err := client.Get(
		ctx,
		projectID.ResourceGroupName,
		projectID.Parent.Name,
		projectID.Name,
		connectionName,
		nil,
	)
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return exterrors.ServiceFromAzure(err, exterrors.OpProjectConnectionGet)
	}
	properties := connection.Properties.GetConnectionPropertiesV2()
	resourceID := ""
	if properties != nil && properties.Metadata != nil && properties.Metadata["ResourceId"] != nil {
		resourceID = *properties.Metadata["ResourceId"]
	}
	if properties == nil || properties.Category == nil ||
		*properties.Category != armcognitiveservices.ConnectionCategoryContainerRegistry ||
		properties.AuthType == nil ||
		*properties.AuthType != armcognitiveservices.ConnectionAuthTypeManagedIdentity ||
		properties.Target == nil ||
		!strings.EqualFold(strings.TrimSpace(*properties.Target), strings.TrimSpace(p.existingAcrEndpoint)) ||
		!strings.EqualFold(strings.TrimSpace(resourceID), acrID.String()) {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("Foundry project connection %q no longer references the azd-created registry", connectionName),
			"remove or rename the replacement connection, then retry cleanup",
		)
	}
	progress(fmt.Sprintf("Deleting Foundry project connection %s...", connectionName))
	_, err = client.Delete(
		ctx,
		projectID.ResourceGroupName,
		projectID.Parent.Name,
		projectID.Name,
		connectionName,
		nil,
	)
	if err != nil && !isNotFound(err) {
		return exterrors.ServiceFromAzure(err, exterrors.OpProjectConnectionDelete)
	}
	return nil
}

func (p *FoundryProvisioningProvider) destroyResult() *azdext.ProvisioningDestroyResult {
	if p.brownfieldEndpoint != "" {
		return &azdext.ProvisioningDestroyResult{InvalidatedEnvKeys: []string{
			"AZURE_CONTAINER_REGISTRY_ENDPOINT",
			"AZURE_CONTAINER_REGISTRY_RESOURCE_ID",
			"AZURE_AI_PROJECT_ACR_CONNECTION_NAME",
			"AZURE_FOUNDRY_RESOURCE_GROUP",
			"AZD_FOUNDRY_ACR_MODE",
			"AZD_FOUNDRY_ACR_PULL_ASSIGNED",
			envKeyFoundryRGOwner,
		}}
	}
	result := invalidatedEnvKeysResult()
	if p.greenfieldAcrMode == "reuse-connect" ||
		(p.greenfieldAcrMode == "none" && p.synthesisEnv["AZURE_CONTAINER_REGISTRY_RESOURCE_ID"] != "") {
		result.InvalidatedEnvKeys = slices.DeleteFunc(result.InvalidatedEnvKeys, func(key string) bool {
			return key == "AZURE_CONTAINER_REGISTRY_RESOURCE_ID"
		})
	}
	return result
}

// confirmDestroy asks the user to confirm resource-group deletion when the
// caller didn't pass --force. It mirrors the built-in bicep provider, which
// prompts instead of hard-failing.
//
// Fails closed in the non-interactive cases so we never silently delete:
//   - No azd host attached (azdClient == nil): return the actionable
//     CodeDestroyRequiresForce error.
//   - Under `--no-prompt`, AZD_NO_PROMPT is propagated to the extension. Check
//     it before prompting because the host returns the request's default value
//     instead of a "prompt required" error when one is supplied.
//   - A host that does return "prompt required" is handled as a compatibility
//     fallback and surfaces the same CodeDestroyRequiresForce error.
//
// A user cancellation (Ctrl-C) or an explicit "no" both return (false, nil) so
// the caller reports a clean cancellation rather than an error.
func (p *FoundryProvisioningProvider) confirmDestroy(ctx context.Context) (bool, error) {
	target := fmt.Sprintf("resource group %q and all resources inside it", p.rgName)
	if p.brownfieldEndpoint != "" {
		target += " plus its azd-created Container Registry and monitoring connections inside the existing Foundry project"
	} else {
		target += ", including eligible Foundry agents and their active hosted agent sessions"
	}
	forceRequired := exterrors.Validation(
		exterrors.CodeDestroyRequiresForce,
		fmt.Sprintf("microsoft.foundry destroy will delete %s; no interactive prompt is available, "+
			"so --force is required", target),
		"re-run with `azd down --force` (add `--purge` to also purge "+
			"soft-deleted Cognitive Services accounts)",
	)

	if p.azdClient == nil {
		return false, forceRequired
	}
	if azdext.DetectInteractive().NoPrompt {
		return false, forceRequired
	}

	resp, err := p.azdClient.Prompt().Confirm(ctx, &azdext.ConfirmRequest{
		Options: &azdext.ConfirmOptions{
			Message: fmt.Sprintf(
				"microsoft.foundry will delete %s. Are you sure you want to continue?", target),
			DefaultValue: new(false),
		},
	})
	if err != nil {
		if exterrors.IsCancellation(err) {
			return false, nil
		}
		if exterrors.IsPromptRequired(err) {
			return false, forceRequired
		}
		return false, fmt.Errorf("prompting for destroy confirmation: %w", err)
	}

	return resp.GetValue(), nil
}

// soft-deleted Cognitive Services account: its name and the location it
// was created in (the soft-delete record is keyed by location, not by
// resource group alone).
type purgeableAccount struct {
	resourceID string
	name       string
	location   string
}

// collectPurgeableAccounts filters live Cognitive Services account models
// down to the {resource ID, name, location} needed for a post-RG-delete purge.
// Entries with a nil Name or Location are skipped (defensive against
// partial SDK responses); duplicates are not de-duplicated since the SDK
// list-by-RG call doesn't return them.
//
// Pure helper for unit testing -- the live pager call lives in Destroy.
func collectPurgeableAccounts(accounts []*armcognitiveservices.Account) []purgeableAccount {
	out := make([]purgeableAccount, 0, len(accounts))
	for _, a := range accounts {
		if a == nil || a.Name == nil || a.Location == nil {
			continue
		}
		account := purgeableAccount{name: *a.Name, location: *a.Location}
		if a.ID != nil {
			account.resourceID = *a.ID
		}
		out = append(out, account)
	}
	return out
}

// listAccountsInRG enumerates the live Cognitive Services accounts in the
// configured resource group via the SDK pager. Returns nil with no error if
// the RG doesn't exist (the not-found path is handled by the caller's later
// BeginDelete short-circuit). The result feeds both deployment deletion and,
// when --purge is set, the post-delete purge.
func (p *FoundryProvisioningProvider) listAccountsInRG(
	ctx context.Context,
	progress grpcbroker.ProgressFunc,
) ([]*armcognitiveservices.Account, error) {
	accountsClient, err := armcognitiveservices.NewAccountsClient(p.subID, p.credential, p.armClientOptions)
	if err != nil {
		return nil, exterrors.Internal(
			exterrors.CodeAzdClientFailed,
			fmt.Sprintf("create armcognitiveservices client: %s", err),
		)
	}

	progress(fmt.Sprintf("Listing Cognitive Services accounts in %s...", p.rgName))

	var accounts []*armcognitiveservices.Account
	pager := accountsClient.NewListByResourceGroupPager(p.rgName, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			if isNotFound(err) {
				// RG missing: nothing to enumerate; the BeginDelete path
				// will handle the idempotent no-op success.
				return nil, nil
			}
			return nil, exterrors.ServiceFromAzure(err, exterrors.OpCognitiveAccountList)
		}
		accounts = append(accounts, page.Value...)
	}

	return accounts, nil
}

// deleteModelDeployments removes every model deployment under each account so
// the subsequent resource-group delete can delete the accounts. Azure rejects
// deleting a Cognitive Services account that still has deployments
// (CannotDeleteAccountWithDeployments), which otherwise rolls back the entire
// RG deletion. No-op when there are no accounts/deployments; hard-fails on the
// first error so a stuck deployment surfaces instead of a confusing RG-delete
// rollback later.
func (p *FoundryProvisioningProvider) deleteModelDeployments(
	ctx context.Context,
	progress grpcbroker.ProgressFunc,
	accounts []*armcognitiveservices.Account,
) error {
	if len(accounts) == 0 {
		return nil
	}

	deploymentsClient, err := armcognitiveservices.NewDeploymentsClient(p.subID, p.credential, p.armClientOptions)
	if err != nil {
		return exterrors.Internal(
			exterrors.CodeAzdClientFailed,
			fmt.Sprintf("create armcognitiveservices deployments client: %s", err),
		)
	}

	for _, account := range accounts {
		if account == nil || account.Name == nil {
			continue
		}
		accountName := *account.Name

		pager := deploymentsClient.NewListPager(p.rgName, accountName, nil)
		for pager.More() {
			page, err := pager.NextPage(ctx)
			if err != nil {
				return exterrors.ServiceFromAzure(err, exterrors.OpCognitiveDeploymentList)
			}
			for _, deployment := range page.Value {
				if deployment == nil || deployment.Name == nil {
					continue
				}
				name := *deployment.Name
				progress(fmt.Sprintf("Deleting model deployment %s on %s...", name, accountName))
				poller, err := deploymentsClient.BeginDelete(ctx, p.rgName, accountName, name, nil)
				if err != nil {
					return exterrors.ServiceFromAzure(err, exterrors.OpCognitiveDeploymentDelete)
				}
				if _, err := pollWithProgress(ctx, poller, progress,
					fmt.Sprintf("Deleting model deployment %s (this can take a minute)", name),
				); err != nil {
					return exterrors.ServiceFromAzure(err, exterrors.OpCognitiveDeploymentDelete)
				}
			}
		}
	}
	return nil
}

const aksTeardownAPIVersion = "2026-07-15-preview"

type aksAccountDeleteTarget struct {
	account  *arm.ResourceID
	projects []*arm.ResourceID
}

func (p *FoundryProvisioningProvider) planAccountsBeforeHostingIdentities(
	ctx context.Context,
	accounts []*armcognitiveservices.Account,
	resourceClient *resources.Client,
) ([]aksAccountDeleteTarget, error) {
	if p.brownfieldEndpoint != "" {
		return nil, nil
	}
	const identityType = "Microsoft.ManagedIdentity/userAssignedIdentities"
	type hostingConfiguration struct {
		HostingType                         string `json:"hostingType"`
		HostingManagementIdentityResourceID string `json:"hostingManagementIdentityResourceId"`
	}
	var targets []aksAccountDeleteTarget
	for _, account := range accounts {
		if account == nil || account.Kind == nil || !strings.EqualFold(*account.Kind, "AIServices") ||
			account.Identity == nil {
			continue
		}
		// The hosting identity must be assigned to the account. Use the live
		// identity IDs to avoid preview reads for accounts without a same-group identity.
		sameGroupIdentity := false
		for resourceID := range account.Identity.UserAssignedIdentities {
			id, err := arm.ParseResourceID(resourceID)
			if err == nil && strings.EqualFold(id.ResourceType.String(), identityType) &&
				strings.EqualFold(id.SubscriptionID, p.subID) && strings.EqualFold(id.ResourceGroupName, p.rgName) {
				sameGroupIdentity = true
				break
			}
		}
		if !sameGroupIdentity {
			continue
		}
		if account.ID == nil {
			return nil, exterrors.Internal(exterrors.CodeInvalidServiceConfig,
				"listed Foundry account is missing its resource ID")
		}
		accountID, err := arm.ParseResourceID(*account.ID)
		if err != nil || !strings.EqualFold(accountID.ResourceType.String(), "Microsoft.CognitiveServices/accounts") ||
			!strings.EqualFold(accountID.SubscriptionID, p.subID) ||
			!strings.EqualFold(accountID.ResourceGroupName, p.rgName) || accountID.Name == "" {
			return nil, exterrors.Internal(exterrors.CodeInvalidServiceConfig,
				"listed Foundry account does not identify an account in the target resource group")
		}
		// The typed Cognitive Services SDK does not expose agentHostingConfigurations.
		response, err := resourceClient.GetByID(ctx, accountID.String(), aksTeardownAPIVersion, nil)
		if err != nil {
			if isNotFound(err) {
				continue
			}
			return nil, exterrors.ServiceFromAzure(err, exterrors.OpCognitiveAccountGet)
		}
		if response.Properties == nil {
			return nil, exterrors.Internal(exterrors.OpCognitiveAccountGet,
				"Foundry account properties are missing; cannot inspect AKS hosting")
		}
		data, err := json.Marshal(response.Properties)
		if err != nil {
			return nil, exterrors.Internal(exterrors.OpCognitiveAccountGet,
				fmt.Sprintf("encode Foundry account properties: %s", err))
		}
		var properties struct {
			AgentHostingConfigurations []hostingConfiguration `json:"agentHostingConfigurations"`
		}
		if err := json.Unmarshal(data, &properties); err != nil {
			return nil, exterrors.Internal(exterrors.OpCognitiveAccountGet,
				fmt.Sprintf("decode Foundry account hosting: %s", err))
		}
		sameGroupHosting := false
		for _, config := range properties.AgentHostingConfigurations {
			if !strings.EqualFold(config.HostingType, "ManagedCluster") {
				continue
			}
			id, err := arm.ParseResourceID(config.HostingManagementIdentityResourceID)
			if err != nil || !strings.EqualFold(id.ResourceType.String(), identityType) ||
				id.SubscriptionID == "" || id.ResourceGroupName == "" || id.Name == "" {
				return nil, exterrors.Internal(exterrors.OpCognitiveAccountGet,
					"Foundry AKS hosting configuration is missing a valid hosting-management identity resource ID")
			}
			sameGroupHosting = sameGroupHosting ||
				strings.EqualFold(id.SubscriptionID, p.subID) && strings.EqualFold(id.ResourceGroupName, p.rgName)
		}
		if !sameGroupHosting {
			continue
		}
		if account.Name == nil || account.Location == nil {
			return nil, exterrors.Internal(exterrors.CodeInvalidServiceConfig,
				"listed BYO AKS account is missing its name or location; cannot save purge recovery state")
		}
		projectsClient, err := armcognitiveservices.NewProjectsClient(p.subID, p.credential, p.armClientOptions)
		if err != nil {
			return nil, exterrors.Internal(exterrors.CodeAzdClientFailed,
				fmt.Sprintf("create Foundry projects client: %s", err))
		}
		target := aksAccountDeleteTarget{account: accountID}
		pager := projectsClient.NewListPager(p.rgName, accountID.Name, nil)
		for pager.More() {
			page, err := pager.NextPage(ctx)
			if err != nil {
				return nil, exterrors.ServiceFromAzure(err, exterrors.OpCognitiveProjectList)
			}
			for _, project := range page.Value {
				if project == nil || project.ID == nil {
					return nil, exterrors.Internal(exterrors.CodeInvalidServiceConfig,
						"listed Foundry project is missing its resource ID")
				}
				projectID, err := arm.ParseResourceID(*project.ID)
				if err != nil || projectID.Parent == nil ||
					!strings.EqualFold(projectID.ResourceType.String(), "Microsoft.CognitiveServices/accounts/projects") ||
					!strings.EqualFold(projectID.Parent.String(), accountID.String()) || projectID.Name == "" {
					return nil, exterrors.Internal(exterrors.CodeInvalidServiceConfig,
						"listed Foundry project does not belong to the account being deleted")
				}
				target.projects = append(target.projects, projectID)
			}
		}
		targets = append(targets, target)
	}
	if len(targets) != 0 {
		if err := p.persistAccountPurge(ctx, accounts); err != nil {
			return nil, err
		}
	}
	return targets, nil
}

func (p *FoundryProvisioningProvider) deleteAccountsBeforeHostingIdentities(
	ctx context.Context,
	progress grpcbroker.ProgressFunc,
	targets []aksAccountDeleteTarget,
	resourceClient *resources.Client,
) error {
	for _, target := range targets {
		// Wait for each project rather than relying on account deletion to cascade.
		for _, projectID := range target.projects {
			progress(fmt.Sprintf("Deleting Foundry project %s on %s...", projectID.Name, target.account.Name))
			poller, err := resourceClient.BeginDeleteByID(ctx, projectID.String(), aksTeardownAPIVersion, nil)
			if err != nil {
				if isNotFound(err) {
					continue
				}
				return exterrors.ServiceFromAzure(err, exterrors.OpCognitiveProjectDelete)
			}
			if _, err := pollWithProgress(ctx, poller, progress,
				fmt.Sprintf("Deleting Foundry project %s (this can take several minutes)", projectID.Name),
			); err != nil {
				return exterrors.ServiceFromAzure(err, exterrors.OpCognitiveProjectDelete)
			}
		}
		progress(fmt.Sprintf("Deleting Foundry account %s before its hosting identity...", target.account.Name))
		poller, err := resourceClient.BeginDeleteByID(ctx, target.account.String(), aksTeardownAPIVersion, nil)
		if err != nil {
			if isNotFound(err) {
				continue
			}
			return exterrors.ServiceFromAzure(err, exterrors.OpCognitiveAccountDelete)
		}
		if _, err := pollWithProgress(ctx, poller, progress,
			fmt.Sprintf("Deleting Foundry account %s (this can take several minutes)", target.account.Name),
		); err != nil {
			return exterrors.ServiceFromAzure(err, exterrors.OpCognitiveAccountDelete)
		}
	}
	return nil
}

// purgeCognitiveAccounts purges each captured soft-deleted account. Called
// AFTER the RG is deleted so the accounts are in the soft-deleted state
// when BeginPurge runs. Hard-fails on the first error -- silently skipping
// a purge would leave a name-reservation leftover that breaks the next
// `azd provision`.
func (p *FoundryProvisioningProvider) purgeCognitiveAccounts(
	ctx context.Context,
	progress grpcbroker.ProgressFunc,
	accounts []purgeableAccount,
) error {
	deletedClient, err := armcognitiveservices.NewDeletedAccountsClient(p.subID, p.credential, p.armClientOptions)
	if err != nil {
		return exterrors.Internal(
			exterrors.CodeAzdClientFailed,
			fmt.Sprintf("create armcognitiveservices deleted-accounts client: %s", err),
		)
	}

	for _, a := range accounts {
		progress(fmt.Sprintf("Purging soft-deleted Cognitive Services account %s...", a.name))
		poller, err := deletedClient.BeginPurge(ctx, a.location, p.rgName, a.name, nil)
		if err == nil {
			_, err = pollWithProgress(ctx, poller, progress,
				fmt.Sprintf("Purging Cognitive Services account %s (this can take a minute)", a.name),
			)
		}
		if err != nil {
			absent, lookupErr := p.confirmPurgedAccountAbsent(ctx, deletedClient, a, err)
			if lookupErr != nil {
				return lookupErr
			}
			if absent {
				continue
			}
			return exterrors.ServiceFromAzure(err, exterrors.OpCognitiveAccountPurge)
		}
	}
	return nil
}

// invalidatedEnvKeysResult returns the env keys this provider populates on
// Deploy, so azd-core can clear them after a successful Destroy.
func invalidatedEnvKeysResult() *azdext.ProvisioningDestroyResult {
	return &azdext.ProvisioningDestroyResult{
		InvalidatedEnvKeys: append([]string{
			"AZURE_AI_PROJECT_ID",
			"AZURE_AI_ACCOUNT_NAME",
			"AZURE_AI_PROJECT_NAME",
			"AZURE_OPENAI_ENDPOINT",
			"FOUNDRY_PROJECT_ENDPOINT",
			"AZURE_CONTAINER_REGISTRY_ENDPOINT",
			"AZURE_CONTAINER_REGISTRY_RESOURCE_ID",
			"AZURE_AI_PROJECT_ACR_CONNECTION_NAME",
			"AZURE_FOUNDRY_RESOURCE_GROUP",
			"AZD_FOUNDRY_ACR_MODE",
			"AZD_FOUNDRY_ACR_PULL_ASSIGNED",
			envKeyFoundryRGOwner,
		}, monitoringOutputKeys()...),
	}
}

// Parameters reports the parameter values that will be sent to ARM, for
// `azd provision --preview` and similar tooling. The embedded path also adds
// `includeAcr`; the on-disk path skips it since the user's bicep owns the
// parameter contract there.
func (p *FoundryProvisioningProvider) Parameters(
	ctx context.Context,
) ([]*azdext.ProvisioningParameter, error) {
	if err := p.requireACRReuse(); err != nil {
		return nil, err
	}
	if p.brownfieldEndpoint != "" {
		return []*azdext.ProvisioningParameter{
			{
				Name:               "location",
				Value:              p.location,
				EnvVarMapping:      []string{envKeyLocation},
				UsingEnvVarMapping: true,
			},
			{
				Name:               "projectResourceId",
				Value:              p.existingProjectID,
				EnvVarMapping:      []string{"AZURE_AI_PROJECT_ID"},
				UsingEnvVarMapping: true,
			},
			{
				Name:               "projectEndpoint",
				Value:              p.brownfieldEndpoint,
				EnvVarMapping:      []string{"FOUNDRY_PROJECT_ENDPOINT"},
				UsingEnvVarMapping: true,
			},
			{
				Name:               "acrMode",
				Value:              p.existingAcrMode,
				EnvVarMapping:      []string{"AZD_FOUNDRY_ACR_MODE"},
				UsingEnvVarMapping: true,
			},
		}, nil
	}
	out := []*azdext.ProvisioningParameter{
		{
			Name:               "location",
			Value:              p.location,
			EnvVarMapping:      []string{envKeyLocation},
			UsingEnvVarMapping: true,
		},
		{Name: "foundryProjectName", Value: p.foundryName, EnvVarMapping: []string{envKeyProjectName}},
	}
	if p.synthResult != nil {
		out = append(out, &azdext.ProvisioningParameter{
			Name:  "includeAcr",
			Value: fmt.Sprintf("%v", p.synthResult.Parameters["includeAcr"]),
		})
		if id, ok := p.synthResult.Parameters["existingAcrResourceId"].(string); ok {
			out = append(out, &azdext.ProvisioningParameter{
				Name: "existingAcrResourceId", Value: id,
				EnvVarMapping:      []string{"AZURE_CONTAINER_REGISTRY_RESOURCE_ID"},
				UsingEnvVarMapping: true,
			})
		}
	}
	return out, nil
}

// PlannedOutputs declares the outputs the ARM template emits so azd can plan
// dependent service env wiring.
func (p *FoundryProvisioningProvider) PlannedOutputs(
	ctx context.Context,
) ([]*azdext.ProvisioningPlannedOutput, error) {
	if err := p.requireACRReuse(); err != nil {
		return nil, err
	}
	if err := p.refreshReuseOnlyDeployments(ctx); err != nil {
		return nil, err
	}
	names := greenfieldOutputNames
	if p.existingProjectReuseOnly {
		names = []string{"AZURE_AI_PROJECT_NAME", "FOUNDRY_PROJECT_ENDPOINT"}
	} else if p.brownfieldEndpoint != "" {
		names = existingProjectOutputNames
	}
	out := make([]*azdext.ProvisioningPlannedOutput, 0, len(names))
	for _, name := range names {
		if p.isLayer && name == envKeyResourceGroup {
			continue
		}
		out = append(out, &azdext.ProvisioningPlannedOutput{Name: name})
	}
	return out, nil
}

// canonicalOutputNames is the source of truth for the env-var names the
// foundry deployment populates. Names must match the `output <NAME>`
// declarations in internal/synthesis/templates/main.bicep.
//
// ARM's management SDK mangles output-name casing (e.g. AZURE_AI_PROJECT_ID
// comes back as azurE_AI_PROJECT_ID). armOutputsToProto restores the
// canonical name by case-insensitive match against this list.
var canonicalOutputNames = []string{
	"AZURE_AI_PROJECT_ID",
	"AZURE_AI_ACCOUNT_NAME",
	"AZURE_AI_PROJECT_NAME",
	"AZURE_RESOURCE_GROUP",
	"AZURE_FOUNDRY_RESOURCE_GROUP",
	"AZURE_OPENAI_ENDPOINT",
	"FOUNDRY_PROJECT_ENDPOINT",
	"AZURE_CONTAINER_REGISTRY_ENDPOINT",
	"AZURE_CONTAINER_REGISTRY_RESOURCE_ID",
	"AZURE_AI_PROJECT_ACR_CONNECTION_NAME",
	"AZURE_FOUNDRY_NETWORK_MODE",
	"AZURE_FOUNDRY_MANAGED_ISOLATION_MODE",
	"AZD_FOUNDRY_ACR_MODE",
	"AZURE_APPLICATION_INSIGHTS_RESOURCE_ID",
	"AZURE_APPLICATION_INSIGHTS_APP_ID",
	"AZURE_LOG_ANALYTICS_WORKSPACE_RESOURCE_ID",
	"AZURE_AI_PROJECT_APPINSIGHTS_CONNECTION_NAME",
	"AZD_FOUNDRY_MONITORING_MODE",
	"AZD_MONITORING_PRIVATE_LINK_SCOPE_ID",
}

var greenfieldOutputNames = []string{
	"AZURE_AI_PROJECT_ID",
	"AZURE_AI_ACCOUNT_NAME",
	"AZURE_AI_PROJECT_NAME",
	"AZURE_RESOURCE_GROUP",
	"AZURE_FOUNDRY_RESOURCE_GROUP",
	"AZURE_OPENAI_ENDPOINT",
	"FOUNDRY_PROJECT_ENDPOINT",
	"AZURE_CONTAINER_REGISTRY_ENDPOINT",
	"AZURE_CONTAINER_REGISTRY_RESOURCE_ID",
	"AZURE_AI_PROJECT_ACR_CONNECTION_NAME",
	"AZURE_FOUNDRY_NETWORK_MODE",
	"AZURE_FOUNDRY_MANAGED_ISOLATION_MODE",
	"AZURE_APPLICATION_INSIGHTS_RESOURCE_ID",
	"AZURE_APPLICATION_INSIGHTS_APP_ID",
	"AZURE_LOG_ANALYTICS_WORKSPACE_RESOURCE_ID",
	"AZURE_AI_PROJECT_APPINSIGHTS_CONNECTION_NAME",
	"AZD_FOUNDRY_MONITORING_MODE",
	"AZD_MONITORING_PRIVATE_LINK_SCOPE_ID",
}

var existingProjectOutputNames = []string{
	"AZURE_AI_PROJECT_ID",
	"AZURE_AI_ACCOUNT_NAME",
	"AZURE_AI_PROJECT_NAME",
	"AZURE_FOUNDRY_RESOURCE_GROUP",
	"AZURE_OPENAI_ENDPOINT",
	"FOUNDRY_PROJECT_ENDPOINT",
	"AZURE_CONTAINER_REGISTRY_ENDPOINT",
	"AZURE_CONTAINER_REGISTRY_RESOURCE_ID",
	"AZURE_AI_PROJECT_ACR_CONNECTION_NAME",
	"AZD_FOUNDRY_ACR_MODE",
	"AZURE_APPLICATION_INSIGHTS_RESOURCE_ID",
	"AZURE_APPLICATION_INSIGHTS_APP_ID",
	"AZURE_LOG_ANALYTICS_WORKSPACE_RESOURCE_ID",
	"AZURE_AI_PROJECT_APPINSIGHTS_CONNECTION_NAME",
	"AZD_FOUNDRY_MONITORING_MODE",
}

// --- helpers ---

// deploymentsClient builds the ARM DeploymentsClient on demand, ensuring the
// credential is initialized first.
func (p *FoundryProvisioningProvider) deploymentsClient(ctx context.Context) (*armdeployments.DeploymentsClient, error) {
	if err := p.ensureCredential(ctx); err != nil {
		return nil, err
	}
	options := p.armClientOptions
	if p.byoHostingEnabled || p.synthResult != nil && p.synthResult.Hosting != nil {
		options = byoARMOptions(options)
	}
	factory, err := armdeployments.NewClientFactory(p.subID, p.credential, options)
	if err != nil {
		return nil, exterrors.Internal(
			exterrors.CodeAzdClientFailed,
			fmt.Sprintf("create armresources client: %s", err),
		)
	}
	return factory.NewDeploymentsClient(), nil
}

// deploymentName is stable per azd env and capped at ARM's 64-character limit.
// The project-path hash separates projects sharing an env name; an env-name hash
// preserves that identity when the readable env-name segment must be truncated.
// Hashing the project root rather than the layer path keeps the name stable
// across a root-to-layer migration.
func (p *FoundryProvisioningProvider) deploymentName() string {
	pathHash := fnv.New32a()
	_, _ = pathHash.Write([]byte(p.projectPath))
	name := fmt.Sprintf("%s%s-%08x", deploymentNamePrefix, p.envName, pathHash.Sum32())
	if len(name) <= maxDeploymentNameLength {
		return name
	}

	envHash := fnv.New32a()
	_, _ = envHash.Write([]byte(p.envName))
	hashTail := fmt.Sprintf("-%08x-%08x", envHash.Sum32(), pathHash.Sum32())
	keep := maxDeploymentNameLength - len(deploymentNamePrefix) - len(hashTail)
	return deploymentNamePrefix + p.envName[:keep] + hashTail
}

// armParameters wraps the synthesizer-derived values in ARM's {"value": ...}
// envelope and merges in provider-supplied params (location, project name).
// Nil-safe on p.synthResult: returns only host-derived
// parameters when Initialize hasn't run (reachable only via tests).
func (p *FoundryProvisioningProvider) armParameters() map[string]any {
	if p.brownfieldEndpoint != "" {
		return p.existingProjectArmParameters()
	}
	out := map[string]any{
		"location":           map[string]any{"value": p.location},
		"resourceGroupName":  map[string]any{"value": p.rgName},
		"foundryProjectName": map[string]any{"value": p.foundryName},
		"resourceTokenSalt":  map[string]any{"value": p.envName},
		"tags":               map[string]any{"value": map[string]string{"azd-env-name": p.envName}},
	}
	if p.synthResult == nil {
		return out
	}
	for k, v := range p.synthResult.Parameters {
		out[k] = map[string]any{"value": v}
	}
	return out
}

func (p *FoundryProvisioningProvider) existingProjectArmParameters() map[string]any {
	out := map[string]any{
		"projectResourceId":         map[string]any{"value": p.existingProjectID},
		"projectEndpoint":           map[string]any{"value": p.brownfieldEndpoint},
		"resourceGroupName":         map[string]any{"value": p.rgName},
		"location":                  map[string]any{"value": p.location},
		"resourceTokenSalt":         map[string]any{"value": p.resourceTokenSalt},
		"tags":                      map[string]any{"value": map[string]string{"azd-env-name": p.envName}},
		"acrMode":                   map[string]any{"value": p.existingAcrMode},
		"existingAcrEndpoint":       map[string]any{"value": p.existingAcrEndpoint},
		"existingAcrResourceId":     map[string]any{"value": p.existingAcrResourceID},
		"existingAcrConnectionName": map[string]any{"value": p.existingAcrConnectionName},
		"acrPullAssigned":           map[string]any{"value": p.existingAcrPullAssigned},
	}
	if p.synthResult != nil {
		for k, v := range p.synthResult.Parameters {
			if k != "includeAcr" {
				out[k] = map[string]any{"value": v}
			}
		}
	}
	return out
}

func (p *FoundryProvisioningProvider) existingProjectAcrMode(_ context.Context) string {
	return p.existingAcrMode
}

// findFoundryProjectService scans azure.yaml for a single azure.ai.project service and returns its name.
func findFoundryProjectService(raw []byte) (string, error) {
	type svc struct {
		Host    string    `yaml:"host"`
		Network yaml.Node `yaml:"network,omitempty"`
	}
	type root struct {
		Services map[string]svc `yaml:"services"`
	}
	var r root
	if err := yamlUnmarshalLoose(raw, &r); err != nil {
		return "", exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("parse azure.yaml: %s", err),
			"verify azure.yaml is valid YAML",
		)
	}

	var matches []string
	var misplacedNetwork []string
	for name, s := range r.Services {
		if slices.Contains(FoundryProjectServiceHosts, s.Host) {
			matches = append(matches, name)
			continue
		}
		if IsFoundryNetworkHost(s.Host) && !s.Network.IsZero() {
			misplacedNetwork = append(misplacedNetwork, name)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		if len(misplacedNetwork) > 0 {
			slices.Sort(misplacedNetwork)
			return "", exterrors.Validation(
				exterrors.CodeInvalidAzureYaml,
				fmt.Sprintf("network: is only supported on services with host: %s (found on %v)",
					FoundryProjectHost, misplacedNetwork),
				"move the network: block to the azure.ai.project service (for example, services.ai-project)",
			)
		}
		var legacyMatches []string
		for name, s := range r.Services {
			if slices.Contains(FoundryLegacyProvisioningHosts, s.Host) {
				legacyMatches = append(legacyMatches, name)
			}
		}
		switch len(legacyMatches) {
		case 1:
			return legacyMatches[0], nil
		case 0:
			return "", exterrors.Dependency(
				exterrors.CodeProvisioningServiceNotFound,
				fmt.Sprintf("no service in azure.yaml has host in %v", FoundryProvisioningServiceHosts),
				fmt.Sprintf("add a service with `host: %s` to azure.yaml", FoundryProjectHost),
			)
		default:
			slices.Sort(legacyMatches)
			return "", exterrors.Dependency(
				exterrors.CodeProvisioningServiceNotFound,
				fmt.Sprintf("multiple legacy services declare a foundry provisioning host %v (%v); only one is supported",
					FoundryLegacyProvisioningHosts, legacyMatches),
				"keep a single azure.ai.project service per project, or a single pre-split foundry service",
			)
		}
	default:
		slices.Sort(matches)
		return "", exterrors.Dependency(
			exterrors.CodeProvisioningServiceNotFound,
			fmt.Sprintf("multiple services declare a foundry project host %v (%v); only one is supported",
				FoundryProjectServiceHosts, matches),
			"keep a single azure.ai.project service per project",
		)
	}
}

// pollWithProgress streams a coarse "still working" heartbeat while the SDK
// poller advances.
func pollWithProgress[T any](
	ctx context.Context,
	poller *runtime.Poller[T],
	progress grpcbroker.ProgressFunc,
	msg string,
) (T, error) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()

	done := make(chan struct{})
	defer close(done)

	go func() {
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				progress(msg)
			}
		}
	}()

	return poller.PollUntilDone(ctx, nil)
}

// deploymentOutputs returns the Outputs map from a possibly-nil properties.
func deploymentOutputs(p *armdeployments.DeploymentPropertiesExtended) any {
	if p == nil {
		return nil
	}
	return p.Outputs
}

func ownedLayerResourceGroupID(
	properties *armdeployments.DeploymentPropertiesExtended,
	subscriptionID, resourceGroup string,
) string {
	wantedID := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s", subscriptionID, resourceGroup)
	for _, resource := range deploymentResources(properties) {
		if resource != nil && resource.ID != nil && strings.EqualFold(strings.TrimSuffix(*resource.ID, "/"), wantedID) {
			return wantedID
		}
	}
	return ""
}

func verifyLayerResourceGroupOwnership(ownerID, subscriptionID, resourceGroup string) error {
	if resourceGroupIDMatches(ownerID, subscriptionID, resourceGroup) {
		return nil
	}
	return layerResourceGroupOwnershipError(resourceGroup, "the azd environment does not record ownership of this group")
}

func resourceGroupIDMatches(resourceID, subscriptionID, resourceGroup string) bool {
	wantedID := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s", subscriptionID, resourceGroup)
	return resourceID != "" && strings.EqualFold(strings.TrimSuffix(resourceID, "/"), wantedID)
}

func resolveLayerResourceGroupOwnership(
	currentID, subscriptionID, resourceGroup string,
	resourceGroupExisted bool,
	properties *armdeployments.DeploymentPropertiesExtended,
) string {
	if resourceGroupIDMatches(currentID, subscriptionID, resourceGroup) {
		return currentID
	}
	if resourceGroupExisted {
		return ""
	}
	return ownedLayerResourceGroupID(properties, subscriptionID, resourceGroup)
}

func (p *FoundryProvisioningProvider) resourceGroupExists(ctx context.Context) (bool, error) {
	defer phasetelemetry.Start(ctx, phasetelemetry.ResourceLookup)()

	_, found, err := p.lookupResourceGroupState(ctx)
	return found, err
}

func (p *FoundryProvisioningProvider) lookupResourceGroupState(
	ctx context.Context,
) (map[string]*string, bool, error) {
	if p.resourceGroupState != nil {
		return p.resourceGroupState(ctx)
	}
	factory, err := resources.NewClientFactory(p.subID, p.credential, p.armClientOptions)
	if err != nil {
		return nil, false, exterrors.Internal(
			exterrors.CodeAzdClientFailed,
			fmt.Sprintf("create armresources client for resource-group existence check: %s", err),
		)
	}
	resp, err := factory.NewResourceGroupsClient().Get(ctx, p.rgName, nil)
	if err == nil {
		return resp.Tags, true, nil
	}
	if isNotFound(err) {
		return nil, false, nil
	}
	return nil, false, exterrors.ServiceFromAzure(err, exterrors.OpResourceGroupGet)
}

func (p *FoundryProvisioningProvider) persistCreatedResourceGroupOwnership(ctx context.Context) error {
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := p.ensureCredential(recoveryCtx); err != nil {
		return err
	}
	tags, found, err := p.lookupResourceGroupState(recoveryCtx)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	if err := verifyLayerResourceGroupTags(tags, p.envName, p.rgName); err != nil {
		return err
	}
	if err := p.setEnv(recoveryCtx, envKeyFoundryRG, p.rgName); err != nil {
		return err
	}
	p.rgExplicit = true
	p.foundryRGOwnerID = fmt.Sprintf("/subscriptions/%s/resourceGroups/%s", p.subID, p.rgName)
	return p.setEnv(recoveryCtx, envKeyFoundryRGOwner, p.foundryRGOwnerID)
}

func (p *FoundryProvisioningProvider) verifyLayerResourceGroupAzureOwnership(ctx context.Context) error {
	if err := p.ensureCredential(ctx); err != nil {
		return err
	}
	factory, err := resources.NewClientFactory(p.subID, p.credential, p.armClientOptions)
	if err != nil {
		return exterrors.Internal(
			exterrors.CodeAzdClientFailed,
			fmt.Sprintf("create armresources client for resource-group ownership check: %s", err),
		)
	}
	resp, err := factory.NewResourceGroupsClient().Get(ctx, p.rgName, nil)
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return exterrors.ServiceFromAzure(err, exterrors.OpResourceGroupGet)
	}
	return verifyLayerResourceGroupTags(resp.Tags, p.envName, p.rgName)
}

func verifyLayerResourceGroupTags(tags map[string]*string, environmentName, resourceGroup string) error {
	for key, value := range tags {
		if strings.EqualFold(key, "azd-env-name") && value != nil && *value == environmentName {
			return nil
		}
	}
	return layerResourceGroupOwnershipError(
		resourceGroup,
		fmt.Sprintf("the Azure resource group is not tagged for azd environment %q", environmentName),
	)
}

func layerResourceGroupOwnershipError(resourceGroup, reason string) error {
	return exterrors.Validation(
		exterrors.CodeMissingResourceGroup,
		fmt.Sprintf("refusing to delete Foundry layer resource group %q: %s", resourceGroup, reason),
		"restore the original Foundry deployment state or delete only resources you have verified manually",
	)
}

func validateFoundryProviderLayers(rawYAML []byte) error {
	config, err := parseFoundryInfraConfig(rawYAML)
	if err != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("parse azure.yaml infrastructure layers: %s", err),
			"verify azure.yaml is valid YAML",
		)
	}

	if config.hasLayers && config.rootProvider == FoundryProviderName {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("infra.provider is %q while infra.layers is also declared; the root Foundry provider "+
				"cannot be combined with named layers", FoundryProviderName),
			"move existing infrastructure into explicitly named layers with their own providers, then keep one "+
				"Foundry layer using microsoft.foundry",
		)
	}
	if len(config.foundryLayers) > 1 {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("multiple infrastructure layers use provider %q: %s",
				FoundryProviderName, strings.Join(config.foundryLayers, ", ")),
			"use microsoft.foundry for only one infrastructure layer",
		)
	}
	return nil
}

type foundryInfraConfig struct {
	rootProvider  string
	foundryLayers []string
	hasLayers     bool
}

func (c foundryInfraConfig) hasFoundryLayer(name string) bool {
	return name != "" && slices.Contains(c.foundryLayers, name)
}

func parseFoundryInfraConfig(rawYAML []byte) (foundryInfraConfig, error) {
	var doc struct {
		Infra struct {
			Provider string `yaml:"provider"`
			Layers   []struct {
				Name     string `yaml:"name"`
				Provider string `yaml:"provider"`
			} `yaml:"layers"`
		} `yaml:"infra"`
	}
	if err := yaml.Unmarshal(rawYAML, &doc); err != nil {
		return foundryInfraConfig{}, err
	}

	config := foundryInfraConfig{
		rootProvider: strings.TrimSpace(doc.Infra.Provider),
		hasLayers:    len(doc.Infra.Layers) > 0,
	}
	config.foundryLayers = make([]string, 0, len(doc.Infra.Layers))
	for _, layer := range doc.Infra.Layers {
		provider := strings.TrimSpace(layer.Provider)
		if provider == "" {
			provider = config.rootProvider
		}
		if provider == FoundryProviderName {
			config.foundryLayers = append(config.foundryLayers, layer.Name)
		}
	}
	return config, nil
}

// deploymentResources returns OutputResources from a possibly-nil properties.
func deploymentResources(p *armdeployments.DeploymentPropertiesExtended) []*armdeployments.ResourceReference {
	if p == nil {
		return nil
	}
	return p.OutputResources
}

// armOutputsToProto converts an ARM Properties.Outputs map into azdext
// outputs. ARM returns each value as {type, value}; non-string values are
// JSON-encoded so they survive the round trip.
//
// Output names have their casing repaired against canonicalOutputNames (see
// that var's doc); unmatched names pass through verbatim.
func armOutputsToProto(outputs any) map[string]*azdext.ProvisioningOutputParameter {
	out := map[string]*azdext.ProvisioningOutputParameter{}
	m, ok := outputs.(map[string]any)
	if !ok {
		return out
	}
	for k, v := range m {
		entry, ok := v.(map[string]any)
		if !ok {
			continue
		}
		typeStr, _ := entry["type"].(string)
		out[canonicalizeOutputName(k)] = &azdext.ProvisioningOutputParameter{
			Type:  strings.ToLower(typeStr),
			Value: encodeParamValue(entry["value"]),
		}
	}
	return out
}

// canonicalizeOutputName returns the canonical name matching `name`
// case-insensitively, or `name` unchanged when none matches.
func canonicalizeOutputName(name string) string {
	for _, canonical := range canonicalOutputNames {
		if strings.EqualFold(canonical, name) {
			return canonical
		}
	}
	return name
}

// armInputsToProto converts the ARM parameters map we sent into the shape
// azdext expects, JSON-encoding non-string values like the outputs converter.
func armInputsToProto(
	in map[string]any,
) map[string]*azdext.ProvisioningInputParameter {
	out := map[string]*azdext.ProvisioningInputParameter{}
	for k, v := range in {
		entry, ok := v.(map[string]any)
		if !ok {
			continue
		}
		out[k] = &azdext.ProvisioningInputParameter{
			Value: encodeParamValue(entry["value"]),
		}
	}
	return out
}

// encodeParamValue renders an ARM parameter/output value as a wire string.
// Strings pass through; nil becomes ""; everything else is JSON-encoded so
// arrays and objects survive intact.
func encodeParamValue(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		if data, err := json.Marshal(x); err == nil {
			return string(data)
		}
		return fmt.Sprintf("%v", x)
	}
}

// armResourcesToProto converts ARM output resources to the azdext shape.
func armResourcesToProto(in []*armdeployments.ResourceReference) []*azdext.ProvisioningResource {
	out := make([]*azdext.ProvisioningResource, 0, len(in))
	for _, r := range in {
		if r == nil || r.ID == nil {
			continue
		}
		out = append(out, &azdext.ProvisioningResource{Id: *r.ID})
	}
	return out
}

// isNotFound reports whether err is a 404 ServiceError or ResponseError.
func isNotFound(err error) bool {
	serviceErr, ok := errors.AsType[*azdext.ServiceError](err)
	if ok {
		return serviceErr.StatusCode == 404
	}
	respErr, ok := errors.AsType[*azcore.ResponseError](err)
	return ok && respErr.StatusCode == 404
}

// sanitizeFoundryName trims a name to the [3,32] alnum/hyphen range
// Foundry projects accept. Conservative: replaces anything else with '-'.
func sanitizeFoundryName(in string) string {
	if in == "" {
		return "foundryproject"
	}
	var b strings.Builder
	for _, r := range strings.ToLower(in) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	if len(s) > 32 {
		s = s[:32]
	}
	if len(s) < 3 {
		s = s + "prj"
	}
	return s
}

// yamlUnmarshalLoose decodes YAML ignoring unknown fields, surfacing only
// real parse errors.
func yamlUnmarshalLoose(data []byte, out any) error {
	return yaml.Unmarshal(data, out)
}
