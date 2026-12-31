// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore BYOAKS BYOAKSV tfvars
package cmd

import (
	"fmt"
	"maps"
	"path/filepath"
	"strings"

	"azure.ai.projects/synthesis"
	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/featureflags"
	"azureaiagent/internal/project"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
)

const foundryTerraformBYOAKSV1 = synthesis.FoundryTerraformBYOAKSV1

func detectBYOAKSTerraformHosting(
	provider string,
	existingProject bool,
	rawYAML []byte,
	serviceName string,
	projectRoot string,
) (*synthesis.AgentHostingInput, error) {
	if provider != project.TerraformProviderName || existingProject {
		return nil, nil
	}
	hosting, err := synthesis.AgentHostingForService(rawYAML, serviceName, projectRoot)
	if err != nil {
		return nil, invalidBYOAKSTerraformAzureYAML(
			fmt.Sprintf("validate agentHosting for service %q", serviceName),
			err,
		)
	}
	if hosting != nil {
		if err := featureflags.Check(featureflags.BYOAKS); err != nil {
			return nil, err
		}
	}
	return hosting, nil
}

func validateBYOAKSTerraformExternalRegistry(
	synthesisInput synthesis.Input,
	hosting *synthesis.AgentHostingInput,
) error {
	if hosting == nil {
		return nil
	}
	requiresACR, err := synthesis.RequiresACR(synthesisInput)
	if err != nil {
		return invalidBYOAKSTerraformAzureYAML("resolve agent container requirements", err)
	}
	if !requiresACR ||
		strings.TrimSpace(synthesisInput.Env["AZURE_CONTAINER_REGISTRY_RESOURCE_ID"]) == "" &&
			!strings.EqualFold(strings.TrimSpace(synthesisInput.Env["AZD_FOUNDRY_ACR_MODE"]), "reuse-connect") {
		return nil
	}
	return exterrors.Validation(
		exterrors.CodeInvalidParameter,
		"BYO AKS Terraform source builds cannot select an external container registry",
		"use the Terraform-managed Premium registry, or use a prebuilt image with "+
			"docker.imagePassthrough: true and registryConnectionId",
	)
}

func invalidBYOAKSTerraformAzureYAML(operation string, err error) error {
	return exterrors.Validation(
		exterrors.CodeInvalidAzureYaml,
		fmt.Sprintf("%s for BYO AKS Terraform: %s", operation, err),
		"fix the azure.ai.project and azure.ai.agent configuration in azure.yaml, then retry",
	)
}

func validateBYOAKSTerraformExport(
	rawYAML []byte,
	synthesisInput synthesis.Input,
	plan *infraEjectPlan,
	result *synthesis.Result,
) error {
	if result == nil || result.Hosting == nil {
		return nil
	}
	if result.NetworkMode != synthesis.NetworkModeNone {
		return exterrors.Validation(
			exterrors.CodeInfraEjectNetworkUnsupported,
			"private networking (the service's network: block) is not supported with BYO AKS Terraform",
			"remove the network: block for the public-network Terraform MVP, or eject Bicep instead",
		)
	}
	if strings.TrimSpace(synthesisInput.Env["AZURE_AI_PROJECT_ID"]) != "" {
		return exterrors.Validation(
			exterrors.CodeInvalidParameter,
			"BYO AKS Terraform export cannot replace an already-provisioned Foundry project",
			"use a new azd environment and clean project; migrating existing resources is not supported by this preview",
		)
	}
	declared, err := readDeclaredInfraConfig(rawYAML)
	if err != nil {
		return err
	}
	if plan.layer || len(declared.Layers) > 0 {
		return exterrors.Validation(
			exterrors.CodeInfraEjectLayersUnsupported,
			"BYO AKS Terraform requires a new single-layer Foundry-only infrastructure directory",
			"use a new azd environment and clean project, then run `azd ai agent init --infra=terraform`",
		)
	}
	if filepath.ToSlash(plan.targetPath) != defaultInfraPath {
		return exterrors.Validation(
			exterrors.CodeInfraEjectCustomInfraPath,
			fmt.Sprintf("BYO AKS Terraform requires the standard %q infrastructure path", defaultInfraPath),
			"use a clean project with the default infra path, then run `azd ai agent init --infra=terraform`",
		)
	}
	if plan.module != defaultInfraModule {
		return exterrors.Validation(
			exterrors.CodeInfraEjectCustomModule,
			fmt.Sprintf("BYO AKS Terraform requires the standard %q module name", defaultInfraModule),
			"use a clean project with the default Terraform module, then run `azd ai agent init --infra=terraform`",
		)
	}
	switch strings.TrimSpace(declared.Provider) {
	case "", project.FoundryProviderName, project.TerraformProviderName:
	default:
		return exterrors.Validation(
			exterrors.CodeInfraEjectProviderConflict,
			fmt.Sprintf("BYO AKS Terraform cannot replace infra.provider %q", declared.Provider),
			"use a new azd environment and clean project, then run `azd ai agent init --infra=terraform`",
		)
	}
	for field, value := range map[string]string{
		"storageAccountResourceId":            result.Hosting.StorageAccountResourceID,
		"hostingManagementIdentityResourceId": result.Hosting.HostingManagementIdentityResourceID,
		"workloadIdentityResourceId":          result.Hosting.WorkloadIdentityResourceID,
	} {
		if strings.TrimSpace(value) != "" {
			return exterrors.Validation(
				exterrors.CodeInvalidParameter,
				fmt.Sprintf("BYO AKS Terraform MVP does not support agentHosting.%s", field),
				"remove the supplied supporting-resource ID so Terraform can create the default resource, "+
					"or use Bicep until customer-supplied resources are supported",
			)
		}
	}
	usesCode, err := synthesis.UsesCodeConfiguration(synthesisInput)
	if err != nil {
		return err
	}
	if usesCode {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"BYO AKS Terraform MVP does not support codeConfiguration or ZIP agent deployment",
			"use a source-container agent or a prebuilt image with docker.imagePassthrough: true",
		)
	}
	return validateBYOAKSTerraformResourceGroups(
		result.Hosting.ClusterResourceID,
		synthesisInput.Env["AZURE_SUBSCRIPTION_ID"],
		synthesisInput.ResourceGroupName,
	)
}

