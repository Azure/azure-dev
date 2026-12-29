// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package provisioning

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"azure.ai.projects/internal/exterrors"
	"azure.ai.projects/internal/onboarding"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
)

type parsedBYOHosting struct {
	clusterID      string
	clusterParsed  *arm.ResourceID
	storageID      string
	storageParsed  *arm.ResourceID
	hostingID      string
	hostingParsed  *arm.ResourceID
	workloadID     string
	workloadParsed *arm.ResourceID
}

func parseBYOHostingSelection(hosting byoHostingParameters) (parsedBYOHosting, error) {
	var clusterID string
	if err := json.Unmarshal(hosting.ClusterResourceID, &clusterID); err != nil {
		return parsedBYOHosting{}, exterrors.Validation(
			exterrors.CodeInvalidParameter,
			"agentHosting.clusterResourceId must be a resource ID string for AKS binding lookups",
			"supply the complete resource ID of the effective AKS cluster",
		)
	}
	clusterParsed, err := onboarding.ParseID(clusterID, "Microsoft.ContainerService/managedClusters")
	if err != nil {
		return parsedBYOHosting{}, err
	}
	storageID, storageParsed, err := parseOptionalHostingResourceID(
		hosting.StorageAccountResourceID,
		"storageAccountResourceId",
		"Microsoft.Storage/storageAccounts",
		"storage account",
	)
	if err != nil {
		return parsedBYOHosting{}, err
	}
	hostingID, hostingParsed, err := parseOptionalHostingResourceID(
		hosting.HostingManagementIdentityResourceID,
		"hostingManagementIdentityResourceId",
		"Microsoft.ManagedIdentity/userAssignedIdentities",
		"managed identity",
	)
	if err != nil {
		return parsedBYOHosting{}, err
	}
	workloadID, workloadParsed, err := parseOptionalHostingResourceID(
		hosting.WorkloadIdentityResourceID,
		"workloadIdentityResourceId",
		"Microsoft.ManagedIdentity/userAssignedIdentities",
		"managed identity",
	)
	if err != nil {
		return parsedBYOHosting{}, err
	}
	return parsedBYOHosting{
		clusterID:      clusterID,
		clusterParsed:  clusterParsed,
		storageID:      storageID,
		storageParsed:  storageParsed,
		hostingID:      hostingID,
		hostingParsed:  hostingParsed,
		workloadID:     workloadID,
		workloadParsed: workloadParsed,
	}, nil
}

func parseOptionalHostingResourceID(
	raw json.RawMessage, field, kind, noun string,
) (string, *arm.ResourceID, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil, nil
	}
	var id string
	if err := json.Unmarshal(trimmed, &id); err != nil {
		return "", nil, exterrors.Validation(
			exterrors.CodeInvalidParameter,
			fmt.Sprintf("agentHosting.%s must be a resource ID string to resolve deployment bindings", field),
			fmt.Sprintf(
				"supply a complete %s resource ID or provide the required deployment bindings explicitly",
				noun,
			),
		)
	}
	if id == "" {
		return "", nil, nil
	}
	parsed, err := onboarding.ParseID(id, kind)
	if err != nil {
		return "", nil, err
	}
	return id, parsed, nil
}

func validScopeSegment(value string) bool {
	return value != "" && !strings.ContainsAny(value, "/\\?#%@:\x00 \t\r\n")
}

func (p *FoundryProvisioningProvider) buildEmbeddedBYOPlan(
	source *templateSource, selection parsedBYOHosting,
) (onboarding.Plan, error) {
	var subID, rgName string
	if p != nil {
		subID = p.subID
		rgName = p.rgName
	}
	owningSubs := map[string]bool{
		strings.ToLower(selection.clusterParsed.SubscriptionID): true,
	}
	targetParent := ""
	if validScopeSegment(subID) {
		owningSubs[strings.ToLower(subID)] = true
		if validScopeSegment(rgName) {
			candidate := "/subscriptions/" + subID + "/resourceGroups/" + rgName
			if _, err := arm.ParseResourceID(candidate); err == nil {
				targetParent = candidate
			}
		}
	}

	plan := onboarding.Plan{
		SubscriptionID: subID,
		Cluster: onboarding.Resource{
			ID:       selection.clusterID,
			Parent:   selection.clusterParsed.Parent.String(),
			Supplied: true,
		},
	}
	if targetParent == "" {
		plan.SkippedChecks = append(
			plan.SkippedChecks,
			onboarding.SkippedCheck("resource-plan", "embedded template", "Foundry account"),
		)
	}

	buildSupporting := func(id string, parsed *arm.ResourceID, kind string) onboarding.Resource {
		if id != "" && parsed != nil {
			owningSubs[strings.ToLower(parsed.SubscriptionID)] = true
			return onboarding.Resource{
				ID:       id,
				Parent:   parsed.Parent.String(),
				Supplied: true,
			}
		}
		return onboarding.Resource{
			Parent:   targetParent,
			Supplied: false,
			Origin:   kind + " at embedded template",
			Missing:  "created by embedded template",
		}
	}

	plan.Storage = buildSupporting(selection.storageID, selection.storageParsed, "Microsoft.Storage/storageAccounts")
	plan.Hosting = buildSupporting(
		selection.hostingID, selection.hostingParsed, "Microsoft.ManagedIdentity/userAssignedIdentities",
	)
	plan.Workload = buildSupporting(
		selection.workloadID, selection.workloadParsed, "Microsoft.ManagedIdentity/userAssignedIdentities",
	)

	enableIsolation, _ := byoParameterValue(source, "enableNetworkIsolation").(bool)
	useManagedEgress, _ := byoParameterValue(source, "useManagedEgress").(bool)
	if enableIsolation && !useManagedEgress {
		vnetID, _ := byoParameterValue(source, "vnetId").(string)
		subnetName, _ := byoParameterValue(source, "agentSubnetName").(string)
		createSubnet, _ := byoParameterValue(source, "createAgentSubnet").(bool)
		subnetID := vnetID + "/subnets/" + subnetName
		parsedSubnet, err := onboarding.ParseID(subnetID, "Microsoft.Network/virtualNetworks/subnets")
		if err != nil {
			return onboarding.Plan{}, err
		}
		plan.AgentSubnet = onboarding.Resource{
			ID:       subnetID,
			Parent:   parsedSubnet.Parent.String(),
			Supplied: !createSubnet,
		}
	}

	plan.OwningSubscriptions = slices.Sorted(maps.Keys(owningSubs))
	return plan, nil
}
