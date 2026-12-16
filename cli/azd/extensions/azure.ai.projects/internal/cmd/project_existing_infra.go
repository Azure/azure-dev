// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/template"

	"azure.ai.projects/internal/azure"
	"azure.ai.projects/internal/exterrors"
	"azure.ai.projects/internal/provisioning"
	"azure.ai.projects/synthesis"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"go.yaml.in/yaml/v3"
)

type projectEjectAcrMode string

const (
	projectEjectAcrNone             projectEjectAcrMode = "none"
	projectEjectAcrCreate           projectEjectAcrMode = "create"
	projectEjectAcrReuseConnect     projectEjectAcrMode = "reuse-connect"
	projectEjectAcrAlreadyConnected projectEjectAcrMode = "already-connected"
)

type ejectedFoundryProjectInfrastructure struct {
	parameterFile string
}

func findEjectedFoundryProjectInfrastructure(
	project *azdext.ProjectConfig,
) (*ejectedFoundryProjectInfrastructure, error) {
	if project == nil || project.GetPath() == "" {
		return nil, nil
	}
	declaration, err := readProjectInfraDeclaration(project)
	if err != nil {
		return nil, err
	}

	checkTarget := func(target projectInfraEjectTarget) (
		*ejectedFoundryProjectInfrastructure, error,
	) {
		infraDir := filepath.Join(
			project.GetPath(),
			filepath.FromSlash(target.path),
		)
		if isFoundryTerraformLayer(
			project.GetPath(), target.path, target.module,
		) {
			return &ejectedFoundryProjectInfrastructure{
				parameterFile: filepath.Join(
					infraDir,
					target.module+".tfvars.json",
				),
			}, nil
		}
		isBicep, err := isFoundryBicepEjection(
			infraDir,
			target.module,
		)
		if err != nil {
			return nil, err
		}
		if isBicep {
			return &ejectedFoundryProjectInfrastructure{
				parameterFile: filepath.Join(
					infraDir,
					target.module+".parameters.json",
				),
			}, nil
		}
		return nil, nil
	}

	if declaration.layerCount == 0 {
		target := projectInfraEjectTarget{
			path:   "infra",
			module: normalizeProjectInfraEjectModule(declaration.rootModule),
		}
		if err := validateProjectInfraEjectModule(target.module); err != nil {
			return nil, err
		}
		return checkTarget(target)
	}

	for _, layer := range declaration.layers {
		path, _ := layer["path"].(string)
		module, _ := layer["module"].(string)
		provider, _ := layer["provider"].(string)
		if strings.TrimSpace(provider) == "" {
			provider = declaration.rootProvider
		}
		if strings.TrimSpace(provider) != provisioning.TerraformProviderName ||
			!isFoundryTerraformLayer(
				project.GetPath(),
				strings.TrimSpace(path),
				strings.TrimSpace(module),
			) {
			continue
		}
		target := projectInfraEjectTarget{
			path:   strings.TrimSpace(path),
			module: normalizeProjectInfraEjectModule(module),
			layer:  true,
		}
		if err := validateProjectInfraEjectModule(target.module); err != nil {
			return nil, err
		}
		return checkTarget(target)
	}

	if declaration.foundryLayerCount != 1 ||
		declaration.foundryLayer == nil {
		return nil, nil
	}
	target := projectInfraEjectTarget{
		path: declaration.foundryLayer.path,
		module: normalizeProjectInfraEjectModule(
			declaration.foundryLayer.module,
		),
		layer: true,
	}
	if err := validateProjectInfraEjectModule(target.module); err != nil {
		return nil, err
	}
	return checkTarget(target)
}

func isFoundryBicepEjection(infraDir, module string) (bool, error) {
	if module == "" {
		module = "main"
	}
	bicepPath := filepath.Join(infraDir, module+".bicep")
	parametersPath := filepath.Join(infraDir, module+".parameters.json")
	for _, path := range []string{
		bicepPath,
		parametersPath,
	} {
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("inspect ejected infrastructure %q: %w", path, err)
		}
		if info.IsDir() {
			return false, nil
		}
	}
	// #nosec G304 -- paths are derived from project infrastructure config.
	entrypoint, err := os.ReadFile(bicepPath)
	if err != nil {
		return false, fmt.Errorf("read ejected infrastructure %q: %w", bicepPath, err)
	}
	entrypointText := string(entrypoint)
	// #nosec G304 -- paths are derived from project infrastructure config.
	marker, markerErr := os.ReadFile(filepath.Join(infraDir, foundryEjectionMarker))
	if markerErr == nil && string(marker) == foundryBicepMarkerVersion {
		return true, nil
	}
	if markerErr != nil && !errors.Is(markerErr, fs.ErrNotExist) {
		return false, fmt.Errorf(
			"read ejected infrastructure marker %q: %w",
			filepath.Join(infraDir, foundryEjectionMarker),
			markerErr,
		)
	}
	for _, signature := range []struct {
		entrypoint string
		modulePath string
	}{
		{
			entrypoint: "module projectResources 'modules/foundry-project.bicep'",
			modulePath: "modules/foundry-project.bicep",
		},
		{
			entrypoint: "module resources 'modules/resources.bicep'",
			modulePath: "modules/resources.bicep",
		},
	} {
		if !strings.Contains(entrypointText, signature.entrypoint) {
			continue
		}
		projectModulePath := filepath.Join(
			infraDir,
			filepath.FromSlash(signature.modulePath),
		)
		info, err := os.Stat(projectModulePath)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf(
				"inspect ejected infrastructure %q: %w",
				projectModulePath,
				err,
			)
		}
		if info.IsDir() {
			continue
		}
		// #nosec G304 -- paths are derived from project infrastructure config.
		projectModule, err := os.ReadFile(projectModulePath)
		if err != nil {
			return false, fmt.Errorf(
				"read ejected infrastructure %q: %w",
				projectModulePath,
				err,
			)
		}
		if strings.Contains(string(projectModule), "resource modelDeployments") {
			return true, nil
		}
	}
	return false, nil
}

