// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/azure"
	"github.com/azure/azure-dev/cli/azd/pkg/exec"
	"github.com/azure/azure-dev/cli/azd/pkg/infra"
	"github.com/azure/azure-dev/cli/azd/pkg/input"
	"github.com/azure/azure-dev/cli/azd/pkg/osutil"
	"github.com/azure/azure-dev/cli/azd/pkg/output/ux"
	"github.com/azure/azure-dev/cli/azd/pkg/tools/bicep"
)

// armField is a generic JSON field that gracefully handles both structured values and
// ARM template expression strings. ARM templates compiled from Bicep may emit fields as
// expression strings (e.g. "[if(equals(...))]") when conditional logic is used, instead
// of the expected typed object.
//
// Use [armField.Value] for typed access (returns ok=false if the raw JSON cannot be parsed
// as T), and [armField.Raw] for the underlying JSON regardless of shape.
type armField[T any] struct {
	raw json.RawMessage
}

// HasValue reports whether the field was present and non-null in the JSON input.
func (f armField[T]) HasValue() bool {
	return len(f.raw) > 0 && !bytes.Equal(f.raw, []byte("null"))
}

// Value attempts to unmarshal the raw JSON into the typed representation T.
// It returns the parsed value and true on success, or the zero value and false
// if the field is absent, null, or not representable as T (e.g. an ARM expression string).
func (f armField[T]) Value() (T, bool) {
	var v T
	if !f.HasValue() {
		return v, false
	}
	if err := json.Unmarshal(f.raw, &v); err != nil {
		return v, false
	}
	return v, true
}

// Raw returns the underlying JSON bytes exactly as they appeared in the input.
// Returns nil if the field was absent from the JSON.
func (f armField[T]) Raw() json.RawMessage {
	return f.raw
}

// UnmarshalJSON stores the raw JSON bytes for deferred parsing.
func (f *armField[T]) UnmarshalJSON(data []byte) error {
	f.raw = append(json.RawMessage(nil), data...)
	return nil
}

// IsZero reports whether the field is absent (no raw JSON stored).
// This is used by encoding/json's omitzero tag to omit the field during marshaling.
func (f armField[T]) IsZero() bool {
	return f.raw == nil
}

// MarshalJSON writes the stored raw JSON bytes, or null if no value was stored.
func (f armField[T]) MarshalJSON() ([]byte, error) {
	if f.raw == nil {
		return []byte("null"), nil
	}
	return f.raw, nil
}

// armTemplateResource represents a single resource declaration within an ARM template.
// It follows the schema defined at:
// https://learn.microsoft.com/azure/azure-resource-manager/templates/resource-declaration
type armTemplateResource struct {
	// ID is the fully resolved resource ID emitted for predicted snapshot resources.
	ID string `json:"id,omitempty"`
	// Type is the resource type including namespace (e.g. "Microsoft.Storage/storageAccounts").
	Type string `json:"type"`
	// APIVersion is the REST API version to use for the resource (e.g. "2023-01-01").
	APIVersion string `json:"apiVersion"`
	// Name is the name of the resource, may contain ARM template expressions.
	Name string `json:"name"`
	// Location is the deployment location for the resource.
	Location string `json:"location,omitempty"`
	// Tags holds resource tags, which may be a map[string]string literal or an ARM expression string.
	Tags armField[map[string]string] `json:"tags,omitzero"`
	// DependsOn lists symbolic names or resource IDs of resources that must be deployed first.
	DependsOn []string `json:"dependsOn,omitempty"`
	// Kind is the resource kind (e.g. "StorageV2" for storage or "app,linux" for web apps).
	Kind string `json:"kind,omitempty"`
	// SKU is the pricing tier / SKU for the resource.
	SKU armField[armTemplateSKU] `json:"sku,omitzero"`
	// Plan is the marketplace plan for the resource.
	Plan armField[armTemplatePlan] `json:"plan,omitzero"`
	// Identity is the managed identity configuration for the resource.
	Identity armField[armTemplateIdentity] `json:"identity,omitzero"`
	// Properties is the resource-specific configuration. Kept as json.RawMessage because each
	// resource type has a different properties schema with no single typed representation.
	Properties json.RawMessage `json:"properties,omitempty"`
	// Condition is an expression that evaluates to true/false controlling whether the resource is deployed.
	Condition any `json:"condition,omitempty"`
	// Copy defines iteration for deploying multiple instances.
	Copy armField[armTemplateCopy] `json:"copy,omitzero"`
	// Comments are optional authoring comments.
	Comments string `json:"comments,omitempty"`
	// Scope is used when deploying extension resources or cross-scope resources.
	Scope string `json:"scope,omitempty"`
	// Resources are child resources nested inside this resource declaration.
	// Uses armTemplateResources to handle both array and symbolic-name map formats.
	Resources armTemplateResources `json:"resources,omitempty"`
	// Zones lists Availability Zones for the resource.
	Zones armField[[]string] `json:"zones,omitzero"`
}

// armTemplateSKU represents the SKU block of an ARM resource.
type armTemplateSKU struct {
	Name     string `json:"name"`
	Tier     string `json:"tier,omitempty"`
	Size     string `json:"size,omitempty"`
	Family   string `json:"family,omitempty"`
	Capacity *int   `json:"capacity,omitempty"`
}