func validateBYOAKSTerraformResourceGroups(clusterResourceID, subscriptionID, resourceGroup string) error {
	if strings.Contains(clusterResourceID, "${") ||
		strings.TrimSpace(subscriptionID) == "" ||
		strings.TrimSpace(resourceGroup) == "" {
		return nil
	}
	cluster, err := arm.ParseResourceID(clusterResourceID)
	if err != nil {
		return nil
	}
	if !strings.EqualFold(cluster.SubscriptionID, strings.TrimSpace(subscriptionID)) ||
		!strings.EqualFold(cluster.ResourceGroupName, strings.TrimSpace(resourceGroup)) {
		return nil
	}
	return exterrors.Validation(
		exterrors.CodeInvalidParameter,
		"the external AKS cluster cannot share the Terraform-managed Foundry resource group",
		"use a dedicated Foundry resource group in a new azd environment",
	)
}

func ejectBYOAKSTerraform(
	infraDir string,
	artifactRoot string,
	module string,
	params map[string]any,
	hosting *synthesis.AgentHostingInput,
) ([]ejectArtifact, error) {
	includeAcr, _ := params["includeAcr"].(bool)
	monitoring, err := synthesis.RenderTerraformMonitoring(params, false)
	if err != nil {
		return nil, err
	}
	// The BYO module always owns the stricter Terraform/AzAPI requirements and
	// cross-subscription provider aliases.
	delete(monitoring.Files, "provider.tf")

	written, err := writeEmbeddedBYOAKSTerraformTemplates(infraDir, artifactRoot, includeAcr)
	if err != nil {
		return nil, err
	}
	written, err = writeTerraformMonitoringFiles(infraDir, artifactRoot, written, monitoring)
	if err != nil {
		return nil, err
	}
	markerArtifact, err := writeFoundryTerraformMarkerVersion(
		infraDir, artifactRoot, foundryTerraformBYOAKSV1)
	if err != nil {
		return nil, err
	}
	written = append(written, markerArtifact)

	outputsArtifact, err := writeOutputsFile(infraDir, artifactRoot, includeAcr, false)
	if err != nil {
		return nil, err
	}
	written = append(written, outputsArtifact)

	tfvarsArtifact, err := writeBYOAKSTfvarsFile(
		infraDir, artifactRoot, module, params, hosting)
	if err != nil {
		return nil, err
	}
	return append(written, tfvarsArtifact), nil
}

func writeEmbeddedBYOAKSTerraformTemplates(
	infraDir string,
	artifactRoot string,
	includeAcr bool,
) ([]ejectArtifact, error) {
	return writeEmbeddedTerraformTemplateSet(
		infraDir,
		artifactRoot,
		includeAcr,
		"templates/terraform-byo-aks",
		synthesis.TerraformBYOAKSTemplatesFS(),
	)
}

func writeBYOAKSTfvarsFile(
	infraDir string,
	artifactRoot string,
	module string,
	params map[string]any,
	hosting *synthesis.AgentHostingInput,
) (ejectArtifact, error) {
	doc := map[string]any{ //nolint:gosec // environment placeholders, not credentials
		"subscription_id":      "${AZURE_SUBSCRIPTION_ID}",
		"tenant_id":            "${AZURE_TENANT_ID}",
		"location":             "${AZURE_LOCATION}",
		"resource_group_name":  "${AZURE_RESOURCE_GROUP}",
		"environment_name":     "${AZURE_ENV_NAME}",
		"foundry_project_name": "${AZURE_AI_PROJECT_NAME}",
		"resource_token_salt":  "${AZD_RESOURCE_TOKEN_SALT}",
		"agent_hosting": map[string]any{
			"cluster_resource_id": hosting.ClusterResourceID,
		},
	}
	if deployments, ok := params["deployments"]; ok {
		doc["deployments"] = deployments
	}
	monitoring, err := synthesis.RenderTerraformMonitoring(params, false)
	if err != nil {
		return ejectArtifact{}, err
	}
	maps.Copy(doc, monitoring.Variables)
	return writeJSONArtifact(infraDir, artifactRoot, module+".tfvars.json", doc)
}