func projectDeploymentEjectedInfraError(parameterFile string) error {
	parameterFile = filepath.ToSlash(parameterFile)
	return exterrors.Validation(
		exterrors.CodeProjectDeploymentEjected,
		fmt.Sprintf(
			"managed model deployments are controlled by ejected infrastructure in %q",
			parameterFile,
		),
		fmt.Sprintf(
			"edit %q directly and run `azd provision` instead",
			parameterFile,
		),
	)
}

// ejectProjectInfraWithTarget preserves the target selected by init.
// The target includes ARM-verified endpoints and resource identity.
// The endpoint is needed when the daemon persists the service after
// the local azure.yaml has been read.
func ejectProjectInfraWithTarget(
	ctx context.Context,
	client *azdext.AzdClient,
	projectRoot, serviceName, provider string,
	selected *resolvedProject,
	environments ...map[string]string,
) error {
	endpoint := selected.Endpoint
	projectFile, err := projectFilePath(projectRoot)
	if err != nil {
		return err
	}
	// #nosec G304
	raw, err := os.ReadFile(projectFile)
	if err != nil {
		return fmt.Errorf("read %s for infrastructure ejection: %w", projectFile, err)
	}

	var environment map[string]string
	if len(environments) > 0 {
		environment = environments[0]
	}
	configuredEndpoint, err := synthesis.ProjectEndpoint(raw, serviceName, projectRoot, environment)
	if err != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("read endpoint for foundry project service %q: %s",
				serviceName, err),
			"check the endpoint field under your azure.ai.project service",
		)
	}
	if configuredEndpoint == "" && strings.TrimSpace(endpoint) == "" {
		return ejectProjectInfra(
			ctx, client, projectRoot, serviceName, provider, environments...,
		)
	}
	if strings.TrimSpace(endpoint) == "" {
		endpoint = configuredEndpoint
	}
	if configuredEndpoint == "" {
		raw, err = projectEjectSetServiceEndpoint(raw, serviceName, endpoint)
		if err != nil {
			return err
		}
	}

	return ejectExistingProjectInfra(
		ctx, client, projectRoot, serviceName, provider, raw, endpoint,
		selected, environments...,
	)
}

