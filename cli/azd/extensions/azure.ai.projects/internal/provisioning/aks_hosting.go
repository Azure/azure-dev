// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore BYOAKS kubelet kubeletidentity
// cspell:ignore federatedidentityroledefinitionid hostingprincipalid kubeletobjectid workloadprincipalid

package provisioning

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"

	"azure.ai.projects/internal/exterrors"
	"azure.ai.projects/internal/onboarding"
	projectTelemetry "azure.ai.projects/internal/telemetry"
	"azure.ai.projects/synthesis"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/grpcbroker"
	"github.com/google/uuid"
)

type byoHostingParameters struct {
	Enabled                             bool            `json:"enabled"`
	ClusterResourceID                   json.RawMessage `json:"clusterResourceId"`
	StorageAccountResourceID            json.RawMessage `json:"storageAccountResourceId"`
	HostingManagementIdentityResourceID json.RawMessage `json:"hostingManagementIdentityResourceId"`
	WorkloadIdentityResourceID          json.RawMessage `json:"workloadIdentityResourceId"`
}

func (p *FoundryProvisioningProvider) reportAgentHosting(
	ctx context.Context, source *templateSource,
) {
	if p.azdClient == nil {
		return
	}
	if hosting, err := byoHostingParameter(source); err == nil && hosting.Enabled {
		projectTelemetry.NewReporter(p.azdClient.Telemetry()).Report(
			context.WithoutCancel(ctx),
			projectTelemetry.AgentHostingSelected(
				projectTelemetry.AgentHostingModeBYOAKS,
			),
		)
	}
}

type byoIdentityBinding struct {
	field, binding, id string
	fact               onboarding.Identity
}

type byoLocalPreparation struct {
	standardHosting             bool
	plan                        onboarding.Plan
	accountHostingProven        bool
	singleAccountHosting        bool
	canSkipFederationRoleLookup bool
	hostBindings                map[string]any
	roleSubscription            string
	includeAcr                  bool
	explicitKubeletID           string
}

func existingProjectACRMode(source *templateSource) (string, bool) {
	isLiteral := func(raw any) (string, bool) {
		text, ok := raw.(string)
		if !ok {
			return "", false
		}
		if strings.HasPrefix(text, "[[") {
			return text[1:], true
		}
		return text, !strings.HasPrefix(text, "[") || !strings.HasSuffix(text, "]")
	}
	if source == nil || source.armTemplate == nil {
		return "", true
	}
	if templateDeclaresParameter(source, "acrMode") {
		return isLiteral(byoParameterValue(source, "acrMode"))
	}
	outputs, _ := source.armTemplate["outputs"].(map[string]any)
	entry, found := lookupMapCI(outputs, "AZD_FOUNDRY_ACR_MODE")
	if !found {
		return "", true
	}
	output, ok := entry.(map[string]any)
	if !ok {
		return "", false
	}
	if cond, hasCond := lookupMapCI(output, "condition"); hasCond && cond != true {
		return "", cond == false
	}
	value, _ := lookupMapCI(output, "value")
	return isLiteral(value)
}

func (p *FoundryProvisioningProvider) rejectFallbackBYORegistry(source *templateSource) error {
	if p != nil && p.brownfieldEndpoint != "" {
		mode, known := existingProjectACRMode(source)
		if known && (mode == "" || strings.EqualFold(mode, "none") || strings.EqualFold(mode, "already-connected")) {
			return nil
		}
		return exterrors.Validation(
			exterrors.CodeInvalidParameter,
			"existing-project container registry routing with BYO AKS hosting is not supported "+
				"for acrMode create, reuse-connect, or non-literal registry modes",
			"use a literal none, already-connected, or omitted registry mode in existing-project mode, "+
				"or provision a new Foundry account with agentHosting.enabled=true",
		)
	}
	includeAcr, _ := byoParameterValue(source, "includeAcr").(bool)
	existingACR, _ := parameterValue(source, "existingAcrResourceId").(string)
	hasRegistry := strings.TrimSpace(existingACR) != "" ||
		(p != nil && (p.acrPending != nil || p.acrBinding != nil))
	if !includeAcr && !hasRegistry {
		return nil
	}
	return exterrors.Validation(
		exterrors.CodeInvalidParameter,
		"Foundry container registry routing with BYO AKS hosting requires agentHosting.enabled=true",
		"declare and enable the standard agentHosting parameter contract for container registry pull-principal routing",
	)
}