// armTemplatePlan represents a marketplace plan block.
type armTemplatePlan struct {
	Name          string `json:"name"`
	Publisher     string `json:"publisher,omitempty"`
	Product       string `json:"product,omitempty"`
	PromotionCode string `json:"promotionCode,omitempty"`
	Version       string `json:"version,omitempty"`
}

// armTemplateIdentity represents the managed identity configuration.
type armTemplateIdentity struct {
	Type                   string                            `json:"type"`
	UserAssignedIdentities map[string]armTemplateIdentityRef `json:"userAssignedIdentities,omitempty"`
}

// armTemplateIdentityRef is an entry in userAssignedIdentities (value is typically empty).
type armTemplateIdentityRef struct {
	ClientID    string `json:"clientId,omitempty"`
	PrincipalID string `json:"principalId,omitempty"`
}

// armTemplateCopy describes the copy/iteration loop for a resource.
type armTemplateCopy struct {
	Name      string `json:"name"`
	Count     any    `json:"count"`               // can be int or expression string
	Mode      string `json:"mode,omitempty"`      // "serial" or "parallel" (default)
	BatchSize *int   `json:"batchSize,omitempty"` // used when mode is "serial"
}

// armTemplateVariable represents a variable value in the template. Variables can hold any JSON type.
type armTemplateVariable = json.RawMessage

// armTemplateFunction represents a user-defined function in an ARM template.
type armTemplateFunction struct {
	Namespace string                       `json:"namespace"`
	Members   map[string]armTemplateMember `json:"members"`
}

// armTemplateMember represents a single member in a user-defined function namespace.
type armTemplateMember struct {
	Parameters []armTemplateMemberParameter `json:"parameters,omitempty"`
	Output     armTemplateMemberOutput      `json:"output"`
}

// armTemplateMemberParameter is a parameter declaration inside a user-defined function.
type armTemplateMemberParameter struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// armTemplateMemberOutput is the output declaration of a user-defined function.
type armTemplateMemberOutput struct {
	Type  string `json:"type"`
	Value any    `json:"value"`
}

// armTemplateParameterDef is the parser's own representation of an ARM template parameter definition.
// This is intentionally separate from azure.ArmTemplateParameterDefinition to keep the parser self-contained.
type armTemplateParameterDef struct {
	Type                 string                     `json:"type"`
	Ref                  string                     `json:"$ref,omitempty"`
	DefaultValue         any                        `json:"defaultValue,omitempty"`
	AllowedValues        []any                      `json:"allowedValues,omitempty"`
	MinValue             *int                       `json:"minValue,omitempty"`
	MaxValue             *int                       `json:"maxValue,omitempty"`
	MinLength            *int                       `json:"minLength,omitempty"`
	MaxLength            *int                       `json:"maxLength,omitempty"`
	Metadata             map[string]json.RawMessage `json:"metadata,omitempty"`
	Description          string                     `json:"-"` // extracted from metadata
	Properties           map[string]json.RawMessage `json:"properties,omitempty"`
	PatternProperties    map[string]json.RawMessage `json:"patternProperties,omitempty"`
	Items                json.RawMessage            `json:"items,omitempty"`
	PrefixItems          []json.RawMessage          `json:"prefixItems,omitempty"`
	Discriminator        json.RawMessage            `json:"discriminator,omitempty"`
	AdditionalProperties json.RawMessage            `json:"additionalProperties,omitempty"`
	AllOf                []json.RawMessage          `json:"allOf,omitempty"`
	AnyOf                []json.RawMessage          `json:"anyOf,omitempty"`
	OneOf                []json.RawMessage          `json:"oneOf,omitempty"`
	Not                  json.RawMessage            `json:"not,omitempty"`
	If                   json.RawMessage            `json:"if,omitempty"`
	Then                 json.RawMessage            `json:"then,omitempty"`
	Else                 json.RawMessage            `json:"else,omitempty"`
}

// armTemplateOutputDef represents an output declaration in the ARM template.
type armTemplateOutputDef struct {
	Type      string           `json:"type"`
	Value     any              `json:"value"`
	Condition any              `json:"condition,omitempty"`
	Copy      *armTemplateCopy `json:"copy,omitempty"`
	Metadata  map[string]any   `json:"metadata,omitempty"`
}

// armTemplateResources is a custom type that handles both ARM template resource formats:
//   - Traditional (languageVersion 1.0): resources is a JSON array of resource objects.
//   - Symbolic name (languageVersion 2.0): resources is a JSON object keyed by symbolic names.
//
// Bicep compiles modules using languageVersion 2.0, so both formats must be supported.
type armTemplateResources []armTemplateResource

// UnmarshalJSON implements custom unmarshalling to handle both array and map resource formats.
func (r *armTemplateResources) UnmarshalJSON(data []byte) error {
	// Try array format first (traditional ARM templates)
	var arr []armTemplateResource
	if err := json.Unmarshal(data, &arr); err == nil {
		*r = arr
		return nil
	}

	// Try map/object format (languageVersion 2.0 symbolic name resources)
	var m map[string]armTemplateResource
	if err := json.Unmarshal(data, &m); err == nil {
		resources := make([]armTemplateResource, 0, len(m))
		for _, res := range m {
			resources = append(resources, res)
		}
		*r = resources
		return nil
	}

	return fmt.Errorf("resources must be a JSON array or object, got: %.40s", string(data))
}

