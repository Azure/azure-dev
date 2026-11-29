// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package packaging

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"azurespringboot/internal/exterrors"
	"azurespringboot/internal/springmodel"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

// ValidateRawServiceConfiguration rejects unsupported raw YAML keys on a Spring service map.
func ValidateRawServiceConfiguration(serviceName string, service map[string]any) error {
	var unsupported []string
	for key := range service {
		switch key {
		case "name", "project", "language", "host", "module", "resourceGroup",
			"resourceName", "apiVersion", "dist", "output", "image", "k8s", "infra",
			"uses", "env", "hooks", "condition", "remoteBuild":
			continue
		default:
			unsupported = append(unsupported, key)
		}
	}
	if len(unsupported) == 0 {
		return nil
	}
	slices.Sort(unsupported)
	return unsupportedServiceConfigurationError(serviceName, unsupported)
}

// ValidateServiceConfiguration rejects unsupported authored top-level properties on a Spring service.
func ValidateServiceConfiguration(service *azdext.ServiceConfig) error {
	if service == nil {
		return exterrors.Validation("missing_service_config", "service configuration is missing", "check azure.yaml")
	}
	var unsupported []string
	if service.AdditionalProperties != nil {
		for key := range service.AdditionalProperties.GetFields() {
			unsupported = append(unsupported, key)
		}
	}
	if len(unsupported) == 0 {
		return nil
	}
	slices.Sort(unsupported)
	return unsupportedServiceConfigurationError(service.GetName(), slices.Compact(unsupported))
}

func unsupportedServiceConfigurationError(serviceName string, keys []string) error {
	return exterrors.Validation(
		"unsupported_spring_service_configuration",
		fmt.Sprintf(
			"service %q contains unsupported springbootapp configuration: %s",
			serviceName,
			strings.Join(keys, ", "),
		),
		"check the service configuration and retry",
	)
}

// ValidateSpringBuild validates local packaging inputs without changing authored files.
func ValidateSpringBuild(project *azdext.ProjectConfig, service *azdext.ServiceConfig) error {
	if err := ValidateServiceConfiguration(service); err != nil {
		return err
	}
	_, err := ServicePath(project, service)
	return err
}

func validateJavaBuildInProject(projectRoot, serviceRoot, serviceName string) error {
	for _, name := range []string{"pom.xml", "src"} {
		if _, err := os.Stat(filepath.Join(serviceRoot, name)); err != nil {
			return exterrors.Validation("unsupported_spring_project",
				fmt.Sprintf("service %q is missing required Maven project path %q", serviceName, name),
				"use a Maven Wrapper Spring Boot project")
		}
	}
	return findContainedMavenWrapper(projectRoot, serviceRoot, serviceName)
}

func findContainedMavenWrapper(projectRoot, serviceRoot, serviceName string) error {
	resolvedProject, err := filepath.Abs(projectRoot)
	if err != nil {
		return err
	}
	resolvedProject, err = filepath.EvalSymlinks(resolvedProject)
	if err != nil {
		return err
	}
	resolvedService, err := filepath.Abs(serviceRoot)
	if err != nil {
		return err
	}
	resolvedService, err = filepath.EvalSymlinks(resolvedService)
	if err != nil {
		return err
	}
	projectInfo, err := os.Stat(resolvedProject)
	if err != nil {
		return err
	}

	wrapperProps := filepath.Join(".mvn", "wrapper", "maven-wrapper.properties")
	missingPath := "mvnw"
	for current := resolvedService; ; current = filepath.Dir(current) {
		info, statErr := os.Lstat(current)
		if statErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			break
		}
		hasMvnw := springmodel.RegularContainedFile(resolvedProject, filepath.Join(current, "mvnw"))
		hasProps := springmodel.RegularContainedFile(resolvedProject, filepath.Join(current, wrapperProps))
		if hasMvnw && hasProps {
			return nil
		}
		if hasMvnw && !hasProps {
			missingPath = wrapperProps
		}
		if os.SameFile(info, projectInfo) || filepath.Dir(current) == current {
			break
		}
	}
	return exterrors.Validation("unsupported_spring_project",
		fmt.Sprintf("service %q is missing required Maven project path %q", serviceName, missingPath),
		"use a Maven Wrapper Spring Boot project")
}
