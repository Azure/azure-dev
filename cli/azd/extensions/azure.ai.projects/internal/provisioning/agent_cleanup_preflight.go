// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore armlocks

package provisioning

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/authorization/armauthorization/v2"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armlocks"
)

const (
	resourceGroupDeleteAction  = "Microsoft.Resources/subscriptions/resourceGroups/delete"
	foundryProjectDeleteAction = "Microsoft.CognitiveServices/accounts/projects/delete"
	foundryAccountDeleteAction = "Microsoft.CognitiveServices/accounts/delete"
)

// checkAgentCleanupARM checks for known blockers before starting irreversible
// data-plane deletes. ARM still decides whether infrastructure deletion succeeds.
func (p *FoundryProvisioningProvider) checkAgentCleanupARM(
	ctx context.Context, aksTargets []aksAccountDeleteTarget,
) error {
	if err := p.checkAgentCleanupLocks(ctx); err != nil {
		return err
	}
	// Model deployments have already been deleted. Check the remaining group
	// delete and the explicit BYO AKS account/project deletes, when necessary.
	actions := []string{resourceGroupDeleteAction}
	if len(aksTargets) != 0 {
		actions = append(actions, foundryProjectDeleteAction, foundryAccountDeleteAction)
	}

	permissions, err := armauthorization.NewPermissionsClient(p.subID, p.credential, p.armClientOptions)
	if err != nil {
		return agentCleanupARMReadError("read Azure deletion permissions", err)
	}
	granted := make(map[string]bool, len(actions))
	pager := permissions.NewListForResourceGroupPager(p.rgName, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return agentCleanupARMReadError("read Azure deletion permissions", err)
		}
		for _, permission := range page.Value {
			if permission == nil || slices.Contains(permission.NotActions, nil) {
				return errors.New("Azure returned incomplete deletion permissions")
			}
			for _, action := range actions {
				granted[action] = granted[action] || allowsARMAction(action, permission.Actions, permission.NotActions)
			}
		}
	}
	for _, action := range actions {
		if !granted[action] {
			return fmt.Errorf("resource-group permissions do not grant %s", action)
		}
	}
	return p.checkAgentCleanupDenyAssignments(ctx, []string{
		resourceGroupDeleteAction, foundryProjectDeleteAction, foundryAccountDeleteAction,
	})
}

func (p *FoundryProvisioningProvider) checkAgentCleanupLocks(ctx context.Context) error {
	client, err := armlocks.NewManagementLocksClient(p.subID, p.credential, p.armClientOptions)
	if err != nil {
		return agentCleanupARMReadError("read Azure management locks", err)
	}
	// Azure lists locks at and below this scope. An inherited subscription lock
	// or any lock inside the target group can block deletion of the whole group.
	pager := client.NewListAtSubscriptionLevelPager(nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return agentCleanupARMReadError("read Azure management locks", err)
		}
		if page.Value == nil {
			return errors.New("Azure did not return a management lock list")
		}
		for _, lock := range page.Value {
			if lock == nil || lock.ID == nil {
				return errors.New("Azure returned an incomplete management lock")
			}
			id, err := arm.ParseResourceID(*lock.ID)
			if err != nil || !strings.EqualFold(id.ResourceType.String(), "Microsoft.Authorization/locks") ||
				!strings.EqualFold(id.SubscriptionID, p.subID) {
				return errors.New("Azure returned a management lock with an unexpected scope")
			}
			if id.ResourceGroupName != "" && !strings.EqualFold(id.ResourceGroupName, p.rgName) {
				continue
			}
			if lock.Properties == nil || lock.Properties.Level == nil ||
				*lock.Properties.Level != armlocks.LockLevelNotSpecified {
				return errors.New("an Azure management lock protects the target resource group or one of its resources")
			}
		}
	}
	return nil
}

func (p *FoundryProvisioningProvider) checkAgentCleanupDenyAssignments(ctx context.Context, actions []string) error {
	client, err := armauthorization.NewDenyAssignmentsClient(p.subID, p.credential, p.armClientOptions)
	if err != nil {
		return agentCleanupARMReadError("read Azure deny assignments", err)
	}
	// Check inherited assignments as well as ones in the group. Conservatively
	// skip cleanup on a matching deny; don't try to resolve group memberships.
	for _, options := range []*armauthorization.DenyAssignmentsClientListForResourceGroupOptions{
		{Filter: new("atScope()")}, nil,
	} {
		pager := client.NewListForResourceGroupPager(p.rgName, options)
		for pager.More() {
			page, err := pager.NextPage(ctx)
			if err != nil {
				return agentCleanupARMReadError("read Azure deny assignments", err)
			}
			if page.Value == nil {
				return errors.New("Azure did not return a deny assignment list")
			}
			for _, assignment := range page.Value {
				if assignment == nil || assignment.Properties == nil || assignment.Properties.Permissions == nil {
					return errors.New("Azure returned an incomplete deny assignment")
				}
				for _, permission := range assignment.Properties.Permissions {
					if permission == nil || slices.Contains(permission.Actions, nil) {
						return errors.New("Azure returned incomplete deny assignment permissions")
					}
					for _, action := range actions {
						if allowsARMAction(action, permission.Actions, permission.NotActions) {
							return fmt.Errorf("an Azure deny assignment may block %s", action)
						}
					}
				}
			}
		}
	}
	return nil
}

func allowsARMAction(action string, actions, exclusions []*string) bool {
	matches := func(pattern *string) bool { return pattern != nil && armActionMatches(*pattern, action) }
	return slices.ContainsFunc(actions, matches) && !slices.ContainsFunc(exclusions, matches)
}

func agentCleanupARMReadError(operation string, err error) error {
	// Don't include raw ARM response bodies or endpoints in progress messages.
	if response, ok := errors.AsType[*azcore.ResponseError](err); ok {
		return fmt.Errorf("could not %s (HTTP %d)", operation, response.StatusCode)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("could not %s (timed out)", operation)
	}
	return fmt.Errorf("could not %s", operation)
}