// armTemplate is the parser's own comprehensive representation of a full ARM/JSON deployment template.
// Follows https://learn.microsoft.com/azure/azure-resource-manager/templates/syntax
type armTemplate struct {
	Schema          string                             `json:"$schema"`
	ContentVersion  string                             `json:"contentVersion"`
	LanguageVersion string                             `json:"languageVersion,omitempty"`
	APIProfile      string                             `json:"apiProfile,omitempty"`
	Parameters      map[string]armTemplateParameterDef `json:"parameters,omitempty"`
	Definitions     map[string]json.RawMessage         `json:"definitions,omitempty"`
	Variables       map[string]armTemplateVariable     `json:"variables,omitempty"`
	Functions       []armTemplateFunction              `json:"functions,omitempty"`
	Resources       armTemplateResources               `json:"resources"`
	Outputs         map[string]armTemplateOutputDef    `json:"outputs,omitempty"`
}

// ProvisionValidationCheckSeverity indicates the severity level of a validation check result.
type ProvisionValidationCheckSeverity int

const (
	// ProvisionValidationCheckWarning indicates a non-blocking issue that should be reported to the user.
	ProvisionValidationCheckWarning ProvisionValidationCheckSeverity = iota
	// ProvisionValidationCheckError indicates a blocking issue that should prevent deployment.
	ProvisionValidationCheckError
)

// ProvisionValidationCheckResult holds the outcome of a single validation check function.
type ProvisionValidationCheckResult struct {
	// Severity indicates whether this result is a warning or a blocking error.
	Severity ProvisionValidationCheckSeverity
	// IsCritical marks a non-blocking warning that defaults confirmation to No.
	IsCritical bool
	// DiagnosticID is a unique, stable identifier for this specific finding type
	// (e.g. "role_assignment_missing"). Used in telemetry to correlate actioned
	// warnings with deployment outcomes and to track error frequency over time.
	DiagnosticID string
	// Message is a human-readable description of the finding.
	Message string
	// Suggestion is an optional actionable recommendation for resolving the issue.
	// It should be dynamically generated with context-specific advice when possible.
	Suggestion string
	// Links is an optional list of reference links related to the finding.
	Links []ux.ProvisionValidationReportLink
}

// validationContext provides the data and utilities available to validation check functions.
// It acts as a bag of convenient values that checks may inspect to produce their results.
type validationContext struct {
	// Console provides user interaction capabilities (prompts, messages).
	Console input.Console
	// Props contains derived properties from analyzing the ARM template resources.
	Props resourcesProperties
	// ResourcesSnapshot is the raw JSON output from `bicep snapshot`, containing the fully
	// resolved deployment graph. It may be nil if the Bicep CLI was not available.
	ResourcesSnapshot json.RawMessage
	// SnapshotResources is the parsed list of predicted resources from the Bicep snapshot.
	// Each entry represents a resource that would be deployed, with resolved values.
	// It may be nil if the Bicep CLI was not available.
	SnapshotResources []armTemplateResource
	// EnvLocation is the resolved Azure location for the deployment scope. For RG
	// deployments this is the actual RG location or AZURE_LOCATION fallback. Checks
	// can use this when resources have unresolved locations.
	EnvLocation string
}

// extensionContext builds the map[string][]byte to send to extension validation checks.
// It includes the deployment artifacts and snapshot data that extensions need to perform
// validation. Internal-only fields (e.g., Props) used by core checks are not included.
// When new extension-relevant data is added to validationContext, add it here so
// extensions automatically receive it.
func (v *validationContext) extensionContext(
	armTemplate azure.RawArmTemplate,
	armParameters azure.ArmParameters,
) map[string][]byte {
	ctx := map[string][]byte{
		azdext.ValidationContextARMTemplate: []byte(armTemplate),
	}

	if paramsJSON := armParametersJSON(armParameters); paramsJSON != nil {
		ctx[azdext.ValidationContextARMParameters] = paramsJSON
	}

	if v.EnvLocation != "" {
		ctx[azdext.ValidationContextEnvLocation] = []byte(v.EnvLocation)
	}
	if len(v.ResourcesSnapshot) > 0 {
		ctx[azdext.ValidationContextResourcesSnapshot] = v.ResourcesSnapshot
	}
	if len(v.SnapshotResources) > 0 {
		if data, err := json.Marshal(v.SnapshotResources); err == nil {
			ctx[azdext.ValidationContextPredictedResources] = data
		}
	}

	return ctx
}

// snapshotResult represents the top-level structure of the Bicep snapshot JSON output.
type snapshotResult struct {
	PredictedResources []armTemplateResource `json:"predictedResources"`
}

// ProvisionValidationCheckFn is a function that performs a single provision validation check.
// It receives the execution context and a validationContext containing the console,
// analyzed resource properties, and the deployment snapshot.
// It returns zero or more results describing findings (or nil/empty if there is
// nothing to report) and an error if the check itself failed to execute.
type ProvisionValidationCheckFn func(
	ctx context.Context,
	valCtx *validationContext,
) ([]ProvisionValidationCheckResult, error)

// ProvisionValidationCheck pairs a unique rule identifier with its check function.
// The RuleID is a stable, unique string used in telemetry to identify which rule
// produced a result (e.g. for crash tracking). Each rule may emit results with
// different DiagnosticIDs to distinguish specific finding types.
type ProvisionValidationCheck struct {
	// RuleID is a unique, stable identifier for the rule (e.g. "role_assignment_permissions").
	RuleID string
	// Fn is the check function that performs the validation.
	Fn ProvisionValidationCheckFn
}