func ejectExistingProjectInfra(
	ctx context.Context,
	client *azdext.AzdClient,
	projectRoot, serviceName, provider string,
	raw []byte,
	endpoint string,
	selected *resolvedProject,
	environments ...map[string]string,
) error {
	if provider != provisioning.BicepProviderName &&
		provider != provisioning.TerraformProviderName {
		return exterrors.Validation(
			exterrors.CodeInvalidParameter,
			fmt.Sprintf("unsupported infrastructure provider %q", provider),
			"pass --infra=bicep or --infra=terraform",
		)
	}

	projectResponse, err := client.Project().Get(
		ctx, &azdext.EmptyRequest{},
	)
	if err != nil {
		return fmt.Errorf(
			"read project configuration before infrastructure ejection: %w",
			err,
		)
	}
	project := projectResponse.GetProject()
	declaration, err := readProjectInfraDeclaration(project)
	if err != nil {
		return err
	}
	target, err := resolveProjectInfraEjectTarget(projectRoot, declaration)
	if err != nil {
		return err
	}
	targetDir := filepath.Join(
		projectRoot, filepath.FromSlash(target.path),
	)
	if err := validateProjectEjectTarget(targetDir); err != nil {
		return err
	}

	environment := map[string]string{}
	if len(environments) > 0 && environments[0] != nil {
		maps.Copy(environment, environments[0])
	}
	if strings.TrimSpace(endpoint) != "" {
		environment["FOUNDRY_PROJECT_ENDPOINT"] = endpoint
	}
	if strings.TrimSpace(selected.ResourceId) != "" {
		environment["AZURE_AI_PROJECT_ID"] = selected.ResourceId
	}
	identity, err := projectEjectIdentity(endpoint, selected, environment)
	if err != nil {
		return err
	}
	if err := validateProjectEjectEnvironment(
		endpoint, identity, environment,
	); err != nil {
		return err
	}

	result, err := synthesis.SynthesizeExistingProject(synthesis.Input{
		RawAzureYAML:    raw,
		ServiceName:     serviceName,
		AcceptedHosts:   provisioning.FoundryProvisioningServiceHosts,
		Env:             environment,
		ProjectRoot:     projectRoot,
		PreserveVarRefs: true,
	})
	if err != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("synthesize Foundry project service %q: %s",
				serviceName, err),
			"check the endpoint, deployments, and agents fields "+
				"under your azure.ai.project service",
		)
	}
	if err := applyProjectEjectDeployments(result, environment); err != nil {
		return err
	}

	acrMode, err := resolveProjectEjectAcrMode(
		result.Parameters, environment,
	)
	if err != nil {
		return err
	}
	if provider == provisioning.TerraformProviderName &&
		acrMode == projectEjectAcrCreate &&
		projectEjectHasAcrState(environment) {
		return exterrors.Validation(
			exterrors.CodeInvalidParameter,
			"Terraform eject cannot adopt the container registry previously "+
				"created by microsoft.foundry",
			"run `azd down` before ejecting Terraform, or keep Bicep/"+
				"microsoft.foundry for the existing resources",
		)
	}

	if provider == provisioning.TerraformProviderName {
		if err := synthesis.ResolveTerraformMonitoringExport(
			ctx, result.Parameters, identity.ResourceId, environment, azure.NewArmClientOptions(),
		); err != nil {
			return err
		}
	}

	stageDir, err := os.MkdirTemp(projectRoot, ".azd-foundry-eject-*")
	if err != nil {
		return exterrors.Internal(
			exterrors.CodeInfraEjectWriteFailed,
			fmt.Sprintf("create infrastructure staging directory: %s", err),
		)
	}
	defer os.RemoveAll(stageDir)

	if provider == provisioning.TerraformProviderName {
		if err := writeExistingProjectTerraform(
			stageDir, target.module, result.Parameters, acrMode, environment,
		); err != nil {
			return err
		}
	} else if err := writeExistingProjectBicep(
		stageDir, target.module, result.Parameters, acrMode, environment,
	); err != nil {
		return err
	}

	restoreFiles, err := installProjectEjectStage(stageDir, targetDir)
	if err != nil {
		return err
	}
	oldProvider, oldPath := projectInfraConfig(project)
	layersChanged := target.layer &&
		provider == provisioning.TerraformProviderName
	rollback := func(operationErr error) error {
		var rollbackErrs []error
		if restoreErr := restoreFiles(); restoreErr != nil {
			rollbackErrs = append(
				rollbackErrs,
				fmt.Errorf("restore generated infrastructure: %w", restoreErr),
			)
		}
		restoreErr := withProjectRollbackContext(
			ctx,
			func(rollbackCtx context.Context) error {
				if layersChanged {
					return restoreProjectInfraLayers(
						rollbackCtx,
						client,
						declaration.layers,
					)
				}
				if !target.layer {
					return restoreProjectInfraConfig(
						rollbackCtx,
						client,
						oldProvider,
						oldPath,
					)
				}
				return nil
			},
		)
		if restoreErr != nil {
			rollbackErrs = append(
				rollbackErrs,
				fmt.Errorf("restore project infrastructure config: %w",
					restoreErr),
			)
		}
		return errors.Join(append([]error{operationErr}, rollbackErrs...)...)
	}

	if layersChanged {
		updatedLayers, updateErr := updateFoundryLayerProvider(
			declaration, provisioning.TerraformProviderName,
		)
		if updateErr != nil {
			return rollback(updateErr)
		}
		if err := setProjectConfigValue(
			ctx, client, "infra.layers", mapsToValues(updatedLayers),
		); err != nil {
			return rollback(fmt.Errorf(
				"stamp Terraform layer provider: %w", err,
			))
		}
	} else if !target.layer {
		if provider == provisioning.TerraformProviderName {
			if err := setProjectConfigString(
				ctx, client, "infra.provider",
				provisioning.TerraformProviderName,
			); err != nil {
				return rollback(fmt.Errorf(
					"stamp Terraform provider: %w", err,
				))
			}
		}
		if err := unsetProjectConfigValue(ctx, client, "infra.path"); err != nil {
			return rollback(fmt.Errorf(
				"remove infra.path: %w", err,
			))
		}
	}

	return nil
}

func validateProjectEjectTarget(targetDir string) error {
	info, err := os.Lstat(targetDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect infrastructure destination: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return exterrors.Validation(
			"infra_eject_exists",
			fmt.Sprintf("infrastructure destination %q is a symbolic link",
				filepath.ToSlash(targetDir)),
			"remove the symbolic link or choose another infrastructure path",
		)
	}
	if !info.IsDir() {
		return exterrors.Validation(
			"infra_eject_exists",
			fmt.Sprintf("infrastructure destination %q is not a directory",
				filepath.ToSlash(targetDir)),
			"remove the conflicting path or choose another infrastructure path",
		)
	}
	entries, err := os.ReadDir(targetDir)
	if err != nil {
		return fmt.Errorf("inspect infrastructure destination: %w", err)
	}
	if len(entries) != 0 {
		return exterrors.Validation(
			"infra_eject_exists",
			fmt.Sprintf("infrastructure destination %q already contains files",
				filepath.ToSlash(targetDir)),
			"remove or rename the existing infrastructure directory and retry",
		)
	}
	return nil
}