func multipleActiveBYOError() error {
	return exterrors.Validation(
		exterrors.CodeInvalidParameter,
		"multiple active agentHostingConfigurations in a custom template are not supported",
		"retain a single active AKS hosting configuration in the Foundry deployment template",
	)
}

func setMissingBYOPlan(plan *onboarding.Plan, scopePath, reason string, includeSubnet bool) {
	for _, entry := range []struct {
		kind string
		out  *onboarding.Resource
	}{
		{"Microsoft.ContainerService/managedClusters", &plan.Cluster},
		{"Microsoft.Storage/storageAccounts", &plan.Storage},
		{"Microsoft.ManagedIdentity/userAssignedIdentities (hosting)", &plan.Hosting},
		{"Microsoft.ManagedIdentity/userAssignedIdentities (workload)", &plan.Workload},
	} {
		*entry.out = onboarding.Resource{Origin: entry.kind + " at " + scopePath, Missing: reason}
	}
	if includeSubnet {
		plan.AgentSubnet = onboarding.Resource{
			Origin: "Microsoft.Network/virtualNetworks/subnets at " + scopePath, Missing: reason,
		}
	}
}

func requireBYOFeatureEnabled() error {
	enabled, err := strconv.ParseBool(os.Getenv(synthesis.BYOAKSEnvVar))
	if err != nil || !enabled {
		return exterrors.Compatibility(
			exterrors.CodeFeatureNotEnabled,
			fmt.Sprintf("preview feature %q is disabled", synthesis.BYOAKSFeatureID),
			fmt.Sprintf("enable by setting %s=true in your shell or CI before running azd", synthesis.BYOAKSEnvVar),
		)
	}
	return nil
}

func (p *FoundryProvisioningProvider) identifyBYOTemplatePlan(
	ctx context.Context, source *templateSource,
) (onboarding.Plan, error) {
	if source == nil || source.armTemplate == nil {
		return onboarding.Plan{}, nil
	}
	hosting, err := byoHostingParameter(source)
	if err != nil {
		return onboarding.Plan{}, err
	}
	if source.mode == templateModeEmbedded {
		if !hosting.Enabled {
			return onboarding.Plan{}, nil
		}
		selection, err := parseBYOHostingSelection(hosting)
		if err != nil {
			return onboarding.Plan{}, err
		}
		return p.buildEmbeddedBYOPlan(source, selection)
	}
	if hosting.Enabled {
		selection, err := parseBYOHostingSelection(hosting)
		if err != nil {
			return onboarding.Plan{}, err
		}
		res, err := p.resolveBYOSnapshotPlan(ctx, source, &selection, false)
		if err != nil {
			return onboarding.Plan{}, err
		}
		return res.plan, res.validationErr
	}
	res, err := p.resolveBYOSnapshotPlan(ctx, source, nil, true)
	if err != nil {
		return onboarding.Plan{}, err
	}
	return res.plan, res.validationErr
}

