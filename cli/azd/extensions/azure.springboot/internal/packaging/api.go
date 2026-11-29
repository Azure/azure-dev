// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package packaging

import (
	"context"

	"azurespringboot/internal/exterrors"
	"azurespringboot/internal/springmodel"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	azdexec "github.com/azure/azure-dev/cli/azd/pkg/exec"
)

const (
	// SpringDockerfile is the generated Microsoft Build of OpenJDK 17 container recipe.
	SpringDockerfile = springDockerfile
	// StagedJarName is the normalized executable JAR filename inside the staging context.
	StagedJarName = stagedJarName
	// SpringHost is the canonical service-target host name.
	SpringHost = springmodel.SpringHost
)

func validationError(code, message, suggestion string) error {
	return exterrors.Validation(code, message, suggestion)
}

func nonDisclosureError(err error) error {
	return exterrors.NonDisclosureError(err)
}

// StagedContainerContext wraps the isolated temporary build context for a Spring Boot image.
type StagedContainerContext = stagedContainerContext

// Directory returns the staged container build context directory.
func (c *stagedContainerContext) Directory() string {
	return c.directory
}

// Cleanup removes the staged container build context after verifying file integrity.
func (c *stagedContainerContext) Cleanup() error {
	return c.cleanup()
}

// RuntimeImageBuilder builds a local container image from a StagedContainerContext.
type RuntimeImageBuilder = runtimeImageBuilder

// NewRuntimeImageBuilder creates a Docker-backed RuntimeImageBuilder.
func NewRuntimeImageBuilder(runner azdexec.CommandRunner) RuntimeImageBuilder {
	return newRuntimeImageBuilder(runner)
}

// ServicePath resolves and validates a contained Maven Spring Boot service directory.
func ServicePath(project *azdext.ProjectConfig, service *azdext.ServiceConfig) (string, error) {
	return servicePath(project, service)
}

// FindSpringJar resolves and validates the packaged Maven app.jar artifact.
func FindSpringJar(serviceContext *azdext.ServiceContext) (string, error) {
	return findSpringJar(serviceContext)
}

// PrepareContainerContext stages the packaged JAR and generated Java 17 Dockerfile in a fresh temp directory.
func PrepareContainerContext(
	ctx context.Context,
	project *azdext.ProjectConfig,
	service *azdext.ServiceConfig,
	serviceContext *azdext.ServiceContext,
) (*StagedContainerContext, error) {
	return prepareContainerContext(ctx, project, service, serviceContext)
}

// ValidateRawServiceConfiguration rejects unsupported raw YAML keys on a Spring service map.
func ValidateRawServiceConfiguration(serviceName string, service map[string]any) error {
	return validateRawServiceConfiguration(serviceName, service)
}

// ValidateServiceConfiguration rejects unsupported authored top-level properties on a Spring service.
func ValidateServiceConfiguration(service *azdext.ServiceConfig) error {
	return validateServiceConfiguration(service)
}

// ValidateSpringBuild validates local Maven packaging inputs without modifying authored files.
func ValidateSpringBuild(project *azdext.ProjectConfig, service *azdext.ServiceConfig) error {
	return validateSpringBuild(project, service)
}