func installProjectEjectStage(
	stageDir, targetDir string,
) (func() error, error) {
	parent := filepath.Dir(targetDir)
	var createdParents []string
	for current := parent; ; current = filepath.Dir(current) {
		if _, err := os.Lstat(current); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return func() error { return nil }, fmt.Errorf(
				"inspect infrastructure parent directory: %w", err,
			)
		}
		createdParents = append(createdParents, current)
		if filepath.Dir(current) == current {
			break
		}
	}
	// #nosec G301
	if err := os.MkdirAll(parent, 0755); err != nil {
		return func() error { return nil }, fmt.Errorf(
			"create infrastructure parent directory: %w", err,
		)
	}

	emptyTarget := false
	if info, err := os.Lstat(targetDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return func() error { return nil }, exterrors.Validation(
				"infra_eject_exists",
				fmt.Sprintf("infrastructure destination %q already exists",
					filepath.ToSlash(targetDir)),
				"remove the conflicting path and retry",
			)
		}
		entries, readErr := os.ReadDir(targetDir)
		if readErr != nil {
			return func() error { return nil }, fmt.Errorf(
				"inspect infrastructure destination: %w", readErr,
			)
		}
		if len(entries) != 0 {
			return func() error { return nil }, exterrors.Validation(
				"infra_eject_exists",
				fmt.Sprintf("infrastructure destination %q already contains files",
					filepath.ToSlash(targetDir)),
				"remove or rename the existing infrastructure directory and retry",
			)
		}
		if err := os.Remove(targetDir); err != nil {
			return func() error { return nil }, fmt.Errorf(
				"prepare infrastructure destination: %w", err,
			)
		}
		emptyTarget = true
	} else if !errors.Is(err, fs.ErrNotExist) {
		return func() error { return nil }, fmt.Errorf(
			"inspect infrastructure destination: %w", err,
		)
	}

	if err := os.Rename(stageDir, targetDir); err != nil {
		var restoreErr error
		if emptyTarget {
			// #nosec G301
			restoreErr = os.Mkdir(targetDir, 0755)
		}
		for _, createdParent := range slices.Backward(createdParents) {
			if removeErr := os.Remove(createdParent); removeErr != nil &&
				!errors.Is(removeErr, fs.ErrNotExist) {
				restoreErr = errors.Join(restoreErr, removeErr)
			}
		}
		if restoreErr != nil {
			return func() error { return nil }, errors.Join(
				fmt.Errorf("install infrastructure directory: %w", err),
				fmt.Errorf("restore infrastructure destination: %w",
					restoreErr),
			)
		}
		return func() error { return nil }, fmt.Errorf(
			"install infrastructure directory: %w", err,
		)
	}
	return func() error {
		var restoreErrs []error
		if err := os.RemoveAll(targetDir); err != nil {
			restoreErrs = append(restoreErrs, err)
		}
		if emptyTarget {
			// #nosec G301
			if err := os.Mkdir(targetDir, 0755); err != nil {
				restoreErrs = append(restoreErrs, err)
			}
		}
		for _, createdParent := range slices.Backward(createdParents) {
			if err := os.Remove(createdParent); err != nil &&
				!errors.Is(err, fs.ErrNotExist) {
				restoreErrs = append(restoreErrs, err)
			}
		}
		return errors.Join(restoreErrs...)
	}, nil
}

func projectEjectIdentity(
	endpoint string, selected *resolvedProject, values map[string]string,
) (*resolvedProject, error) {
	resourceID := selected.ResourceId
	if strings.TrimSpace(resourceID) == "" {
		resourceID = strings.TrimSpace(values["AZURE_AI_PROJECT_ID"])
	}
	if resourceID == "" {
		return nil, exterrors.Dependency(
			exterrors.CodeInfraEjectRequiresProjectID,
			"infrastructure ejection requires a verified Foundry project "+
				"resource ID",
			"rerun `azd ai project add --project-id <resource-id> --infra`",
		)
	}
	project, err := projectFromResourceID(resourceID)
	if err != nil {
		return nil, err
	}
	if endpoint != "" && !equalProjectEndpoint(endpoint, selected.Endpoint) {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidParameter,
			"the Foundry project endpoint does not match the project resource ID",
			"rerun `project add` against the same existing project",
		)
	}
	project.Endpoint = selected.Endpoint
	project.OpenAIEndpoint = selected.OpenAIEndpoint
	return project, nil
}

