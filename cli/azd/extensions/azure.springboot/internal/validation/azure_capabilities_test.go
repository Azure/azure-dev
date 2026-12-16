// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package validation

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/stretchr/testify/require"
)

type staticTokenCredential struct{}

func (staticTokenCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{
		Token:     "test-token",
		ExpiresOn: time.Now().Add(time.Hour),
	}, nil
}

func newTestARMOptions(server *httptest.Server) *arm.ClientOptions {
	opts := &arm.ClientOptions{}
	opts.Cloud = cloud.Configuration{
		Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
			cloud.ResourceManager: {
				Endpoint: server.URL,
				Audience: "https://management.azure.com",
			},
		},
	}
	opts.Transport = server.Client()
	opts.Retry = policy.RetryOptions{
		MaxRetries: -1,
	}
	return opts
}

func TestAzureCapabilityClient_ProvidersAndPostgresPaginationMemoizationAndIsolation(t *testing.T) {
	var providerRequests atomic.Int32
	var westus2Page1 atomic.Int32
	var westus2Page2 atomic.Int32
	var eastus2Requests atomic.Int32

	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/subscriptions/sub-1/providers/Microsoft.DBforPostgreSQL":
			providerRequests.Add(1)
			_, _ = w.Write([]byte(`{
				"namespace": "Microsoft.DBforPostgreSQL",
				"resourceTypes": [
					{
						"resourceType": "flexibleServers",
						"locations": ["West US 2", "East US 2"]
					}
				]
			}`))
		case "/subscriptions/sub-1/providers/Microsoft.DBforPostgreSQL/locations/westus2/capabilities":
			if r.URL.Query().Get("page") == "2" {
				westus2Page2.Add(1)
				_, _ = w.Write([]byte(`{
					"value": [
						{
							"status": "Available",
							"zoneRedundantHaSupported": true,
							"supportedHAMode": ["ZoneRedundant"],
							"supportedFlexibleServerEditions": [
								{
									"name": "Burstable",
									"status": "Available",
									"supportedServerVersions": [
										{
											"name": "16",
											"status": "Available",
											"supportedVcores": [
												{"name": "Standard_B2s", "status": "Available"}
											]
										}
									]
								}
							]
						}
					]
				}`))
				return
			}
			westus2Page1.Add(1)
			nextLink := server.URL +
				"/subscriptions/sub-1/providers/Microsoft.DBforPostgreSQL/locations/westus2/capabilities?page=2"
			_, _ = w.Write([]byte(`{
				"value": [
					{
						"status": "Default",
						"supportedHAMode": ["SameZone"],
						"supportedFlexibleServerEditions": [
							{
								"name": "Burstable",
								"status": "Available",
								"supportedServerVersions": [
									{
										"name": "16",
										"status": "Available",
										"supportedVcores": [
											{"name": "Standard_B1ms", "status": "Available"}
										]
									}
								]
							}
						]
					}
				],
				"nextLink": "` + nextLink + `"
			}`))
		case "/subscriptions/sub-1/providers/Microsoft.DBforPostgreSQL/locations/eastus2/capabilities":
			eastus2Requests.Add(1)
			_, _ = w.Write([]byte(`{
				"value": [
					{
						"status": "Default",
						"supportedFlexibleServerEditions": [
							{
								"name": "Burstable",
								"status": "Available",
								"supportedServerVersions": [
									{
										"name": "16",
										"status": "Available",
										"supportedVcores": [
											{"name": "Standard_B1ms", "status": "Disabled"},
											{"name": "Standard_B2ms", "status": "Available"}
										]
									}
								]
							}
						]
					}
				]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	var credCalls atomic.Int32
	client := newAzureCapabilityClientWithOptions(
		func(context.Context, string) (azcore.TokenCredential, error) {
			credCalls.Add(1)
			return staticTokenCredential{}, nil
		},
		newTestARMOptions(server),
	)

	ctx := context.Background()

	// ProviderLocations: called twice, memoized to 1 HTTP request.
	locs1, err := client.ProviderLocations(ctx, "sub-1", "Microsoft.DBforPostgreSQL", "flexibleServers")
	require.NoError(t, err)
	require.Equal(t, "West US 2", locs1["westus2"])
	require.Equal(t, "East US 2", locs1["eastus2"])

	locs2, err := client.ProviderLocations(ctx, "sub-1", "microsoft.dbforpostgresql", "flexibleservers")
	require.NoError(t, err)
	require.Equal(t, locs1, locs2)
	require.Equal(t, int32(1), providerRequests.Load())

	// PostgresCapabilities in westus2: paginates 2 pages, memoizes "West US 2" == "westus2".
	westCaps1, err := client.PostgresCapabilities(ctx, "sub-1", "West US 2")
	require.NoError(t, err)
	require.True(t, westCaps1.LocationAvailable)
	require.True(t, westCaps1.ZoneRedundantHASupported)
	require.True(t, isSKUAvailable(westCaps1, westCaps1.Editions["burstable"], "16", "Standard_B1ms"))
	require.True(t, isSKUAvailable(westCaps1, westCaps1.Editions["burstable"], "16", "Standard_B2s"))

	westCaps2, err := client.PostgresCapabilities(ctx, "sub-1", "westus2")
	require.NoError(t, err)
	require.Same(t, westCaps1, westCaps2)
	require.Equal(t, int32(1), westus2Page1.Load())
	require.Equal(t, int32(1), westus2Page2.Load())

	// Strict location isolation: eastus2 is queried independently and does not inherit westus2's Standard_B1ms.
	eastCaps, err := client.PostgresCapabilities(ctx, "sub-1", "East US 2")
	require.NoError(t, err)
	require.False(t, isSKUAvailable(eastCaps, eastCaps.Editions["burstable"], "16", "Standard_B1ms"))
	require.True(t, isSKUAvailable(eastCaps, eastCaps.Editions["burstable"], "16", "Standard_B2ms"))
	require.Equal(t, int32(1), eastus2Requests.Load())

	// Credential is memoized per subscription across all calls.
	require.Equal(t, int32(1), credCalls.Load())
}

func TestAzureCapabilityClient_RedactsCredentialURLsInErrors(t *testing.T) {
	client := newAzureCapabilityClientWithOptions(
		func(context.Context, string) (azcore.TokenCredential, error) {
			return nil, errors.New("token fetch failed at https://user:my-secret@login.example.com/oauth?code=xyz#frag")
		},
		nil,
	)

	_, err := client.ProviderLocations(context.Background(), "sub-1", "Microsoft.App", "managedEnvironments")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "my-secret")
	require.NotContains(t, err.Error(), "code=xyz")
	require.NotContains(t, err.Error(), "frag")
}

func TestAzureCapabilityClient_EmptyProviderLocationsReturnsError(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"namespace": "Microsoft.App",
			"resourceTypes": [
				{"resourceType": "managedEnvironments", "locations": []}
			]
		}`))
	}))
	defer server.Close()

	client := newAzureCapabilityClientWithOptions(
		func(context.Context, string) (azcore.TokenCredential, error) {
			return staticTokenCredential{}, nil
		},
		newTestARMOptions(server),
	)

	_, err := client.ProviderLocations(context.Background(), "sub-1", "Microsoft.App", "managedEnvironments")
	require.Error(t, err)
	require.Contains(t, err.Error(), "did not return any supported locations")
}