// provisionValidator provides local (client-side) validation of an ARM template before deployment.
// It parses the template and parameters to build a comprehensive view of all resources that would
// be deployed, enabling early detection of issues without making Azure API calls.
//
// Callers can register additional check functions via AddCheck before calling validate. Each
// registered function is invoked with the analyzed resource properties, and the results are
// collected and returned alongside the resource properties.
type provisionValidator struct {
	// modulePath is the absolute path to the source Bicep module (e.g. /project/infra/main.bicep).
	modulePath string
	// bicepCli is the Bicep CLI wrapper used to run bicep commands such as snapshot.
	bicepCli *bicep.Cli
	// target is the deployment scope (subscription or resource group) used to derive snapshot options.
	// It may be nil, in which case snapshot options are left empty.
	target infra.Deployment
	// envLocation is the Azure location to provide to the Bicep snapshot for resource group
	// deployments, enabling Bicep to resolve resourceGroup().location. This is looked up from
	// the actual resource group (when it exists) or falls back to AZURE_LOCATION.
	envLocation string
	// env holds azd environment variables (KEY=VALUE) passed to `bicep snapshot` so
	// readEnvironmentVariable(...) expressions in .bicepparam files evaluate consistently
	// with `bicep build-params`.
	env    []string
	checks []ProvisionValidationCheck
}

// newProvisionValidator creates a new instance of provisionValidator.
// modulePath is the path to the source Bicep module file (e.g. "infra/main.bicep").
// bicepCli is the Bicep CLI wrapper used to invoke bicep commands.
// target is the deployment scope used to populate snapshot options; it may be nil.
// envLocation is the resolved location for RG deployments (from RG lookup or AZURE_LOCATION).
// env is the environment variable slice (KEY=VALUE) passed to `bicep snapshot`.
func newProvisionValidator(
	modulePath string, bicepCli *bicep.Cli, target infra.Deployment, envLocation string, env []string,
) *provisionValidator {
	return &provisionValidator{
		modulePath:  modulePath,
		bicepCli:    bicepCli,
		target:      target,
		envLocation: envLocation,
		env:         slices.Clone(env),
	}
}

// AddCheck registers a validation check to be executed during validate.
// Checks are invoked in the order they are added.
func (l *provisionValidator) AddCheck(check ProvisionValidationCheck) {
	l.checks = append(l.checks, check)
}