func validateProjectEjectEnvironment(
	endpoint string, identity *resolvedProject, values map[string]string,
) error {
	if configured := strings.TrimSpace(values["FOUNDRY_PROJECT_ENDPOINT"]); configured != "" && !equalProjectEndpoint(configured, endpoint) {
		return exterrors.Validation(
			exterrors.CodeInvalidParameter,
			"FOUNDRY_PROJECT_ENDPOINT does not match the existing project "+
				"configured in azure.yaml",
			"rerun `project add` against the configured project",
		)
	}
	if configuredID := strings.TrimSpace(values["AZURE_AI_PROJECT_ID"]); configuredID != "" && !strings.EqualFold(
		configuredID, identity.ResourceId,
	) {
		return exterrors.Validation(
			exterrors.CodeInvalidParameter,
			"AZURE_AI_PROJECT_ID does not match the existing project "+
				"configured in azure.yaml",
			"rerun `project add` against the configured project",
		)
	}
	return nil
}

func resolveProjectEjectAcrMode(
	params map[string]any, values map[string]string,
) (projectEjectAcrMode, error) {
	includeAcr, _ := params["includeAcr"].(bool)
	if !includeAcr ||
		strings.EqualFold(strings.TrimSpace(values["AZD_AGENT_SKIP_ACR"]), "true") {
		return projectEjectAcrNone, nil
	}

	mode := projectEjectAcrMode(strings.TrimSpace(
		values["AZD_FOUNDRY_ACR_MODE"],
	))
	switch mode {
	case "":
	case projectEjectAcrNone, projectEjectAcrCreate,
		projectEjectAcrReuseConnect, projectEjectAcrAlreadyConnected:
	default:
		return "", exterrors.Validation(
			exterrors.CodeInvalidParameter,
			fmt.Sprintf("AZD_FOUNDRY_ACR_MODE has unsupported value %q",
				mode),
			"select a supported container registry mode and retry",
		)
	}

	endpoint := strings.TrimSpace(
		values["AZURE_CONTAINER_REGISTRY_ENDPOINT"],
	)
	if mode == "" || mode == projectEjectAcrReuseConnect ||
		mode == projectEjectAcrAlreadyConnected {
		var err error
		endpoint, err = normalizeContainerRegistryEndpoint(endpoint)
		if err != nil {
			return "", err
		}
		if endpoint != "" && values != nil {
			values["AZURE_CONTAINER_REGISTRY_ENDPOINT"] = endpoint
		}
	}
	resourceID := strings.TrimSpace(
		values["AZURE_CONTAINER_REGISTRY_RESOURCE_ID"],
	)
	connection := strings.TrimSpace(
		values["AZURE_AI_PROJECT_ACR_CONNECTION_NAME"],
	)
	if mode == projectEjectAcrReuseConnect ||
		mode == projectEjectAcrAlreadyConnected {
		if endpoint == "" || resourceID == "" {
			return "", exterrors.Validation(
				exterrors.CodeInvalidAzureYaml,
				fmt.Sprintf("%s requires both container registry endpoint and "+
					"resource ID", mode),
				"set AZURE_CONTAINER_REGISTRY_ENDPOINT and "+
					"AZURE_CONTAINER_REGISTRY_RESOURCE_ID, then retry",
			)
		}
		if mode == projectEjectAcrAlreadyConnected && connection == "" {
			return "", exterrors.Validation(
				exterrors.CodeInvalidAzureYaml,
				"already-connected requires "+
					"AZURE_AI_PROJECT_ACR_CONNECTION_NAME",
				"set the existing project connection name and retry",
			)
		}
		return mode, nil
	}
	if mode != "" {
		return mode, nil
	}
	if endpoint == "" && resourceID == "" && connection == "" {
		return projectEjectAcrCreate, nil
	}
	if endpoint == "" || resourceID == "" {
		return "", exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			"existing container registry state is incomplete",
			"set both registry endpoint and resource ID, or clear both",
		)
	}
	if connection == "" {
		return projectEjectAcrReuseConnect, nil
	}
	return projectEjectAcrAlreadyConnected, nil
}

func normalizeContainerRegistryEndpoint(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}

	parsed, err := url.Parse(raw)
	endpointPart := raw
	if index := strings.IndexAny(endpointPart, "?#"); index >= 0 {
		endpointPart = endpointPart[:index]
	}
	if err != nil || parsed == nil ||
		(parsed.Scheme != "" && parsed.Host == "") ||
		(parsed.User == nil && strings.Contains(endpointPart, "@")) {
		return "", invalidContainerRegistryEndpointError()
	}

	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	parsed.RawFragment = ""
	normalized := parsed.String()
	if normalized == "" {
		return "", invalidContainerRegistryEndpointError()
	}
	return normalized, nil
}

func invalidContainerRegistryEndpointError() error {
	return exterrors.Validation(
		exterrors.CodeInvalidServiceConfig,
		"AZURE_CONTAINER_REGISTRY_ENDPOINT is not a valid registry endpoint",
		"set AZURE_CONTAINER_REGISTRY_ENDPOINT to a registry login "+
			"server without credentials, query parameters, or fragments, "+
			"then retry",
	)
}

