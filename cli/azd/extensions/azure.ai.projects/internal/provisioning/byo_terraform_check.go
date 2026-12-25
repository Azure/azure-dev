// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore BYOAKS BYOAKSV
package provisioning

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"azure.ai.projects/internal/exterrors"
	"azure.ai.projects/synthesis"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"go.yaml.in/yaml/v3"
)

// BYOAKSTerraformRuleID identifies the local existing-AKS Terraform gate.
const BYOAKSTerraformRuleID = "azure.ai.projects.byo_aks_terraform"

// BYOAKSTerraformCheck guards provision and provision preview before Terraform runs.
type BYOAKSTerraformCheck struct {
	azdClient *azdext.AzdClient
}

// NewBYOAKSTerraformCheck creates a BYO AKS Terraform provision check.
func NewBYOAKSTerraformCheck(client *azdext.AzdClient) *BYOAKSTerraformCheck {
	return &BYOAKSTerraformCheck{azdClient: client}
}

// Validate implements azdext.ValidationCheckProvider.
func (c *BYOAKSTerraformCheck) Validate(
	ctx context.Context,
	_ *azdext.ValidationContext,
	_ *azdext.ValidationCheckRequest,
) (*azdext.ValidationCheckResponse, error) {
	project, err := c.azdClient.Project().Get(ctx, &azdext.EmptyRequest{})
	if err != nil {
		return byoAKSTerraformCheckFailure(
			fmt.Errorf("read project before BYO AKS Terraform validation: %w", err),
		), nil
	}
	if err := ValidateBYOAKSTerraformProject(project.GetProject()); err != nil {
		return byoAKSTerraformCheckFailure(err), nil
	}
	return &azdext.ValidationCheckResponse{}, nil
}

func byoAKSTerraformCheckFailure(err error) *azdext.ValidationCheckResponse {
	return &azdext.ValidationCheckResponse{Results: []*azdext.ValidationCheckResult{{
		Severity:     azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_ERROR,
		DiagnosticId: BYOAKSTerraformRuleID,
		Message:      err.Error(),
		Suggestion:   azdext.ErrorSuggestion(err),
	}}}
}

// ValidateBYOAKSTerraformProject performs only local manifest and marker reads.
func ValidateBYOAKSTerraformProject(project *azdext.ProjectConfig) error {
	if project == nil || project.GetPath() == "" {
		return nil
	}
	rawYAML, _, err := readProjectFile(project.GetPath())
	if err != nil {
		return err
	}
	if len(rawYAML) == 0 {
		return nil
	}
	service := byoAKSTerraformService(project)
	infra, err := byoAKSTerraformInfra(rawYAML, project.GetPath(), service.hosting)
	if err != nil {
		return err
	}
	if !infra.terraform {
		return nil
	}
	if infra.layered {
		if !service.hosting {
			return nil
		}
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"BYO AKS Terraform MVP requires a single-layer Foundry-only infrastructure directory",
			"use a new azd environment and clean project, then run `azd ai agent init --infra=terraform`",
		)
	}
	if infra.path != "infra" {
		if !service.hosting {
			return nil
		}
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("BYO AKS Terraform requires the standard %q infrastructure path", "infra"),
			"use a new azd environment and clean project, then run `azd ai agent init --infra=terraform`",
		)
	}
	projectRoot, err := os.OpenRoot(project.GetPath())
	if err != nil {
		return fmt.Errorf("open project root before BYO AKS Terraform validation: %w", err)
	}
	defer projectRoot.Close()
	markerPath := filepath.Join(filepath.FromSlash(infra.path), synthesis.FoundryTerraformMarker)
	marker, err := projectRoot.ReadFile(markerPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("read BYO AKS Terraform marker: %w", err)
		}
		if !service.hosting {
			return nil
		}
		return byoAKSTerraformMarkerError()
	}
	if !synthesis.IsFoundryTerraformMarker(marker, synthesis.FoundryTerraformBYOAKSV1) {
		if !service.hosting {
			return nil
		}
		return byoAKSTerraformMarkerError()
	}
	if !service.hosting {
		return byoAKSTerraformHostingMismatchError()
	}
	if service.multiple {
		return exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			"multiple azure.ai.project services declare agentHosting",
			"keep exactly one azure.ai.project service with agentHosting for BYO AKS Terraform",
		)
	}
	if _, err := synthesis.AgentHostingForService(rawYAML, service.name, project.GetPath()); err != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("validate agentHosting for BYO AKS Terraform: %s", err),
			"fix the azure.ai.project agentHosting configuration and retry",
		)
	}
	if service.network {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"private networking is not supported with BYO AKS Terraform",
			"remove the network: block for the public-network Terraform MVP, or use Bicep instead",
		)
	}

	enabled, err := strconv.ParseBool(os.Getenv(synthesis.BYOAKSEnvVar))
	if err == nil && enabled {
		return nil
	}
	return exterrors.Compatibility(
		exterrors.CodeFeatureNotEnabled,
		fmt.Sprintf("preview feature %q is disabled", synthesis.BYOAKSFeatureID),
		fmt.Sprintf("enable by setting %s=true in your shell or CI before running azd", synthesis.BYOAKSEnvVar),
	)
}