// validate performs local provision validation on the given ARM template and parameters.
// It parses the template, resolves parameters, analyzes the resources, and then runs all
// registered check functions. It returns the validation context (for extension dispatch),
// the collected results from all checks, and an error if template parsing fails.
func (l *provisionValidator) validate(
	ctx context.Context,
	console input.Console,
	armTemplate azure.RawArmTemplate,
	armParameters azure.ArmParameters,
) (*validationContext, []ProvisionValidationCheckResult, error) {
	parsedTemplate, err := l.parseTemplate(armTemplate)
	if err != nil {
		return nil, nil, fmt.Errorf("parsing ARM template: %w", err)
	}

	// For .bicepparam files, use the original file unless parameter overrides are
	// configured. `bicep snapshot` does not apply BICEP_PARAMETERS_OVERRIDES, so
	// in that case generate a private parameter file from build-params'
	// resolved values. Snapshot stages a second copy with a relative using path.
	// For .bicep inputs, continue generating the file from the resolved
	// deployment parameters as before.
	bicepParamFile := l.modulePath
	generateResolvedParams := filepath.Ext(l.modulePath) != ".bicepparam" || hasBicepParameterOverrides(l.env)
	if generateResolvedParams {
		bicepFileName := filepath.Base(l.modulePath)
		if filepath.Ext(l.modulePath) == ".bicepparam" {
			// Do not materialize secure parameter values in a temporary file. Local
			// validation is advisory, so skip it when a populated override is secure
			// or its type is unresolved rather than risking writing secrets to disk.
			for name, definition := range parsedTemplate.Parameters {
				// ARM/Bicep parameter identifiers are case-insensitive, while the
				// compiled parameter JSON can preserve the assignment's casing.
				param, exists := findParameterAssignment(armParameters, name)
				if !exists || (param.Value == nil && param.KeyVaultReference == nil) {
					continue
				}

				// Resolve Bicep's local $ref definitions before deciding whether a
				// populated override is safe to materialize in a temporary file.
				// Ordinary user-defined object types are non-secure and should not
				// disable local validation. Unknown/external references remain unsafe.
				secure, resolved := parameterTypeIsSecure(definition, parsedTemplate.Definitions)
				if !resolved {
					log.Printf(
						"provision validation: skipping snapshot because overridden parameter %q "+
							"has an unresolved type",
						name,
					)
					return nil, nil, nil
				}

				if secure {
					log.Printf(
						"provision validation: skipping snapshot because overridden parameters "+
							"include secure parameter %q",
						name,
					)
					return nil, nil, nil
				}
			}
			bicepFileName, err = bicepParamUsingPath(l.modulePath)
			if err != nil {
				log.Printf(
					"provision validation: skipping snapshot because the bicepparam "+
						"using path could not be resolved: %v",
					err,
				)
				return nil, nil, nil
			}
		}
		moduleDir := filepath.Dir(l.modulePath)
		templatePath := bicepFileName
		if !filepath.IsAbs(templatePath) {
			templatePath = filepath.Join(moduleDir, templatePath)
		}
		templatePath, err = filepath.Abs(templatePath)
		if err != nil {
			log.Printf("provision validation: skipping snapshot because the template path could not be resolved: %v", err)
			return nil, nil, nil
		}
		bicepParamContent := generateBicepParam(templatePath, armParameters)
		privateDir, err := osutil.CreateOwnerOnlyTempDir("azd-validation-")
		if err != nil {
			log.Printf("provision validation: skipping snapshot because a private parameter directory could not be created: %v", err)
			return nil, nil, nil
		}
		bicepParamFile = filepath.Join(privateDir, "validation.bicepparam")
		defer func() {
			if removeErr := os.RemoveAll(privateDir); removeErr != nil {
				log.Printf("provision validation: failed to remove private parameter directory: %v", removeErr)
			}
		}()
		tmpFile, err := osutil.CreateOwnerOnly(bicepParamFile)
		if err != nil {
			log.Printf("provision validation: skipping snapshot because a private parameter file could not be created: %v", err)
			return nil, nil, nil
		}
		if _, err := tmpFile.WriteString(bicepParamContent); err != nil {
			_ = tmpFile.Close()
			log.Printf("provision validation: skipping snapshot because the private parameter file could not be written: %v", err)
			return nil, nil, nil
		}
		if err := tmpFile.Close(); err != nil {
			log.Printf("provision validation: skipping snapshot because the private parameter file could not be closed: %v", err)
			return nil, nil, nil
		}
	}

	// Build snapshot options from the deployment target scope.
	snapshotOpts := bicep.NewSnapshotOptions()
	if len(l.env) > 0 {
		snapshotOpts = snapshotOpts.WithEnv(l.env)
	}
	if l.target != nil {
		snapshotOpts = snapshotOpts.WithSubscriptionID(l.target.SubscriptionId())

		switch t := l.target.(type) {
		case *infra.ResourceGroupDeployment:
			snapshotOpts = snapshotOpts.WithResourceGroup(t.ResourceGroupName())
			// Pass the resolved location so Bicep can evaluate resourceGroup().location.
			// The caller resolves this from the actual RG (if it exists) or AZURE_LOCATION.
			if l.envLocation != "" {
				snapshotOpts = snapshotOpts.WithLocation(l.envLocation)
			}
		case *infra.SubscriptionDeployment:
			snapshotOpts = snapshotOpts.WithLocation(t.Location())
		}
	}

	// Run the Bicep snapshot command to produce a deployment snapshot from the bicepparam file.
	// The snapshot contains the fully resolved deployment graph with expressions evaluated,
	// conditions applied, and copy loops expanded.
	// If the snapshot fails (e.g., older Bicep binary without snapshot support), skip local
	// validation rather than blocking the deployment.
	data, err := l.bicepCli.Snapshot(ctx, bicepParamFile, snapshotOpts)
	if err != nil {
		log.Printf(
			"provision validation: skipping checks because the Bicep snapshot could not be generated (%s)",
			describeSnapshotFailure(err))
		return nil, nil, nil
	}

	var snapshot snapshotResult
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil, nil, fmt.Errorf("parsing bicep snapshot: %w", err)
	}

	props := analyzeResources(snapshot.PredictedResources)

	valCtx := &validationContext{
		Console:           console,
		Props:             props,
		ResourcesSnapshot: json.RawMessage(data),
		SnapshotResources: snapshot.PredictedResources,
		EnvLocation:       l.envLocation,
	}

	// Initialize to a non-nil empty slice so the caller can distinguish "checks ran
	// but found nothing" (empty slice) from "checks were skipped" (nil).
	results := []ProvisionValidationCheckResult{}
	for _, check := range l.checks {
		checkResults, err := check.Fn(ctx, valCtx)
		if err != nil {
			return valCtx, results, fmt.Errorf("validation check %q failed: %w", check.RuleID, err)
		}
		results = append(results, checkResults...)
	}

	return valCtx, results, nil
}

// parseTemplate unmarshals a raw ARM template into the parser's own armTemplate structure.
func (l *provisionValidator) parseTemplate(raw azure.RawArmTemplate) (*armTemplate, error) {
	var tmpl armTemplate
	if err := json.Unmarshal(raw, &tmpl); err != nil {
		return nil, fmt.Errorf("unmarshalling ARM template JSON: %w", err)
	}

	if tmpl.Schema == "" {
		return nil, fmt.Errorf("ARM template is missing required '$schema' property")
	}

	if tmpl.ContentVersion == "" {
		return nil, fmt.Errorf("ARM template is missing required 'contentVersion' property")
	}

	if len(tmpl.Resources) == 0 {
		return nil, fmt.Errorf("ARM template contains no resources")
	}

	return &tmpl, nil
}

// findParameterAssignment resolves an ARM parameter assignment without regard to case.
// ARM parameter identifiers are case-insensitive even when JSON preserves their spelling.
func findParameterAssignment(parameters azure.ArmParameters, templateName string) (azure.ArmParameter, bool) {
	for name, parameter := range parameters {
		if strings.EqualFold(name, templateName) {
			return parameter, true
		}
	}
	return azure.ArmParameter{}, false
}

// parameterTypeIsSecure determines whether a parameter schema contains a secure ARM
// type. Bicep emits user-defined parameter types as local JSON Schema $ref references.
// It returns resolved=false for references that cannot be resolved safely.
func parameterTypeIsSecure(
	definition armTemplateParameterDef,
	definitions map[string]json.RawMessage,
) (secure bool, resolved bool) {
	if definition.Type == "" && definition.Ref == "" {
		return false, false
	}
	raw, err := json.Marshal(definition)
	if err != nil {
		return false, false
	}
	return schemaContainsSecureType(raw, definitions, map[string]bool{})
}