func (p *FoundryProvisioningProvider) prepareBYOLocal(
	ctx context.Context, source *templateSource,
) (local *byoLocalPreparation, prepareErr error) {
	p.byoHostingEnabled = false
	if source == nil || source.armTemplate == nil {
		return nil, nil
	}
	defer func() { prepareErr = redactBYOPreparationError(prepareErr) }()

	hosting, err := byoHostingParameter(source)
	if err != nil {
		return nil, err
	}
	hostBindings := automaticBYOBindings(source)
	includeAcr, _ := byoParameterValue(source, "includeAcr").(bool)
	subID := ""
	if p != nil {
		subID = p.subID
	}

	if hosting.Enabled {
		if include, _ := parameterValue(source, "includeAcr").(bool); include &&
			!templateDeclaresParameter(source, "acrPullPrincipalId") {
			return nil, errors.New("the ejected Bicep registry access contract is outdated; " +
				"re-eject the Foundry Bicep templates for kubelet-only registry access")
		}
		selection, err := parseBYOHostingSelection(hosting)
		if err != nil {
			return nil, err
		}
		roleSubscription := subID
		if selection.workloadParsed != nil {
			roleSubscription = selection.workloadParsed.SubscriptionID
		}

		if source.mode == templateModeEmbedded {
			plan, err := p.buildEmbeddedBYOPlan(source, selection)
			if err != nil {
				return nil, err
			}
			if err := requireBYOFeatureEnabled(); err != nil {
				return nil, err
			}
			explicitKubeletID, err := validateBYOKubeletParameter(source, includeAcr)
			if err != nil {
				return nil, err
			}
			return &byoLocalPreparation{
				standardHosting:      true,
				plan:                 plan,
				accountHostingProven: true,
				singleAccountHosting: true,
				canSkipFederationRoleLookup: !plan.NeedsRoleAssignmentKeys() &&
					templateParameterHasValidDefault(source.armTemplate, "federatedIdentityRoleDefinitionId"),
				hostBindings:      hostBindings,
				roleSubscription:  roleSubscription,
				includeAcr:        includeAcr,
				explicitKubeletID: explicitKubeletID,
			}, nil
		}

		if err := requireBYOFeatureEnabled(); err != nil {
			return nil, err
		}
		explicitKubeletID, err := validateBYOKubeletParameter(source, includeAcr)
		if err != nil {
			return nil, err
		}
		snapRes, err := p.resolveBYOSnapshotPlan(ctx, source, &selection, false)
		if err != nil {
			return nil, err
		}
		if snapRes.validationErr != nil {
			return nil, snapRes.validationErr
		}
		return &byoLocalPreparation{
			standardHosting:             true,
			plan:                        snapRes.plan,
			accountHostingProven:        snapRes.accountHostingProven,
			singleAccountHosting:        snapRes.singleAccountHosting,
			canSkipFederationRoleLookup: snapRes.canSkipFederationRoleLookup,
			hostBindings:                hostBindings,
			roleSubscription:            roleSubscription,
			includeAcr:                  includeAcr,
			explicitKubeletID:           explicitKubeletID,
		}, nil
	}

	if source.mode == templateModeEmbedded || !templateMayContainBYOHosting(source) {
		return nil, nil
	}

	snapRes, err := p.resolveBYOSnapshotPlan(ctx, source, nil, true)
	if err != nil {
		return nil, err
	}
	if snapRes.validationErr != nil && snapRes.candidateCount <= 1 {
		return nil, snapRes.validationErr
	}
	confirmedCount := snapRes.confirmedCount
	if snapRes.snapshotUnavailable {
		// Literal hosting is evidence for the guards, not a resolved account or resource plan.
		resources, _ := lookupMapCI(source.armTemplate, "resources")
		confirmedCount = countActiveLiteralBYOHosting(resources, 0)
	}
	if snapRes.candidateCount == 0 && confirmedCount == 0 {
		return nil, nil
	}
	if err := requireBYOFeatureEnabled(); err != nil {
		return nil, err
	}
	if confirmedCount > 1 {
		return nil, multipleActiveBYOError()
	}
	if snapRes.candidateCount > 1 {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidParameter,
			"cannot verify a unique active agentHostingConfigurations target in the custom template",
			"resolve account hosting conditions to a single active configuration in the Foundry deployment template",
		)
	}
	if snapRes.validationErr != nil {
		return nil, snapRes.validationErr
	}
	if err := p.rejectFallbackBYORegistry(source); err != nil {
		return nil, err
	}
	explicitKubeletID, err := validateBYOKubeletParameter(source, includeAcr)
	if err != nil {
		return nil, err
	}
	return &byoLocalPreparation{
		standardHosting:             false,
		plan:                        snapRes.plan,
		accountHostingProven:        snapRes.accountHostingProven,
		singleAccountHosting:        snapRes.singleAccountHosting,
		canSkipFederationRoleLookup: snapRes.canSkipFederationRoleLookup,
		hostBindings:                hostBindings,
		roleSubscription:            subID,
		includeAcr:                  includeAcr,
		explicitKubeletID:           explicitKubeletID,
	}, nil
}

