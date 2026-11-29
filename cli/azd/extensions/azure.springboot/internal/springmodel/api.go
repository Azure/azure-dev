// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package springmodel

import (
	"context"
	"io"
)

// AzurePostgreSQLPlugin is the pgJDBC Entra authentication plugin class name.
const AzurePostgreSQLPlugin = azurePostgreSQLPlugin

// ConfigInput describes the source, archive, and runtime inputs for Spring configuration loading.
type ConfigInput struct {
	Root         string
	JarPath      string
	Environment  map[string]string
	AllowPending bool
}

// Dependencies summarizes the database-related dependencies discovered for a Spring service.
type Dependencies struct {
	Database      bool
	H2            bool
	PostgreSQL    bool
	AzureIdentity bool
	AzureJDBC     bool
}

// PackagedDependencies returns the dependencies classified from a packaged Spring Boot JAR, when present.
func (c *Configuration) PackagedDependencies() *Dependencies {
	if c == nil || c.packaged == nil {
		return nil
	}
	deps := *c.packaged
	return &deps
}

// DiscoveredDatasource represents the effective datasource inferred from Spring configuration and dependencies.
type DiscoveredDatasource struct {
	Engine             DatabaseType
	Authentication     DatabaseAuthentication
	Host               string
	Port               int
	Name               string
	Username           string
	ClientID           string
	ClientIDConfigured bool
	SelectionPending   bool
}

// LoadConfiguration loads and normalizes effective Spring Boot configuration from source or JAR inputs.
func LoadConfiguration(ctx context.Context, input ConfigInput) (*Configuration, error) {
	return loadSpringConfiguration(ctx, input)
}

// ReadConfigurationData reads a bounded Spring configuration or Bicep parameter document.
func ReadConfigurationData(reader io.Reader) ([]byte, error) {
	return readSpringConfigurationData(reader)
}

// ReadDependenciesInProject inspects a Maven module and its contained parent POM hierarchy.
func ReadDependenciesInProject(ctx context.Context, projectRoot, serviceRoot string) (Dependencies, error) {
	return readSpringDependenciesInProject(ctx, projectRoot, serviceRoot)
}

// InferDatasource infers the effective Spring datasource from normalized configuration and dependencies.
func InferDatasource(
	cfg *Configuration, dependencies Dependencies, requireFinal bool,
) (*DiscoveredDatasource, error) {
	return inferSpringDatasource(cfg, dependencies, requireFinal)
}