func schemaContainsSecureType(
	raw json.RawMessage,
	definitions map[string]json.RawMessage,
	visited map[string]bool,
) (secure bool, resolved bool) {
	var booleanSchema bool
	if err := json.Unmarshal(raw, &booleanSchema); err == nil {
		return false, true
	}

	var schema armTemplateParameterDef
	if err := json.Unmarshal(raw, &schema); err != nil {
		return false, false
	}

	if azure.IsSecuredARMType(schema.Type) {
		return true, true
	}

	if schema.Ref != "" {
		if !strings.HasPrefix(schema.Ref, "#/definitions/") {
			return false, false
		}
		name := strings.TrimPrefix(schema.Ref, "#/definitions/")
		name = strings.ReplaceAll(strings.ReplaceAll(name, "~1", "/"), "~0", "~")
		definition, ok := definitions[name]
		if !ok {
			return false, false
		}
		if !visited[name] {
			visited[name] = true
			secure, resolved := schemaContainsSecureType(definition, definitions, visited)
			delete(visited, name)
			if !resolved || secure {
				return secure, resolved
			}
		}
	}

	// Traverse only JSON Schema keywords whose values are schemas. In particular,
	// properties is a map of property names to schemas: names such as "type",
	// "metadata", and "description" are valid user properties, not keywords here.
	children := make([]json.RawMessage, 0,
		len(schema.Properties)+len(schema.PatternProperties)+len(schema.AllOf)+
			len(schema.AnyOf)+len(schema.OneOf)+7)
	for _, propertySchema := range schema.Properties {
		children = append(children, propertySchema)
	}
	for _, propertySchema := range schema.PatternProperties {
		children = append(children, propertySchema)
	}
	children = append(children, schema.PrefixItems...)
	if len(schema.Items) > 0 {
		// JSON Schema permits boolean schemas for items. Both true (unconstrained)
		// and false (no valid items) are resolved and contain no nested schema.
		var itemsValue any
		if err := json.Unmarshal(schema.Items, &itemsValue); err != nil {
			return false, false
		}
		switch itemsValue.(type) {
		case map[string]any:
			children = append(children, schema.Items)
		case []any:
			var tupleItems []json.RawMessage
			if err := json.Unmarshal(schema.Items, &tupleItems); err != nil {
				return false, false
			}
			children = append(children, tupleItems...)
		case bool:
			// Boolean item schema; nothing to traverse.
		default:
			return false, false
		}
	}
	if len(schema.Discriminator) > 0 {
		var discriminator struct {
			Mapping map[string]json.RawMessage `json:"mapping"`
		}
		if err := json.Unmarshal(schema.Discriminator, &discriminator); err != nil {
			return false, false
		}
		for _, branch := range discriminator.Mapping {
			children = append(children, branch)
		}
	}
	if len(schema.AdditionalProperties) > 0 {
		var additional any
		if err := json.Unmarshal(schema.AdditionalProperties, &additional); err != nil {
			return false, false
		}
		if _, isSchema := additional.(map[string]any); isSchema {
			children = append(children, schema.AdditionalProperties)
		}
	}
	children = append(children, schema.AllOf...)
	children = append(children, schema.AnyOf...)
	children = append(children, schema.OneOf...)
	for _, conditional := range []json.RawMessage{schema.Not, schema.If, schema.Then, schema.Else} {
		if len(conditional) > 0 {
			children = append(children, conditional)
		}
	}
	for _, child := range children {
		secure, resolved := schemaContainsSecureType(child, definitions, visited)
		if !resolved || secure {
			return secure, resolved
		}
	}

	return false, true
}

// hasBicepParameterOverrides reports whether BICEP_PARAMETERS_OVERRIDES contains
// at least one parameter override. An empty or absent object does not require a
// generated parameter file.
func hasBicepParameterOverrides(env []string) bool {
	// CommandRunner appends the supplied environment to os.Environ(), so the
	// last matching entry wins. Mirror that behavior here, including inherited
	// shell variables when azd did not explicitly override the key.
	var value string
	found := false
	for i := len(env) - 1; i >= 0; i-- {
		key, candidate, ok := strings.Cut(env[i], "=")
		if !ok || !environmentKeyEqual(key, "BICEP_PARAMETERS_OVERRIDES") {
			continue
		}
		value, found = candidate, true
		break
	}
	if !found {
		value, found = os.LookupEnv("BICEP_PARAMETERS_OVERRIDES")
	}
	if !found || strings.TrimSpace(value) == "" {
		return false
	}
	var overrides map[string]json.RawMessage
	if err := json.Unmarshal([]byte(value), &overrides); err != nil {
		// Bicep accepts JSON-like override syntax (including trailing commas)
		// beyond encoding/json. Never assume an unparseable nonblank value is inactive.
		return true
	}
	return len(overrides) > 0
}

func environmentKeyEqual(left, right string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(left, right)
	}
	return left == right
}

