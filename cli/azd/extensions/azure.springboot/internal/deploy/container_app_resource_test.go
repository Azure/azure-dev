// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package deploy

import (
	"azurespringboot/internal/springmodel"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/require"
)

type fakeContainerAppReader struct {
	mu        sync.Mutex
	snapshots []*containerAppSnapshot
	err       error
	calls     int
}

func (r *fakeContainerAppReader) Get(context.Context, string, string) (*containerAppSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return nil, r.err
	}
	index := min(r.calls, len(r.snapshots)-1)
	r.calls++
	return r.snapshots[index], nil
}

func TestContainerAppResourceResolveUsesPersistedCustomIdentity(t *testing.T) {
	reader := &fakeContainerAppReader{snapshots: []*containerAppSnapshot{{
		ID:       "/subscriptions/sub/resourceGroups/custom-rg/providers/Microsoft.App/containerApps/custom-app",
		Name:     "custom-app",
		Type:     containerAppType,
		Location: "westus3",
		Tags: map[string]*string{
			AzdEnvironmentTag: new("dev"),
			AzdServiceNameTag: new("petclinic"),
		},
	}}}
	resources := &azureContainerAppResourceService{
		reader: func(context.Context, string) (containerAppReader, error) {
			return reader, nil
		},
	}

	target, err := resources.Resolve(
		context.WithValue(t.Context(), DeploymentBindingKey{}, &DeploymentBinding{
			Resources: map[string]bool{
				"/subscriptions/sub/resourcegroups/custom-rg/providers/microsoft.app/containerapps/custom-app": true,
			},
		}),
		"sub",
		"dev",
		map[string]string{
			springmodel.ContainerAppIDEnv: "/subscriptions/sub/resourceGroups/custom-rg/providers/" +
				"Microsoft.App/containerApps/custom-app",
		},
		&azdext.ServiceConfig{Name: "petclinic"},
		func() (*azdext.TargetResource, error) {
			return nil, errors.New("default resolver must not run")
		},
	)

	require.NoError(t, err)
	require.Equal(t, "custom-rg", target.GetResourceGroupName())
	require.Equal(t, "custom-app", target.GetResourceName())
	require.Equal(t, containerAppType, target.GetResourceType())
	require.Equal(t, "westus3", target.GetMetadata()["location"])
}

func TestContainerAppResourceResolveFallsBackForSiblingServiceIdentity(t *testing.T) {
	restID := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.App/containerApps/petclinic-rest"
	webID := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.App/containerApps/petclinic-web"
	reader := &fakeContainerAppReader{snapshots: []*containerAppSnapshot{
		{
			ID:       restID,
			Name:     "petclinic-rest",
			Type:     containerAppType,
			Location: "westus2",
			Tags: map[string]*string{
				AzdEnvironmentTag: new("dev"),
				AzdServiceNameTag: new("petclinic-rest"),
			},
		},
		{
			ID:       webID,
			Name:     "petclinic-web",
			Type:     containerAppType,
			Location: "westus2",
			Tags: map[string]*string{
				AzdEnvironmentTag: new("dev"),
				AzdServiceNameTag: new("petclinic-web"),
			},
		},
	}}
	resources := &azureContainerAppResourceService{
		reader: func(context.Context, string) (containerAppReader, error) {
			return reader, nil
		},
	}

	target, err := resources.Resolve(
		context.WithValue(t.Context(), DeploymentBindingKey{}, &DeploymentBinding{
			Resources: map[string]bool{
				"/subscriptions/sub/resourcegroups/rg/providers/microsoft.app/containerapps/petclinic-rest": true,
				"/subscriptions/sub/resourcegroups/rg/providers/microsoft.app/containerapps/petclinic-web":  true,
			},
		}),
		"sub",
		"dev",
		map[string]string{springmodel.ContainerAppIDEnv: restID},
		&azdext.ServiceConfig{Name: "petclinic-web"},
		func() (*azdext.TargetResource, error) {
			return &azdext.TargetResource{
				SubscriptionId:    "sub",
				ResourceGroupName: "rg",
				ResourceName:      "petclinic-web",
				ResourceType:      containerAppType,
			}, nil
		},
	)

	require.NoError(t, err)
	require.Equal(t, "petclinic-web", target.GetResourceName())
	require.Equal(t, webID, target.GetMetadata()["resourceId"])
}