func projectEjectHasAcrState(values map[string]string) bool {
	for _, key := range []string{
		"AZURE_CONTAINER_REGISTRY_RESOURCE_ID",
		"AZURE_CONTAINER_REGISTRY_ENDPOINT",
		"AZURE_AI_PROJECT_ACR_CONNECTION_NAME",
		"AZD_FOUNDRY_RESOURCE_GROUP_ID",
	} {
		if strings.TrimSpace(values[key]) != "" {
			return true
		}
	}
	return false
}

func writeExistingProjectBicep(
	infraDir, module string,
	params map[string]any,
	mode projectEjectAcrMode,
	values map[string]string,
) error {
	existingAcrEndpoint := ""
	if mode == projectEjectAcrReuseConnect ||
		mode == projectEjectAcrAlreadyConnected {
		var err error
		existingAcrEndpoint, err = normalizeContainerRegistryEndpoint(
			values["AZURE_CONTAINER_REGISTRY_ENDPOINT"],
		)
		if err != nil {
			return err
		}
	}
	source, err := fs.ReadFile(
		synthesis.TemplatesFS(),
		"templates/existing-project-eject.bicep.tmpl",
	)
	if err != nil {
		return fmt.Errorf("read existing-project Bicep template: %w", err)
	}
	tmpl, err := template.New("existing-project.bicep").Parse(
		string(source),
	)
	if err != nil {
		return fmt.Errorf("parse existing-project Bicep template: %w", err)
	}
	var rendered bytes.Buffer
	if err := tmpl.Execute(&rendered, struct {
		AcrMode         string
		AcrPullAssigned bool
	}{
		AcrMode: string(mode),
		AcrPullAssigned: strings.EqualFold(
			strings.TrimSpace(values["AZD_FOUNDRY_ACR_PULL_ASSIGNED"]),
			"true",
		),
	}); err != nil {
		return fmt.Errorf("render existing-project Bicep template: %w", err)
	}
	// #nosec G306
	if err := os.WriteFile(
		filepath.Join(infraDir, module+".bicep"),
		rendered.Bytes(),
		0644,
	); err != nil {
		return fmt.Errorf("write existing-project Bicep entrypoint: %w",
			err)
	}
	moduleDir := filepath.Join(infraDir, "modules")
	// #nosec G301
	if err := os.MkdirAll(moduleDir, 0755); err != nil {
		return fmt.Errorf("create existing-project Bicep module directory: %w",
			err)
	}
	projectModule, err := fs.ReadFile(
		synthesis.TemplatesFS(),
		"templates/modules/foundry-project.bicep",
	)
	if err != nil {
		return fmt.Errorf("read existing-project Bicep module: %w", err)
	}
	// #nosec G306
	if err := os.WriteFile(
		filepath.Join(moduleDir, "foundry-project.bicep"),
		projectModule,
		0644,
	); err != nil {
		return fmt.Errorf("write existing-project Bicep module: %w", err)
	}
	if mode == projectEjectAcrCreate ||
		(mode == projectEjectAcrReuseConnect &&
			!strings.EqualFold(
				strings.TrimSpace(values["AZD_FOUNDRY_ACR_PULL_ASSIGNED"]),
				"true",
			)) {
		registrySource, err := fs.ReadFile(
			synthesis.TemplatesFS(),
			"templates/modules/container-registry-eject.bicep.tmpl",
		)
		if err != nil {
			return fmt.Errorf("read container registry Bicep template: %w",
				err)
		}
		registryTemplate, err := template.New("container-registry.bicep").
			Parse(string(registrySource))
		if err != nil {
			return fmt.Errorf("parse container registry Bicep template: %w",
				err)
		}
		var registry bytes.Buffer
		if err := registryTemplate.Execute(&registry, struct {
			AcrMode         string
			AcrPullAssigned bool
		}{
			AcrMode:         string(mode),
			AcrPullAssigned: false,
		}); err != nil {
			return fmt.Errorf("render container registry Bicep template: %w",
				err)
		}
		// #nosec G306
		if err := os.WriteFile(
			filepath.Join(moduleDir, "container-registry.bicep"),
			registry.Bytes(),
			0644,
		); err != nil {
			return fmt.Errorf("write container registry Bicep module: %w",
				err)
		}
		if mode == projectEjectAcrReuseConnect {
			accessModule, err := fs.ReadFile(
				synthesis.TemplatesFS(),
				"templates/modules/acr-pull-role-assignment.bicep",
			)
			if err != nil {
				return fmt.Errorf("read registry access Bicep module: %w", err)
			}
			// #nosec G306
			if err := os.WriteFile(
				filepath.Join(moduleDir, "acr-pull-role-assignment.bicep"),
				accessModule,
				0644,
			); err != nil {
				return fmt.Errorf("write registry access Bicep module: %w", err)
			}
		}
	}
	for _, name := range []string{
		"foundry-project-identity.bicep",
		"monitoring.bicep", "monitoring-connection.bicep", "monitor-private-link.bicep", "monitoring-resync.bicep",
		"network-approver-role-assignment.bicep",
	} {
		data, err := fs.ReadFile(synthesis.TemplatesFS(), "templates/modules/"+name)
		if err != nil {
			return fmt.Errorf("read existing-project Bicep module: %w", err)
		}
		// #nosec G306
		if err := os.WriteFile(filepath.Join(moduleDir, name), data, 0644); err != nil {
			return fmt.Errorf("write existing-project Bicep module: %w", err)
		}
	}

	outputParams := map[string]any{}
	maps.Copy(outputParams, params)
	outputParams["projectResourceId"] = "${AZURE_AI_PROJECT_ID}"
	outputParams["projectEndpoint"] = "${FOUNDRY_PROJECT_ENDPOINT}"
	delete(outputParams, "includeAcr")
	outputParams["resourceGroupName"] = "${AZURE_FOUNDRY_RESOURCE_GROUP=rg-${AZURE_ENV_NAME}-foundry}"
	outputParams["location"] = "${AZURE_LOCATION}"
	outputParams["resourceTokenSalt"] = "${AZD_RESOURCE_TOKEN_SALT}"
	outputParams["tags"] = map[string]string{"azd-env-name": "${AZURE_ENV_NAME}"}
	switch mode {
	case projectEjectAcrReuseConnect, projectEjectAcrAlreadyConnected:
		outputParams["existingAcrEndpoint"] =
			existingAcrEndpoint
		outputParams["existingAcrResourceId"] =
			values["AZURE_CONTAINER_REGISTRY_RESOURCE_ID"]
		if mode == projectEjectAcrAlreadyConnected {
			outputParams["existingAcrConnectionName"] =
				values["AZURE_AI_PROJECT_ACR_CONNECTION_NAME"]
		}
	}
	if err := writeJSONFile(
		filepath.Join(infraDir, module+".parameters.json"),
		map[string]any{
			"$schema": "https://schema.management.azure.com/schemas/" +
				"2019-04-01/deploymentParameters.json#",
			"contentVersion": "1.0.0.0",
			"parameters":     projectEjectParameterValues(outputParams),
		},
	); err != nil {
		return err
	}
	return writeBicepEjectionMarker(infraDir)
}