// bicepParamUsingPath returns the path from a .bicepparam `using` declaration.
// The returned path is resolved against the source parameter file's directory
// before validation writes its parameter file into private temporary staging.
func bicepParamUsingPath(paramFile string) (string, error) {
	content, err := os.ReadFile(paramFile)
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", paramFile, err)
	}

	// Ignore comments without changing quoted strings. A line-based search alone
	// can mistake a commented-out declaration for the active `using` statement.
	commentFreeContent := stripBicepComments(string(content))
	for line := range strings.SplitSeq(commentFreeContent, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "using ") {
			continue
		}
		declaration := strings.TrimSpace(strings.TrimPrefix(line, "using "))
		if declaration == "none" {
			return "", fmt.Errorf("%s does not declare a Bicep template", paramFile)
		}
		if len(declaration) >= 2 && (declaration[0] == '\'' || declaration[0] == '"') {
			quote := declaration[0]
			if end := strings.IndexByte(declaration[1:], quote); end >= 0 {
				return declaration[1 : end+1], nil
			}
		}
		return "", fmt.Errorf("invalid using declaration in %s", paramFile)
	}
	return "", fmt.Errorf("no using declaration found in %s", paramFile)
}

// stripBicepComments removes line and block comments while preserving strings
// and line boundaries, so declarations inside comments cannot be interpreted.
func stripBicepComments(source string) string {
	const (
		normal = iota
		singleQuoted
		doubleQuoted
		lineComment
		blockComment
	)
	state := normal
	var out strings.Builder
	out.Grow(len(source))
	for i := 0; i < len(source); i++ {
		ch := source[i]
		next := byte(0)
		if i+1 < len(source) {
			next = source[i+1]
		}
		switch state {
		case normal:
			switch {
			case ch == '\'':
				state = singleQuoted
				out.WriteByte(ch)
			case ch == '"':
				state = doubleQuoted
				out.WriteByte(ch)
			case ch == '/' && next == '/':
				state = lineComment
				i++
				out.WriteString("  ")
			case ch == '/' && next == '*':
				state = blockComment
				i++
				out.WriteString("  ")
			default:
				out.WriteByte(ch)
			}
		case singleQuoted, doubleQuoted:
			out.WriteByte(ch)
			if ch == '\\' && i+1 < len(source) {
				i++
				out.WriteByte(source[i])
			} else if (state == singleQuoted && ch == '\'') || (state == doubleQuoted && ch == '"') {
				state = normal
			}
		case lineComment:
			if ch == '\n' {
				out.WriteByte(ch)
				state = normal
			} else {
				out.WriteByte(' ')
			}
		case blockComment:
			if ch == '*' && next == '/' {
				out.WriteString("  ")
				i++
				state = normal
			} else if ch == '\n' {
				out.WriteByte(ch)
			} else {
				out.WriteByte(' ')
			}
		}
	}
	return out.String()
}

// generateBicepParam produces a .bicepparam file content string from the given ARM parameters
// and the name of the Bicep file they target. The output follows the Bicep parameters file
// format:
//
//	using '<bicepFile>'
//
//	param <name> = <value>
//
// Parameter names are emitted in sorted order for deterministic output. Values are serialized
// as Bicep literals: strings use single quotes, arrays and objects use JSON-like syntax with
// single-quoted string values, booleans and numbers are written as-is, and null produces the
// Bicep null keyword. Key Vault references are skipped because they cannot be represented
// directly as Bicep parameter values.
func generateBicepParam(bicepFile string, params azure.ArmParameters) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("using '%s'\n", bicepFile))

	for _, name := range slices.Sorted(maps.Keys(params)) {
		param := params[name]

		// Key Vault references cannot be expressed as bicepparam values; skip them.
		if param.KeyVaultReference != nil {
			continue
		}

		sb.WriteString(fmt.Sprintf("\nparam %s = %s\n", name, toBicepValue(param.Value)))
	}

	return sb.String()
}

// toBicepValue converts a Go value into its Bicep literal representation.
// Supported types: string→'single-quoted', bool→true/false, nil→null,
// numeric types→number literal, arrays→[...], maps/objects→{key: value}.
func toBicepValue(v any) string {
	if v == nil {
		return "null"
	}

	switch val := v.(type) {
	case string:
		// Bicep strings use single quotes; escape quotes and interpolation markers with backslashes.
		escaped := escapeBicepString(val)
		return fmt.Sprintf("'%s'", escaped)
	case bool:
		if val {
			return "true"
		}
		return "false"
	case json.Number:
		return val.String()
	case float64:
		// JSON numbers decode as float64 by default.
		if val == float64(int64(val)) {
			return fmt.Sprintf("%d", int64(val))
		}
		return fmt.Sprintf("%g", val)
	case float32:
		if val == float32(int32(val)) {
			return fmt.Sprintf("%d", int32(val))
		}
		return fmt.Sprintf("%g", val)
	case int:
		return fmt.Sprintf("%d", val)
	case int64:
		return fmt.Sprintf("%d", val)
	case []any:
		items := make([]string, 0, len(val))
		for _, item := range val {
			items = append(items, toBicepValue(item))
		}
		return fmt.Sprintf("[\n  %s\n]", strings.Join(items, "\n  "))
	case map[string]any:
		if len(val) == 0 {
			return "{}"
		}
		entries := make([]string, 0, len(val))
		for _, k := range slices.Sorted(maps.Keys(val)) {
			entries = append(entries, fmt.Sprintf("  %s: %s", bicepObjectKey(k), toBicepValue(val[k])))
		}
		return fmt.Sprintf("{\n%s\n}", strings.Join(entries, "\n"))
	default:
		// Fallback: marshal to JSON.
		b, err := json.Marshal(val)
		if err != nil {
			return fmt.Sprintf("'%v'", val)
		}
		return string(b)
	}
}