func validateBYOKubeletParameter(source *templateSource, includeAcr bool) (string, error) {
	if !includeAcr {
		return "", nil
	}
	explicitKubeletID := ""
	for name, parameter := range source.parameters {
		if !strings.EqualFold(name, "kubeletObjectId") {
			continue
		}
		if explicitKubeletID != "" {
			return "", exterrors.Validation(exterrors.CodeConflictingArguments,
				"multiple kubeletObjectId deployment parameters differ only by case",
				"supply kubeletObjectId only once using the template's parameter name")
		}
		envelope, ok := parameter.(map[string]any)
		principal, literal := envelope["value"].(string)
		if !ok || len(envelope) != 1 || !literal || uuid.Validate(principal) != nil {
			return "", exterrors.Validation(exterrors.CodeInvalidParameter,
				"kubeletObjectId must use a value envelope containing a literal principal object ID GUID",
				"omit kubeletObjectId to use the selected AKS cluster's actual kubelet identity")
		}
		explicitKubeletID = principal
	}
	return explicitKubeletID, nil
}

func (p *FoundryProvisioningProvider) prepareBYO(
	ctx context.Context, source *templateSource, progress grpcbroker.ProgressFunc,
) error {
	local, err := p.prepareBYOLocal(ctx, source)
	if err != nil {
		return err
	}
	return p.prepareBYOWithLocal(ctx, source, local, progress)
}