type byoAKSTerraformServiceSelection struct {
	name     string
	hosting  bool
	multiple bool
	network  bool
}

func byoAKSTerraformService(project *azdext.ProjectConfig) byoAKSTerraformServiceSelection {
	var selected byoAKSTerraformServiceSelection
	for _, name := range slices.Sorted(maps.Keys(project.GetServices())) {
		service := project.GetServices()[name]
		if service.GetHost() != FoundryProjectHost {
			continue
		}
		properties := service.GetAdditionalProperties()
		if properties == nil || len(properties.GetFields()) == 0 {
			properties = service.GetConfig()
		}
		if properties == nil {
			continue
		}
		fields := properties.AsMap()
		hostingValue, exists := fields["agentHosting"]
		if !exists || hostingValue == nil {
			continue
		}
		network, networkExists := fields["network"]
		if selected.hosting {
			selected.multiple = true
			continue
		}
		selected.name = name
		selected.hosting = true
		selected.network = networkExists && network != nil
	}
	return selected
}

func byoAKSTerraformMarkerError() error {
	return exterrors.Validation(
		exterrors.CodeInvalidServiceConfig,
		"agentHosting with infra.provider terraform requires a generated terraform-byo-aks-v1 template",
		"use a new azd environment and clean project, then run `azd ai agent init --infra=terraform`",
	)
}

func byoAKSTerraformHostingMismatchError() error {
	return exterrors.Validation(
		exterrors.CodeInvalidServiceConfig,
		"terraform-byo-aks-v1 infrastructure requires exactly one valid azure.ai.project agentHosting configuration",
		"restore the generated BYO AKS azure.yaml configuration, or use a new environment and clean project to "+
			"run `azd ai agent init --infra=terraform` again",
	)
}

type byoAKSTerraformInfraSelection struct {
	terraform bool
	layered   bool
	path      string
}