// bicepObjectKey emits a bare identifier when valid, otherwise a quoted string key.
func bicepObjectKey(key string) string {
	if key == "" || !((key[0] >= 'a' && key[0] <= 'z') || (key[0] >= 'A' && key[0] <= 'Z') || key[0] == '_') {
		return toBicepValue(key)
	}
	for i := 1; i < len(key); i++ {
		ch := key[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_') {
			return toBicepValue(key)
		}
	}
	return key
}

// escapeBicepString escapes characters with special meaning in Bicep string literals.
func escapeBicepString(value string) string {
	return strings.NewReplacer(
		"\\", "\\\\",
		"'", "\\'",
		"\n", "\\n",
		"\r", "\\r",
		"\t", "\\t",
		"${", "\\${",
	).Replace(value)
}

// resourcesProperties contains derived properties from analyzing the collected validation resources.
type resourcesProperties struct {
	// HasRoleAssignments indicates whether the deployment includes one or more
	// Microsoft.Authorization/roleAssignments resources.
	HasRoleAssignments bool
	// CognitiveDeployments lists AI model deployments found in the template,
	// with extracted model, SKU, capacity, and location information.
	CognitiveDeployments []cognitiveDeploymentInfo
}

// cognitiveDeploymentInfo holds the extracted properties of a single
// Microsoft.CognitiveServices/accounts/deployments resource needed for quota validation.
type cognitiveDeploymentInfo struct {
	// AccountName is the name of the parent cognitive services account.
	AccountName string
	// Name is the name of the model deployment.
	Name string
	// ModelName is the AI model name (e.g. "gpt-4o").
	ModelName string
	// ModelFormat is the model format (e.g. "OpenAI").
	ModelFormat string
	// ModelVersion is the model version string.
	ModelVersion string
	// SkuName is the SKU tier name (e.g. "GlobalStandard", "Standard").
	SkuName string
	// Capacity is the requested deployment capacity in units.
	Capacity int
	// Location is the Azure region for this deployment (inherited from parent account).
	Location string
}

// cognitiveDeploymentModelProperties mirrors the ARM template properties.model object
// for a Microsoft.CognitiveServices/accounts/deployments resource.
type cognitiveDeploymentModelProperties struct {
	Model struct {
		Name    string `json:"name"`
		Format  string `json:"format"`
		Version string `json:"version"`
	} `json:"model"`
}

// describeSnapshotFailure explains why a snapshot could not be generated without exposing Bicep output. Compiler
// diagnostics can contain values resolved from the environment, so errors from the Bicep command itself are reduced to
// the exit code, and only failures from local file operations include their cause. Anything else is withheld.
func describeSnapshotFailure(err error) string {
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return fmt.Sprintf("bicep exited with code %d", exitErr.ExitCode)
	}

	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		return fmt.Sprintf("file operation %q failed: %v", pathErr.Op, pathErr.Err)
	}

	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		return fmt.Sprintf("system error: %v", errno)
	}

	return "details withheld"
}

// analyzeResources inspects the list of snapshot resources and returns a resourcesProperties
// summarizing key characteristics of the deployment.
func analyzeResources(resources []armTemplateResource) resourcesProperties {
	props := resourcesProperties{}

	// First pass: build a map of account name → location for cognitive services accounts.
	accountLocations := map[string]string{}
	for _, r := range resources {
		if strings.EqualFold(r.Type, "Microsoft.Authorization/roleAssignments") {
			props.HasRoleAssignments = true
		}
		if strings.EqualFold(r.Type, "Microsoft.CognitiveServices/accounts") {
			accountLocations[r.Name] = r.Location
		}
	}

	// Second pass: extract cognitive deployment info.
	for _, r := range resources {
		if !strings.EqualFold(r.Type, "Microsoft.CognitiveServices/accounts/deployments") {
			continue
		}
		info := extractCognitiveDeployment(r, accountLocations)
		if info.ModelName != "" {
			props.CognitiveDeployments = append(props.CognitiveDeployments, info)
		}
	}

	return props
}

// extractCognitiveDeployment parses a Microsoft.CognitiveServices/accounts/deployments
// resource and returns the extracted deployment info. accountLocations maps account names
// to their deployment locations for inheriting the location.
func extractCognitiveDeployment(
	r armTemplateResource, accountLocations map[string]string,
) cognitiveDeploymentInfo {
	info := cognitiveDeploymentInfo{
		Name:     r.Name,
		Location: r.Location,
	}

	// Parse the parent account name from the deployment resource name.
	// In ARM templates, child resource names are formatted as "parentName/childName".
	if parts := strings.SplitN(r.Name, "/", 2); len(parts) == 2 {
		info.AccountName = parts[0]
		info.Name = parts[1]
	}

	// Inherit location from the parent account if the deployment doesn't have its own.
	if info.Location == "" && info.AccountName != "" {
		info.Location = accountLocations[info.AccountName]
	}

	// Extract model properties from the resource.
	if len(r.Properties) > 0 {
		var modelProps cognitiveDeploymentModelProperties
		if err := json.Unmarshal(r.Properties, &modelProps); err == nil {
			info.ModelName = modelProps.Model.Name
			info.ModelFormat = modelProps.Model.Format
			info.ModelVersion = modelProps.Model.Version
		}
	}

	// Extract SKU name and capacity.
	if sku, ok := r.SKU.Value(); ok {
		info.SkuName = sku.Name
		if sku.Capacity != nil {
			info.Capacity = *sku.Capacity
		}
	}

	return info
}