func TestAzureCapabilityClient_EmptyPostgresCapabilitiesAndDisabledHAExclusion(t *testing.T) {
	t.Run("empty capabilities response returns incomplete lookup error", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value": []}`))
		}))
		defer server.Close()

		client := newAzureCapabilityClientWithOptions(
			func(context.Context, string) (azcore.TokenCredential, error) {
				return staticTokenCredential{}, nil
			},
			newTestARMOptions(server),
		)

		_, err := client.PostgresCapabilities(context.Background(), "sub-1", "westus2")
		require.Error(t, err)
		require.Contains(t, err.Error(), "no PostgreSQL Flexible Server capability entries")
	})

	t.Run("disabled capability entry does not advertise HA modes", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"value": [
					{
						"status": "Available",
						"zoneRedundantHaSupported": false,
						"supportedHAMode": ["SameZone"]
					},
					{
						"status": "Disabled",
						"zoneRedundantHaSupported": true,
						"supportedHAMode": ["ZoneRedundant"]
					}
				]
			}`))
		}))
		defer server.Close()

		client := newAzureCapabilityClientWithOptions(
			func(context.Context, string) (azcore.TokenCredential, error) {
				return staticTokenCredential{}, nil
			},
			newTestARMOptions(server),
		)

		caps, err := client.PostgresCapabilities(context.Background(), "sub-1", "westus2")
		require.NoError(t, err)
		require.True(t, caps.LocationAvailable)
		require.True(t, isHAModeSupported(caps, "SameZone"))
		require.False(t, isHAModeSupported(caps, "ZoneRedundant"))
	})

	t.Run("disables automatic RP registration on 409 MissingSubscriptionRegistration", func(t *testing.T) {
		var registerCalls atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				registerCalls.Add(1)
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{
				"error": {
					"code": "MissingSubscriptionRegistration",
					"message": "The subscription is not registered to use namespace 'Microsoft.App'."
				}
			}`))
		}))
		defer server.Close()

		opts := newTestARMOptions(server)
		opts.DisableRPRegistration = false
		client := newAzureCapabilityClientWithOptions(
			func(context.Context, string) (azcore.TokenCredential, error) {
				return staticTokenCredential{}, nil
			},
			opts,
		)
		require.True(t, client.clientOptions.DisableRPRegistration)

		_, err := client.ProviderLocations(context.Background(), "sub-1", "Microsoft.App", "managedEnvironments")
		require.Error(t, err)
		require.Zero(t, registerCalls.Load())
	})

	t.Run("tracks incomplete editions across multiple available entries", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"value": [
					{
						"status": "Available",
						"supportedFlexibleServerEditions": [
							{
								"name": "Burstable",
								"status": "Available",
								"supportedServerVersions": [
									{
										"name": "16",
										"status": "Available",
										"supportedVcores": [
											{"name": "Standard_B1ms", "status": "Available"}
										]
									}
								]
							}
						]
					},
					{
						"status": "Available"
					}
				]
			}`))
		}))
		defer server.Close()

		client := newAzureCapabilityClientWithOptions(
			func(context.Context, string) (azcore.TokenCredential, error) {
				return staticTokenCredential{}, nil
			},
			newTestARMOptions(server),
		)

		caps, err := client.PostgresCapabilities(context.Background(), "sub-1", "westus2")
		require.NoError(t, err)
		require.True(t, caps.HasEditions)
		require.True(t, caps.EditionsIncomplete)
		require.True(t, caps.SupportedHAModesIncomplete)
	})
}