func byoAKSTerraformInfra(
	rawYAML []byte,
	projectRoot string,
	autoDetect bool,
) (byoAKSTerraformInfraSelection, error) {
	var document struct {
		Infra struct {
			Provider string `yaml:"provider"`
			Path     string `yaml:"path"`
			Layers   []struct {
				Name     string `yaml:"name"`
				Provider string `yaml:"provider"`
				Path     string `yaml:"path"`
			} `yaml:"layers"`
		} `yaml:"infra"`
		Layers []struct {
			Infra []struct {
				Provider string `yaml:"provider"`
				Path     string `yaml:"path"`
			} `yaml:"infra"`
			Services map[string]yaml.Node `yaml:"services"`
		} `yaml:"layers"`
	}
	if err := yaml.Unmarshal(rawYAML, &document); err != nil {
		return byoAKSTerraformInfraSelection{}, exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("parse azure.yaml infrastructure: %s", err),
			"verify azure.yaml is valid YAML",
		)
	}

	if document.Layers != nil {
		var foundry, unsupported bool
		for _, layer := range document.Layers {
			for _, infra := range layer.Infra {
				switch strings.TrimSpace(infra.Provider) {
				case FoundryProviderName:
					foundry = true
				case BicepProviderName:
				default:
					unsupported = true
				}
			}
		}
		if unsupported {
			return byoAKSTerraformInfraSelection{terraform: true, layered: true}, nil
		}
		if foundry {
			return byoAKSTerraformInfraSelection{}, nil
		}
		return byoAKSTerraformInfraSelection{}, nil
	}

	rootProvider := strings.TrimSpace(document.Infra.Provider)
	if len(document.Infra.Layers) > 0 {
		for _, layer := range document.Infra.Layers {
			provider := strings.TrimSpace(layer.Provider)
			if provider == "" {
				provider = rootProvider
			}
			if provider == FoundryProviderName {
				return byoAKSTerraformInfraSelection{}, nil
			}
		}
		for _, layer := range document.Infra.Layers {
			provider := strings.TrimSpace(layer.Provider)
			if provider == "" {
				provider = rootProvider
			}
			if provider == TerraformProviderName || provider == "" {
				return byoAKSTerraformInfraSelection{terraform: true, layered: true}, nil
			}
		}
		return byoAKSTerraformInfraSelection{}, nil
	}

	path := byoAKSTerraformInfraPath(document.Infra.Path)
	switch rootProvider {
	case FoundryProviderName, BicepProviderName:
		return byoAKSTerraformInfraSelection{}, nil
	case TerraformProviderName:
		return byoAKSTerraformInfraSelection{terraform: true, path: path}, nil
	case "":
		if !autoDetect {
			return byoAKSTerraformInfraSelection{}, nil
		}
		projectDir, err := os.OpenRoot(projectRoot)
		if err != nil {
			return byoAKSTerraformInfraSelection{}, fmt.Errorf(
				"open project root before infrastructure provider detection: %w", err)
		}
		defer projectDir.Close()
		provider, err := detectBYOAKSTerraformProvider(projectDir, path)
		if err != nil {
			return byoAKSTerraformInfraSelection{}, err
		}
		if provider != TerraformProviderName {
			return byoAKSTerraformInfraSelection{}, nil
		}
		return byoAKSTerraformInfraSelection{terraform: true, path: path}, nil
	default:
		return byoAKSTerraformInfraSelection{}, nil
	}
}

func byoAKSTerraformInfraPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		path = "infra"
	}
	return filepath.ToSlash(filepath.Clean(filepath.FromSlash(path)))
}

func detectBYOAKSTerraformProvider(projectRoot *os.Root, path string) (string, error) {
	dir, err := projectRoot.Open(filepath.FromSlash(path))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("inspect infrastructure path %q for provider detection: %s", path, err),
			"keep infrastructure paths within the project directory and ensure they are readable",
		)
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return "", exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("inspect infrastructure path %q for provider detection: %s", path, err),
			"ensure the infrastructure path is a readable directory",
		)
	}
	var bicep, terraform bool
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		switch strings.ToLower(filepath.Ext(entry.Name())) {
		case ".bicep", ".bicepparam":
			bicep = true
		case ".tf", ".tfvars":
			terraform = true
		}
	}
	if bicep && terraform {
		return "", exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("both Bicep and Terraform files were detected in infrastructure path %q", path),
			"set the infrastructure provider explicitly to bicep or terraform",
		)
	}
	if terraform {
		return TerraformProviderName, nil
	}
	if bicep {
		return BicepProviderName, nil
	}
	return "", nil
}