func (p *FoundryProvisioningProvider) prepareBYOWithLocal(
	ctx context.Context, source *templateSource, local *byoLocalPreparation, progress grpcbroker.ProgressFunc,
) (prepareErr error) {
	if local == nil {
		return nil
	}
	defer func() { prepareErr = redactBYOPreparationError(prepareErr) }()
	if err := p.ensureCredential(ctx); err != nil {
		return err
	}
	evidence := onboarding.NewAuthorizationEvidence(p.credential, p.armClientOptions)
	plan := local.plan
	hostBindings := maps.Clone(local.hostBindings)
	if local.canSkipFederationRoleLookup {
		delete(hostBindings, "federatedIdentityRoleDefinitionId")
	}
	_, resolveFederationRole := hostBindings["federatedIdentityRoleDefinitionId"]
	includeAcr := local.includeAcr
	explicitKubeletID := local.explicitKubeletID
	roleSubscription := local.roleSubscription

	identities := [2]byoIdentityBinding{
		{field: "hostingManagementIdentityResourceId", binding: "hostingPrincipalId", id: plan.Hosting.ID},
		{field: "workloadIdentityResourceId", binding: "workloadPrincipalId", id: plan.Workload.ID},
	}
	identityResources := [2]*onboarding.Resource{&plan.Hosting, &plan.Workload}
	for i, resource := range identityResources {
		if !resource.Supplied {
			delete(hostBindings, identities[i].binding)
		}
	}
	resourceProgress := func(detail string) {
		message := "Checking AKS and supporting resources"
		if detail != "" {
			message += ": " + detail
		}
		progress(message + "...")
	}
	pipeline := onboarding.Pipeline{
		Resources: onboarding.NewResourceChecker(p.credential, p.armClientOptions, evidence, resourceProgress),
		Access:    evidence,
		BeforeResourceCheck: func() {
			resourceProgress("")
		},
		BeforeAccessCheck: func() {
			progress("Checking required permissions...")
		},
	}
	facts, _, err := pipeline.Preflight(ctx, plan)
	if err != nil {
		return err
	}
	progress("Resolving deployment identity and role bindings...")
	_, needsKubelet := hostBindings["kubeletObjectId"]
	if facts.KubeletObjectID == "" && (plan.Cluster.Missing == "" || needsKubelet || includeAcr) {
		return withPlanMissing("BYO AKS requires a kubelet principal object ID from preflight", plan.Cluster)
	}
	if facts.KubeletObjectID != "" {
		if _, err := uuid.Parse(facts.KubeletObjectID); err != nil {
			return fmt.Errorf("AKS kubelet principal object ID must be a GUID: %w", err)
		}
	}
	if explicitKubeletID != "" && !strings.EqualFold(explicitKubeletID, facts.KubeletObjectID) {
		return exterrors.Validation(exterrors.CodeConflictingArguments,
			fmt.Sprintf("kubeletObjectId %q does not match the actual kubelet principal object ID %q for AKS %q",
				explicitKubeletID, facts.KubeletObjectID, plan.Cluster.ID),
			"remove kubeletObjectId to resolve it automatically, or set it to the selected AKS cluster's actual kubelet ID")
	}
	p.byoHostingEnabled = true
	identities[0].fact, identities[1].fact = facts.HostingIdentity, facts.WorkloadIdentity
	resolvedBindings := map[string]any{"kubeletObjectId": facts.KubeletObjectID}
	for i := range identities {
		identity := &identities[i]
		if _, needed := hostBindings[identity.binding]; !needed {
			continue
		}
		if !strings.EqualFold(identity.id, identity.fact.ID) || identity.fact.PrincipalID == "" {
			return withPlanMissing(fmt.Sprintf(
				"%s deployment binding requires matching resource ID and principal ID from preflight",
				identity.field), *identityResources[i])
		}
		if _, err := uuid.Parse(identity.fact.PrincipalID); err != nil {
			return fmt.Errorf("supplied identity principal ID must be a GUID: %w", err)
		}
		resolvedBindings[identity.binding] = identity.fact.PrincipalID
	}
	federationRoleID, _ := byoParameterValue(source, "federatedIdentityRoleDefinitionId").(string)
	if resolveFederationRole {
		workloadScope := plan.Workload.ID
		if workloadScope == "" {
			workloadScope = plan.Workload.Parent
		}
		if scope, err := arm.ParseResourceID(workloadScope); local.accountHostingProven && workloadScope != "" &&
			err == nil && scope.SubscriptionID != "" {
			roleSubscription = scope.SubscriptionID
		} else if !local.singleAccountHosting {
			return withPlanMissing("federatedIdentityRoleDefinitionId deployment binding "+
				"requires a resolved workload identity scope from preflight; "+
				"supply federatedIdentityRoleDefinitionId explicitly in deployment parameters "+
				"to skip automatic role resolution", plan.Workload)
		}
		var err error
		federationRoleID, err = resolveBYOFederationRoleID(ctx, roleSubscription, evidence)
		if err != nil {
			return err
		}
		resolvedBindings["federatedIdentityRoleDefinitionId"] = federationRoleID
	}
	if _, needed := hostBindings["byoAksExistingRoleAssignmentKeys"]; needed {
		grantFacts := facts
		for name, principal := range map[string]*string{
			"hostingPrincipalId":  &grantFacts.HostingIdentity.PrincipalID,
			"workloadPrincipalId": &grantFacts.WorkloadIdentity.PrincipalID,
		} {
			if _, automatic := hostBindings[name]; automatic {
				continue
			}
			if value, supplied := byoParameterValue(source, name).(string); supplied {
				*principal = value
			}
		}
		keys, _, err := evidence.ExistingRoleAssignmentKeys(ctx, plan, grantFacts, federationRoleID)
		if err != nil {
			if _, blocked := errors.AsType[*onboarding.BlockedError](err); blocked {
				return err
			}
			return fmt.Errorf("resolve existing BYO AKS role assignments: %w", err)
		}
		resolvedBindings["byoAksExistingRoleAssignmentKeys"] = keys
	}
	for name := range hostBindings {
		hostBindings[name] = map[string]any{"value": resolvedBindings[name]}
	}
	source.parameters = mergeParameters(source.parameters, hostBindings)
	return nil
}

