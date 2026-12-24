// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore BYOAKS BYOAKSV
package provisioning

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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

// ValidateBYOAKSTerraformProject is the hard preprovision guard. It performs
// only local manifest and marker reads.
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
	infra, err := byoAKSTerraformInfra(rawYAML)
	if err != nil {
		return err
	}
	if !infra.terraform {
		return nil
	}
	hosting, err := byoAKSTerraformHosting(rawYAML, project.GetPath())
	if err != nil {
		return err
	}
	if infra.layered {
		if hosting == nil {
			return nil
		}
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"BYO AKS Terraform MVP requires a single-layer Foundry-only infrastructure directory",
			"use a new azd environment and clean project, then run `azd ai agent init --infra=terraform`",
		)
	}
	if infra.path != "infra" {
		if hosting == nil {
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
		if hosting == nil {
			return nil
		}
		return byoAKSTerraformMarkerError()
	}
	if string(marker) != synthesis.FoundryTerraformBYOAKSV1 {
		if hosting == nil {
			return nil
		}
		return byoAKSTerraformMarkerError()
	}
	if hosting == nil {
		return byoAKSTerraformHostingMismatchError()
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

func byoAKSTerraformHosting(rawYAML []byte, projectRoot string) (*synthesis.AgentHostingInput, error) {
	var document struct {
		Services map[string]yaml.Node `yaml:"services"`
	}
	if err := yaml.Unmarshal(rawYAML, &document); err != nil {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("parse azure.yaml services: %s", err),
			"verify azure.yaml is valid YAML",
		)
	}
	var selected *synthesis.AgentHostingInput
	for name := range document.Services {
		hosting, err := synthesis.AgentHostingForService(rawYAML, name, projectRoot)
		if err != nil {
			return nil, exterrors.Validation(
				exterrors.CodeInvalidAzureYaml,
				fmt.Sprintf("validate agentHosting for BYO AKS Terraform: %s", err),
				"fix the azure.ai.project agentHosting configuration and retry",
			)
		}
		if hosting == nil {
			continue
		}
		if selected != nil {
			return nil, exterrors.Validation(
				exterrors.CodeInvalidAzureYaml,
				"multiple azure.ai.project services declare agentHosting",
				"keep exactly one azure.ai.project service with agentHosting for BYO AKS Terraform",
			)
		}
		selected = hosting
	}
	return selected, nil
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

func byoAKSTerraformInfra(rawYAML []byte) (byoAKSTerraformInfraSelection, error) {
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
	}
	if err := yaml.Unmarshal(rawYAML, &document); err != nil {
		return byoAKSTerraformInfraSelection{}, exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("parse azure.yaml infrastructure: %s", err),
			"verify azure.yaml is valid YAML",
		)
	}
	rootProvider := strings.TrimSpace(document.Infra.Provider)
	if len(document.Infra.Layers) == 0 {
		if rootProvider != TerraformProviderName {
			return byoAKSTerraformInfraSelection{}, nil
		}
		path := strings.TrimSpace(document.Infra.Path)
		if path == "" {
			path = "infra"
		}
		return byoAKSTerraformInfraSelection{
			terraform: true,
			path:      filepath.ToSlash(filepath.Clean(filepath.FromSlash(path))),
		}, nil
	}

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
		if strings.TrimSpace(layer.Name) != "foundry" || provider != TerraformProviderName {
			continue
		}
		return byoAKSTerraformInfraSelection{
			terraform: true,
			layered:   true,
			path:      filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.TrimSpace(layer.Path)))),
		}, nil
	}
	return byoAKSTerraformInfraSelection{}, nil
}
