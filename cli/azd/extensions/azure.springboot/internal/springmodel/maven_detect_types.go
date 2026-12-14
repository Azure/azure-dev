// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package springmodel

// Provenance kind constants describing where a detected fact originated.
const (
	ProvenancePOMParent     = "pom_parent"
	ProvenancePOMProperty   = "pom_property"
	ProvenancePOMPlugin     = "pom_plugin"
	ProvenancePOMDependency = "pom_dependency"
	ProvenancePOMBOM        = "pom_bom"
	ProvenanceSpringConfig  = "spring_config"
	ProvenanceJavaSource    = "java_source"
	ProvenanceDefault       = "default"
)

// Skip reason constants for Maven modules that are not deployable Spring Boot services.
const (
	SkipReasonParentPOM = "parent_pom"
	SkipReasonLibrary   = "library"
	SkipReasonTestOnly  = "test_only"
	SkipReasonBuildOnly = "build_only"
	SkipReasonNonSpring = "non_spring"
)

// Diagnostic severity constants.
const (
	DiagnosticSeverityWarning = "warning"
	DiagnosticSeverityInfo    = "info"
)

// Initial supported Azure resource kinds classified from Maven dependencies.
const (
	ResourceKindPostgreSQL      = "postgresql"
	ResourceKindAzureStorage    = "azure-storage"
	ResourceKindAzureServiceBus = "azure-servicebus"
	ResourceKindAzureKeyVault   = "azure-keyvault"
)

// Provenance traces a detected attribute back to its source file and mechanism.
type Provenance struct {
	SourceFile string `json:"sourceFile,omitempty"`
	Kind       string `json:"kind"`
	Detail     string `json:"detail,omitempty"`
}

// MavenDetectionResult is the deterministic, JSON-serializable output of static Maven Spring Boot detection.
type MavenDetectionResult struct {
	Matched        bool                    `json:"matched"`
	RootPath       string                  `json:"rootPath,omitempty"`
	BuildTool      string                  `json:"buildTool,omitempty"`
	HasWrapper     bool                    `json:"hasWrapper,omitempty"`
	Services       []DetectedSpringService `json:"services,omitempty"`
	SkippedModules []SkippedMavenModule    `json:"skippedModules,omitempty"`
	Diagnostics    []DetectionDiagnostic   `json:"diagnostics,omitempty"`
}

// DetectedSpringService describes a runnable Spring Boot Maven module discovered via static analysis.
type DetectedSpringService struct {
	ModulePath        string                     `json:"modulePath"`
	GroupID           string                     `json:"groupId,omitempty"`
	ArtifactID        string                     `json:"artifactId"`
	Name              string                     `json:"name,omitempty"`
	Packaging         string                     `json:"packaging"`
	EntryPoint        *EntryPoint                `json:"entryPoint,omitempty"`
	JavaVersion       *DetectedJavaVersion       `json:"javaVersion,omitempty"`
	SpringBootVersion *DetectedSpringBootVersion `json:"springBootVersion,omitempty"`
	ApplicationPort   int                        `json:"applicationPort,omitempty"`
	ManagementPort    int                        `json:"managementPort,omitempty"`
	ContextPath       string                     `json:"contextPath,omitempty"`
	Actuator          *ActuatorConfig            `json:"actuator,omitempty"`
	ActiveProfiles    []string                   `json:"activeProfiles,omitempty"`
	AvailableProfiles []string                   `json:"availableProfiles,omitempty"`
	ServiceReferences []ServiceReference         `json:"serviceReferences,omitempty"`
	Resources         []DetectedResource         `json:"resources,omitempty"`
	OtherDependencies []MavenDependency          `json:"otherDependencies,omitempty"`
}

// EntryPoint identifies the main Spring Boot application class for a module.
type EntryPoint struct {
	ClassName  string     `json:"className"`
	Provenance Provenance `json:"provenance"`
}

// DetectedJavaVersion records the statically configured Java version and its provenance.
type DetectedJavaVersion struct {
	Value      string     `json:"value"`
	Provenance Provenance `json:"provenance"`
}

// DetectedSpringBootVersion records the parsed Spring Boot version and its provenance.
type DetectedSpringBootVersion struct {
	Major      int        `json:"major"`
	Minor      int        `json:"minor"`
	Patch      int        `json:"patch"`
	Raw        string     `json:"raw"`
	Provenance Provenance `json:"provenance"`
}

// ActuatorConfig describes Spring Boot Actuator endpoints and health probe settings.
type ActuatorConfig struct {
	Enabled       bool       `json:"enabled"`
	BasePath      string     `json:"basePath,omitempty"`
	ProbesEnabled bool       `json:"probesEnabled,omitempty"`
	HealthPath    string     `json:"healthPath,omitempty"`
	LivenessPath  string     `json:"livenessPath,omitempty"`
	ReadinessPath string     `json:"readinessPath,omitempty"`
	Provenance    Provenance `json:"provenance"`
}

// ServiceReference records a sibling service URL reference found in Spring configuration.
type ServiceReference struct {
	TargetModule string     `json:"targetModule"`
	PropertyKey  string     `json:"propertyKey"`
	EnvVar       string     `json:"envVar,omitempty"`
	Provenance   Provenance `json:"provenance"`
}

// DetectedResource represents a recognized Azure backing resource inferred from Maven dependencies.
type DetectedResource struct {
	Kind       string     `json:"kind"`
	GroupID    string     `json:"groupId"`
	ArtifactID string     `json:"artifactId"`
	Version    string     `json:"version,omitempty"`
	Scope      string     `json:"scope,omitempty"`
	Provenance Provenance `json:"provenance"`
}

// MavenDependency represents an effective runtime/compile dependency not mapped to a known resource kind.
type MavenDependency struct {
	GroupID    string     `json:"groupId"`
	ArtifactID string     `json:"artifactId"`
	Version    string     `json:"version,omitempty"`
	Scope      string     `json:"scope,omitempty"`
	Type       string     `json:"type,omitempty"`
	Optional   bool       `json:"optional,omitempty"`
	Provenance Provenance `json:"provenance"`
}

// SkippedMavenModule records a Maven module that was inspected and excluded as a non-service module.
type SkippedMavenModule struct {
	ModulePath string `json:"modulePath"`
	GroupID    string `json:"groupId,omitempty"`
	ArtifactID string `json:"artifactId,omitempty"`
	Packaging  string `json:"packaging,omitempty"`
	Reason     string `json:"reason"`
	Detail     string `json:"detail,omitempty"`
}

// DetectionDiagnostic reports non-blocking warnings or informational notices collected during detection.
type DetectionDiagnostic struct {
	Severity   string `json:"severity"`
	Code       string `json:"code"`
	ModulePath string `json:"modulePath,omitempty"`
	SourceFile string `json:"sourceFile,omitempty"`
	Message    string `json:"message"`
}