func withPlanMissing(message string, resource onboarding.Resource) error {
	if resource.Missing == "" {
		return errors.New(message)
	}
	if resource.Origin != "" &&
		!strings.HasPrefix(resource.Missing, "no unique local ") &&
		!strings.HasPrefix(resource.Missing, "selected Foundry account ") {
		return fmt.Errorf("%s (%s: %s)", message, resource.Origin, resource.Missing)
	}
	return fmt.Errorf("%s: %s", message, resource.Missing)
}

// Terminal controls delimit URLs in OSC8 hyperlinks and must not be consumed by URL parsing.
var byoErrorURLPattern = regexp.MustCompile(`(?i)https?://[^\s<>"\x00-\x1f\x7f-\x9f]+`)

func redactBYOErrorMessage(message string) string {
	return byoErrorURLPattern.ReplaceAllStringFunc(message, func(raw string) string {
		endpoint, err := url.Parse(raw)
		if err != nil {
			return "[redacted URL]"
		}
		endpoint.User, endpoint.RawQuery, endpoint.Fragment = nil, "", ""
		endpoint.ForceQuery = false
		return endpoint.String()
	})
}

func redactBYOPreparationError(err error) error {
	if err == nil {
		return nil
	}
	message := redactBYOErrorMessage(err.Error())
	wire := azdext.WrapError(err)
	if message == err.Error() && wire.GetMessage() == message {
		return err
	}
	// The SDK prefers structured messages over outer Error() text; redact a classified copy, not the shared cause.
	wire.Message = message
	var classified error
	if wire.GetOrigin() != azdext.ErrorOrigin_ERROR_ORIGIN_UNSPECIFIED {
		classified = azdext.UnwrapError(wire)
	}
	if original, ok := errors.AsType[*azdext.ToolError](err); ok &&
		wire.GetOrigin() == azdext.ErrorOrigin_ERROR_ORIGIN_TOOL {
		value := new(*original)
		value.Message = message
		classified = value
	}
	return &byoPreparationError{cause: err, classified: classified, message: message}
}

type byoPreparationError struct {
	cause, classified error
	message           string
}

func (e *byoPreparationError) Error() string { return e.message }

func (e *byoPreparationError) Unwrap() []error {
	if e.classified == nil {
		return []error{e.cause}
	}
	return []error{e.classified, e.cause}
}

func byoARMOptions(options *arm.ClientOptions) *arm.ClientOptions {
	var result arm.ClientOptions
	if options != nil {
		result = *options
	}
	result.DisableRPRegistration = true
	return &result
}

func resolveBYOFederationRoleID(
	ctx context.Context, roleSubscription string, evidence *onboarding.AuthorizationEvidence,
) (string, error) {
	const roleName = "Managed Identity Federated Identity Credential Contributor"
	id, err := evidence.ResolveRoleByName(ctx, roleSubscription, roleName)
	if err != nil {
		return "", fmt.Errorf("resolve built-in federation role: %w", err)
	}
	roleID, err := arm.ParseResourceID(id)
	if err != nil || !strings.EqualFold(roleID.ResourceType.String(), "Microsoft.Authorization/roleDefinitions") {
		return "", fmt.Errorf("built-in federation role has an invalid ID")
	}
	if _, err := uuid.Parse(roleID.Name); err != nil {
		return "", fmt.Errorf("BYO AKS federation role requires a role definition GUID: %w", err)
	}
	return "/subscriptions/" + roleSubscription +
		"/providers/Microsoft.Authorization/roleDefinitions/" + roleID.Name, nil
}

