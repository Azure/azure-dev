// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package packaging

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"azurespringboot/internal/springmodel"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

func validateRawServiceConfiguration(serviceName string, service map[string]any) error {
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

func validateServiceConfiguration(service *azdext.ServiceConfig) error {
	if service == nil {
		return validationError("missing_service_config", "service configuration is missing", "check azure.yaml")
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
	return validationError(
		"unsupported_spring_service_configuration",
		fmt.Sprintf(
			"service %q contains unsupported springbootapp configuration: %s",
			serviceName,
			strings.Join(keys, ", "),
		),
		"check the service configuration and retry",
	)
}

// validateSpringBuild validates local packaging inputs without changing authored files.
func validateSpringBuild(project *azdext.ProjectConfig, service *azdext.ServiceConfig) error {
	if err := validateServiceConfiguration(service); err != nil {
		return err
	}
	_, err := servicePath(project, service)
	return err
}

func validateJavaBuildInProject(projectRoot, serviceRoot, serviceName string) error {
	for _, name := range []string{"pom.xml", "src"} {
		if _, err := os.Stat(filepath.Join(serviceRoot, name)); err != nil {
			return validationError("unsupported_spring_project",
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
	return validationError("unsupported_spring_project",
		fmt.Sprintf("service %q is missing required Maven project path %q", serviceName, missingPath),
		"use a Maven Wrapper Spring Boot project")
}