func applyProjectEjectDeployments(result *synthesis.Result, environment map[string]string) error {
	deployments, present, err := provisioning.DecodeProjectDeployments(environment[projectDeploymentsEnvKey])
	if err != nil {
		return err
	}
	if present {
		result.Parameters["deployments"] = deployments
	}
	return nil
}

func projectEjectParameterValues(
	params map[string]any,
) map[string]any {
	wrapped := make(map[string]any, len(params))
	for key, value := range params {
		wrapped[key] = map[string]any{"value": value}
	}
	return wrapped
}

func writeExistingProjectTerraform(
	infraDir, module string,
	params map[string]any,
	mode projectEjectAcrMode,
	values map[string]string,
) error {
	monitoring, err := synthesis.RenderTerraformMonitoring(params, true)
	if err != nil {
		return err
	}
	existingAcrEndpoint := ""
	if mode == projectEjectAcrReuseConnect ||
		mode == projectEjectAcrAlreadyConnected {
		var err error
		existingAcrEndpoint, err = normalizeContainerRegistryEndpoint(
			values["AZURE_CONTAINER_REGISTRY_ENDPOINT"],
		)
		if err != nil {
			return err
		}
	}
	filesystem := synthesis.ExistingProjectTerraformTemplatesFS()
	entries, err := fs.ReadDir(
		filesystem, "templates/terraform-existing-project",
	)
	if err != nil {
		return fmt.Errorf("read existing-project Terraform templates: %w",
			err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".tf") ||
			name == "container-registry-create.tf" ||
			name == "container-registry-reuse.tf" ||
			name == "container-registry-connect.tf" ||
			(name == "adjunct-resource-group.tf" && mode != projectEjectAcrCreate) {
			continue
		}
		data, err := fs.ReadFile(
			filesystem,
			"templates/terraform-existing-project/"+name,
		)
		if err != nil {
			return fmt.Errorf("read Terraform template %s: %w", name, err)
		}
		// #nosec G306
		if err := os.WriteFile(
			filepath.Join(infraDir, name), data, 0644,
		); err != nil {
			return fmt.Errorf("write Terraform template %s: %w", name, err)
		}
	}

	var registrySource string
	switch mode {
	case projectEjectAcrCreate:
		registrySource = "container-registry-create.tf"
	case projectEjectAcrReuseConnect:
		registrySource = "container-registry-reuse.tf"
		if strings.EqualFold(
			strings.TrimSpace(values["AZD_FOUNDRY_ACR_PULL_ASSIGNED"]),
			"true",
		) {
			registrySource = "container-registry-connect.tf"
		}
	}
	if registrySource != "" {
		data, err := fs.ReadFile(
			filesystem,
			"templates/terraform-existing-project/"+registrySource,
		)
		if err != nil {
			return fmt.Errorf("read Terraform registry template: %w", err)
		}
		// #nosec G306
		if err := os.WriteFile(
			filepath.Join(infraDir, "container-registry.tf"),
			data, 0644,
		); err != nil {
			return fmt.Errorf("write container-registry.tf: %w", err)
		}
	}
	if err := writeTerraformMonitoring(infraDir, monitoring); err != nil {
		return err
	}

	outputs, err := fs.ReadFile(
		filesystem,
		"templates/terraform-existing-project/outputs.tf.tmpl",
	)
	if err != nil {
		return fmt.Errorf("read Terraform outputs template: %w", err)
	}
	outputTemplate, err := template.New("outputs.tf").Parse(string(outputs))
	if err != nil {
		return fmt.Errorf("parse Terraform outputs template: %w", err)
	}
	var rendered bytes.Buffer
	if err := outputTemplate.Execute(&rendered, struct {
		IncludeAcr     bool
		IncludeAdjunct bool
		Layer          bool
		AcrMode        string
	}{
		IncludeAcr:     mode != projectEjectAcrNone,
		IncludeAdjunct: mode == projectEjectAcrCreate || monitoring.CreatesResources,
		AcrMode:        string(mode),
	}); err != nil {
		return fmt.Errorf("render Terraform outputs: %w", err)
	}
	// #nosec G306
	if err := os.WriteFile(
		filepath.Join(infraDir, "outputs.tf"),
		rendered.Bytes(), 0644,
	); err != nil {
		return fmt.Errorf("write Terraform outputs: %w", err)
	}

	// #nosec G101
	tfvars := map[string]any{
		"subscription_id":              "${AZURE_SUBSCRIPTION_ID}",
		"tenant_id":                    "${AZURE_TENANT_ID}",
		"project_resource_id":          "${AZURE_AI_PROJECT_ID}",
		"project_endpoint":             "${FOUNDRY_PROJECT_ENDPOINT}",
		"location":                     "${AZURE_LOCATION}",
		"resource_group_name":          "${AZURE_FOUNDRY_RESOURCE_GROUP=rg-${AZURE_ENV_NAME}-foundry}",
		"environment_name":             "${AZURE_ENV_NAME}",
		"resource_token_salt":          "${AZD_RESOURCE_TOKEN_SALT}",
		"existing_acr_endpoint":        existingAcrEndpoint,
		"existing_acr_resource_id":     values["AZURE_CONTAINER_REGISTRY_RESOURCE_ID"],
		"existing_acr_connection_name": values["AZURE_AI_PROJECT_ACR_CONNECTION_NAME"],
	}
	if deployments, ok := params["deployments"]; ok {
		tfvars["deployments"] = deployments
	}
	maps.Copy(tfvars, monitoring.Variables)
	if err := writeJSONFile(
		filepath.Join(infraDir, module+".tfvars.json"), tfvars,
	); err != nil {
		return fmt.Errorf("write Terraform variables: %w", err)
	}
	// #nosec G306
	if err := os.WriteFile(
		filepath.Join(infraDir, foundryEjectionMarker),
		[]byte(foundryTerraformMarkerVersion),
		0644,
	); err != nil {
		return fmt.Errorf("write Terraform ownership marker: %w", err)
	}
	return nil
}