func TestContainerAppResourceResolveFailsClosedOnOwnershipAndResolverErrors(t *testing.T) {
	t.Run("ownership", func(t *testing.T) {
		reader := &fakeContainerAppReader{snapshots: []*containerAppSnapshot{{
			ID:   "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.App/containerApps/app",
			Name: "app",
			Type: containerAppType,
			Tags: map[string]*string{
				AzdEnvironmentTag: new("other"),
				AzdServiceNameTag: new("petclinic"),
			},
		}}}
		resources := &azureContainerAppResourceService{
			reader: func(context.Context, string) (containerAppReader, error) {
				return reader, nil
			},
		}

		_, err := resources.Resolve(
			t.Context(),
			"sub",
			"dev",
			map[string]string{
				springmodel.ContainerAppIDEnv: "/subscriptions/sub/resourceGroups/rg/providers/" +
					"Microsoft.App/containerApps/app",
			},
			&azdext.ServiceConfig{Name: "petclinic"},
			nil,
		)
		require.ErrorContains(t, err, "another azd environment")
	})

	t.Run("default resolver", func(t *testing.T) {
		resources := &azureContainerAppResourceService{}
		_, err := resources.Resolve(
			t.Context(),
			"sub",
			"dev",
			map[string]string{},
			&azdext.ServiceConfig{Name: "petclinic"},
			func() (*azdext.TargetResource, error) {
				return nil, errors.New("resolver https://user:pass@example.test/path?sig=secret#fragment failed")
			},
		)
		require.ErrorContains(t, err, "resolving the default")
		require.NotContains(t, err.Error(), "user")
		require.NotContains(t, err.Error(), "pass")
		require.NotContains(t, err.Error(), "sig=")
	})
}

func TestContainerAppResourceWaitReadyAndEndpoints(t *testing.T) {
	reader := &fakeContainerAppReader{snapshots: []*containerAppSnapshot{
		{
			LatestRevisionName:      "app--2",
			LatestReadyRevisionName: "app--1",
			ProvisioningState:       "Succeeded",
		},
		{
			LatestRevisionName:      "app--2",
			LatestReadyRevisionName: "app--2",
			ProvisioningState:       "Succeeded",
			Fqdn:                    "app.example.test",
		},
	}}
	resources := &azureContainerAppResourceService{
		reader: func(context.Context, string) (containerAppReader, error) {
			return reader, nil
		},
		pollInterval: time.Millisecond,
		readyTimeout: time.Second,
	}
	target := &azdext.TargetResource{
		SubscriptionId:    "sub",
		ResourceGroupName: "rg",
		ResourceName:      "app",
	}

	fqdn, err := resources.WaitReady(t.Context(), target)
	require.NoError(t, err)
	require.Equal(t, "app.example.test", fqdn)
	endpoints, err := resources.Endpoints(t.Context(), target)
	require.NoError(t, err)
	require.Equal(t, []string{"https://app.example.test/"}, endpoints)
}

func TestContainerAppResourceWaitReadyHonorsCancellation(t *testing.T) {
	reader := &fakeContainerAppReader{snapshots: []*containerAppSnapshot{{
		LatestRevisionName:      "app--2",
		LatestReadyRevisionName: "app--1",
		ProvisioningState:       "Succeeded",
	}}}
	resources := &azureContainerAppResourceService{
		reader: func(context.Context, string) (containerAppReader, error) {
			return reader, nil
		},
		pollInterval: time.Hour,
		readyTimeout: time.Hour,
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := resources.WaitReady(ctx, &azdext.TargetResource{
		SubscriptionId:    "sub",
		ResourceGroupName: "rg",
		ResourceName:      "app",
	})
	require.ErrorIs(t, err, context.Canceled)
}

func TestContainerAppResourceResolveUntaggedDeploymentMembership(t *testing.T) {
	resourceID := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.App/containerApps/app"
	for _, member := range []bool{false, true} {
		t.Run(map[bool]string{false: "foreign resource", true: "deployment member"}[member], func(t *testing.T) {
			reader := &fakeContainerAppReader{snapshots: []*containerAppSnapshot{{
				ID: resourceID, Name: "app", Type: containerAppType,
				Tags: map[string]*string{AzdServiceNameTag: new("petclinic")},
			}}}
			resources := &azureContainerAppResourceService{
				reader: func(context.Context, string) (containerAppReader, error) {
					return reader, nil
				},
			}
			ctx := context.WithValue(t.Context(), DeploymentBindingKey{}, &DeploymentBinding{
				Resources: map[string]bool{
					"/subscriptions/sub/resourcegroups/rg/providers/microsoft.app/containerapps/app": member,
				},
			})
			target, err := resources.Resolve(ctx, "sub", "dev", nil,
				&azdext.ServiceConfig{Name: "petclinic"}, func() (*azdext.TargetResource, error) {
					return &azdext.TargetResource{
						SubscriptionId: "sub", ResourceGroupName: "rg", ResourceName: "app", ResourceType: containerAppType,
					}, nil
				})
			if member {
				require.NoError(t, err)
				require.Equal(t, "app", target.GetResourceName())
			} else {
				require.ErrorContains(t, err, "not a member")
			}
		})
	}
}
