// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package packaging

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
	return findContainedMavenWrapperForOS(projectRoot, serviceRoot, serviceName, runtime.GOOS)
}

func mavenWrapperNamesForOS(goos string) (required string, executable []string, checked []string) {
	if goos == "windows" {
		return "mvnw.cmd",
			[]string{"mvnw.com", "mvnw.exe", "mvnw.bat", "mvnw.cmd"},
			[]string{"mvnw.com", "mvnw.exe", "mvnw.bat", "mvnw.cmd", "mvnw"}
	}
	return "mvnw", []string{"mvnw"}, []string{"mvnw"}
}

func findContainedMavenWrapperForOS(projectRoot, serviceRoot, serviceName, goos string) error {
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

	requiredWrapper, executableWrappers, checkedWrappers := mavenWrapperNamesForOS(goos)
	wrapperProps := filepath.Join(".mvn", "wrapper", "maven-wrapper.properties")
	missingPath := requiredWrapper
	for current := resolvedService; ; current = filepath.Dir(current) {
		info, statErr := os.Lstat(current)
		if statErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			break
		}

		// Reject any nearer wrapper entry that cannot be verified as a regular contained file
		// so native Maven lookup cannot execute a nearer symlinked or shadowed wrapper.
		hasNearerExecutable := false
		for _, candidate := range checkedWrappers {
			candidatePath := filepath.Join(current, candidate)
			_, lstatErr := os.Lstat(candidatePath)
			if errors.Is(lstatErr, os.ErrNotExist) {
				continue
			}
			if lstatErr != nil || !springmodel.RegularContainedFile(resolvedProject, candidatePath) {
				return exterrors.Validation(
					"unsupported_spring_project",
					fmt.Sprintf("service %q has an invalid or outside-project Maven wrapper %q", serviceName, candidate),
					"use a regular Maven Wrapper checked into the azd project",
				)
			}
			if slices.Contains(executableWrappers, candidate) {
				hasNearerExecutable = true
			}
		}

		hasRequired := springmodel.RegularContainedFile(resolvedProject, filepath.Join(current, requiredWrapper))
		hasProps := springmodel.RegularContainedFile(resolvedProject, filepath.Join(current, wrapperProps))
		if hasRequired && hasProps {
			return nil
		}
		if hasRequired && !hasProps {
			return exterrors.Validation(
				"unsupported_spring_project",
				fmt.Sprintf("service %q is missing required Maven project path %q", serviceName, wrapperProps),
				"use a Maven Wrapper Spring Boot project",
			)
		}
		if hasNearerExecutable {
			return exterrors.Validation(
				"unsupported_spring_project",
				fmt.Sprintf("service %q is missing required Maven project path %q", serviceName, requiredWrapper),
				"use a Maven Wrapper Spring Boot project",
			)
		}
		if os.SameFile(info, projectInfo) || filepath.Dir(current) == current {
			break
		}
	}
	return exterrors.Validation("unsupported_spring_project",
		fmt.Sprintf("service %q is missing required Maven project path %q", serviceName, missingPath),
		"use a Maven Wrapper Spring Boot project")
}