func projectEjectSetServiceEndpoint(
	raw []byte, serviceName, endpoint string,
) ([]byte, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(raw, &root); err != nil {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("parse azure.yaml: %s", err),
			"verify azure.yaml is valid YAML",
		)
	}
	if len(root.Content) == 0 ||
		root.Content[0].Kind != yaml.MappingNode {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			"azure.yaml is not a YAML mapping",
			"verify azure.yaml is a valid azd project file",
		)
	}
	services := projectEjectMappingValue(root.Content[0], "services")
	if services == nil || services.Kind != yaml.MappingNode {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			"azure.yaml does not declare a services mapping",
			"add the Foundry project service and retry",
		)
	}
	service := projectEjectMappingValue(services, serviceName)
	if service == nil || service.Kind != yaml.MappingNode {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("azure.yaml service %q is not a mapping", serviceName),
			"configure the Foundry project service and retry",
		)
	}
	projectEjectSetMappingScalar(service, "endpoint", endpoint)
	updated, err := yaml.Marshal(&root)
	if err != nil {
		return nil, fmt.Errorf("marshal azure.yaml: %w", err)
	}
	return updated, nil
}

func projectEjectMappingValue(
	mapping *yaml.Node, key string,
) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		if mapping.Content[index].Value == key {
			return mapping.Content[index+1]
		}
	}
	return nil
}

func projectEjectSetMappingScalar(
	mapping *yaml.Node, key, value string,
) {
	if current := projectEjectMappingValue(mapping, key); current != nil {
		current.Kind = yaml.ScalarNode
		current.Tag = "!!str"
		current.Value = value
		return
	}
	mapping.Content = append(
		mapping.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value},
	)
}