func byoHostingParameter(source *templateSource) (byoHostingParameters, error) {
	var hosting byoHostingParameters
	var value any
	declared := false
	definitions, _ := source.armTemplate["parameters"].(map[string]any)
	for name, definition := range definitions {
		if strings.EqualFold(name, "agentHosting") {
			declared = true
			if definition, ok := definition.(map[string]any); ok {
				value = definition["defaultValue"]
			}
		}
	}
	if !declared {
		return hosting, nil
	}
	supplied := false
	for name, parameter := range source.parameters {
		if !strings.EqualFold(name, "agentHosting") {
			continue
		}
		if supplied {
			return hosting, exterrors.Validation(exterrors.CodeConflictingArguments,
				"multiple agentHosting deployment parameters differ only by case",
				"supply agentHosting only once using the template's parameter name")
		}
		supplied = true
		envelope, ok := parameter.(map[string]any)
		literal, present := envelope["value"]
		if !ok || !present || len(envelope) != 1 {
			return hosting, exterrors.Validation(exterrors.CodeInvalidParameter,
				"agentHosting deployment parameter must use a value envelope",
				"supply agentHosting as a literal object with the values needed for local AKS binding lookups")
		}
		value = literal
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return hosting, fmt.Errorf("encode agentHosting deployment parameters: %w", err)
	}
	if err := json.Unmarshal(raw, &hosting); err != nil {
		return hosting, exterrors.Validation(exterrors.CodeInvalidParameter,
			fmt.Sprintf("invalid agentHosting deployment parameters: %s", err),
			"supply agentHosting as a literal object with the values needed for local AKS binding lookups")
	}
	return hosting, nil
}

func (p *FoundryProvisioningProvider) validateBYOHostingTemplate(source *templateSource) error {
	if source.mode == templateModeEmbedded || p.brownfieldEndpoint != "" ||
		p.synthResult == nil || p.synthResult.Hosting == nil ||
		templateDeclaresParameter(source, "agentHosting") {
		return nil
	}
	label := "on-disk Bicep template"
	if strings.TrimSpace(source.sourcePath) != "" {
		label = fmt.Sprintf("on-disk Bicep template %s", source.sourcePath)
	}
	return exterrors.Validation(
		exterrors.CodeInvalidServiceConfig,
		fmt.Sprintf("%s does not declare agentHosting for the AKS hosting configuration in azure.yaml", label),
		"regenerate or update the exported Foundry Bicep templates with AKS hosting support, "+
			"preserving any custom edits",
	)
}

func byoParameterValue(source *templateSource, key string) any {
	// Malformed explicit envelopes must not enable template-default bindings before ARM validation.
	for name, parameter := range source.parameters {
		if strings.EqualFold(name, key) {
			envelope, _ := parameter.(map[string]any)
			return envelope["value"]
		}
	}
	return parameterValue(source, key)
}

func automaticBYOBindings(source *templateSource) map[string]any {
	candidates := map[string]any{
		"federatedIdentityRoleDefinitionId": true,
		"hostingPrincipalId":                true,
		"workloadPrincipalId":               true,
		"byoAksExistingRoleAssignmentKeys":  true,
	}
	if includeAcr, _ := byoParameterValue(source, "includeAcr").(bool); includeAcr {
		candidates["kubeletObjectId"] = true
	}
	bindings := parametersDeclaredByTemplate(candidates, source.armTemplate)
	for name := range bindings {
		for supplied := range source.parameters {
			if strings.EqualFold(name, supplied) {
				delete(bindings, name)
				break
			}
		}
	}
	return bindings
}
