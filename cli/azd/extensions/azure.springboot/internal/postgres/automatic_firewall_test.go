// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package postgres

import (
	"azurespringboot/internal/deploy"
	"azurespringboot/internal/springmodel"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/appcontainers/armappcontainers/v3"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/postgresql/armpostgresqlflexibleservers"
	"github.com/stretchr/testify/require"
)

func automaticFirewallBinding() (*deploy.DeploymentBinding, *firewallIdentity) {
	root := "/subscriptions/aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee/resourceGroups/rg/providers/"
	serverID := root + "Microsoft.DBforPostgreSQL/flexibleServers/pg"
	appID := root + "Microsoft.App/containerApps/app"
	runtimeID := serverID + "/firewallRules/aca-1-2-3-4"
	return &deploy.DeploymentBinding{
			Values: map[string]string{
				springmodel.PostgresServerIDEnv: serverID, springmodel.ContainerAppIDEnv: appID,
				"DATABASE_OUTBOUND_IPS": `["1.2.3.4"]`,
			},
			Outputs: deploy.CurrentDeploymentOutputs{
				"DATABASE_OUTBOUND_IPS": {Type: "string", Value: `["1.2.3.4"]`},
			},
			Resources: map[string]bool{
				strings.ToLower(serverID): true, strings.ToLower(appID): true,
				strings.ToLower(runtimeID): true,
			},
			App: &armappcontainers.ContainerApp{ID: new(appID), Properties: &armappcontainers.ContainerAppProperties{
				OutboundIPAddresses: []*string{new("1.2.3.4")},
			}},
		}, &firewallIdentity{
			subscriptionID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
			resourceGroup:  "rg", postgresServerName: "pg", containerAppName: "app",
		}
}

func TestAutomaticFirewallVerifiesRuntimeRulesAndRejectsUnrestrictedAccess(t *testing.T) {
	for _, scenario := range []string{
		"success", "missing-runtime", "changed-runtime", "stale-outbound", "unknown-broad",
	} {
		t.Run(scenario, func(t *testing.T) {
			binding, identity := automaticFirewallBinding()
			serverID := binding.Values[springmodel.PostgresServerIDEnv]
			rule := func(name, start, end string) *armpostgresqlflexibleservers.FirewallRule {
				return &armpostgresqlflexibleservers.FirewallRule{
					ID: new(serverID + "/firewallRules/" + name), Name: new(name),
					Properties: &armpostgresqlflexibleservers.FirewallRuleProperties{
						StartIPAddress: new(start), EndIPAddress: new(end),
					},
				}
			}
			rules := []*armpostgresqlflexibleservers.FirewallRule{
				rule("aca-1-2-3-4", "1.2.3.4", "1.2.3.4"), rule("foreign", "5.6.7.8", "5.6.7.8"),
			}
			switch scenario {
			case "missing-runtime":
				rules = rules[1:]
			case "changed-runtime":
				rules[0].Properties.EndIPAddress = new("1.2.3.5")
			case "stale-outbound":
				binding.App.Properties.OutboundIPAddresses = []*string{new("1.2.3.5")}
			case "unknown-broad":
				rules = append(rules, rule("unknown", "0.0.0.0", "255.255.255.255"))
			}
			client, err := armpostgresqlflexibleservers.NewFirewallRulesClient(
				identity.subscriptionID, postgresPolicyCredential{}, &arm.ClientOptions{
					ClientOptions: policy.ClientOptions{Retry: policy.RetryOptions{MaxRetries: -1},
						Transport: postgresPolicyTransport(func(request *http.Request) (*http.Response, error) {
							require.Equal(t, http.MethodGet, request.Method)
							require.True(t, strings.HasSuffix(request.URL.Path, "/firewallRules"))
							data, err := json.Marshal(map[string]any{"value": rules})
							require.NoError(t, err)
							return &http.Response{StatusCode: http.StatusOK,
								Header: http.Header{"Content-Type": []string{"application/json"}},
								Body:   io.NopCloser(strings.NewReader(string(data))), Request: request}, nil
						}),
					},
				},
			)
			require.NoError(t, err)
			prepareErr := prepareAutomaticFirewall(t.Context(), client, identity, binding)
			if scenario == "success" {
				require.NoError(t, prepareErr)
			} else {
				require.Error(t, prepareErr)
			}
		})
	}
}

func TestAutomaticFirewallUsesPerServiceOutboundIPsOutput(t *testing.T) {
	binding, identity := automaticFirewallBinding()
	delete(binding.Values, "DATABASE_OUTBOUND_IPS")
	delete(binding.Outputs, "DATABASE_OUTBOUND_IPS")
	binding.OutboundIPsOutputKey = "SERVICE_ORDERS_DATABASE_OUTBOUND_IPS"
	binding.Values["SERVICE_ORDERS_DATABASE_OUTBOUND_IPS"] = `["1.2.3.4"]`
	binding.Outputs["SERVICE_ORDERS_DATABASE_OUTBOUND_IPS"] = deploy.CurrentDeploymentOutput{
		Type: "string", Value: `["1.2.3.4"]`,
	}

	serverID := binding.Values[springmodel.PostgresServerIDEnv]
	rules := []*armpostgresqlflexibleservers.FirewallRule{{
		ID: new(serverID + "/firewallRules/aca-1-2-3-4"), Name: new("aca-1-2-3-4"),
		Properties: &armpostgresqlflexibleservers.FirewallRuleProperties{
			StartIPAddress: new("1.2.3.4"), EndIPAddress: new("1.2.3.4"),
		},
	}}
	client, err := armpostgresqlflexibleservers.NewFirewallRulesClient(
		identity.subscriptionID, postgresPolicyCredential{}, &arm.ClientOptions{
			ClientOptions: policy.ClientOptions{Retry: policy.RetryOptions{MaxRetries: -1},
				Transport: postgresPolicyTransport(func(request *http.Request) (*http.Response, error) {
					data, err := json.Marshal(map[string]any{"value": rules})
					require.NoError(t, err)
					return &http.Response{StatusCode: http.StatusOK,
						Header: http.Header{"Content-Type": []string{"application/json"}},
						Body:   io.NopCloser(strings.NewReader(string(data))), Request: request}, nil
				}),
			},
		},
	)
	require.NoError(t, err)
	require.NoError(t, prepareAutomaticFirewall(t.Context(), client, identity, binding))
}

func TestBroadFirewallRecognitionDoesNotTreatAzureServicesRuleAsPublicIPv4(t *testing.T) {
	for _, test := range []struct {
		start, end string
		want       bool
	}{
		{start: "0.0.0.0", end: "255.255.255.255", want: true},
		{start: "0.0.0.0", end: "0.0.0.0"},
		{start: "1.0.0.0", end: "255.255.255.255"},
		{start: "203.0.113.1", end: "203.0.113.1"},
	} {
		properties := &armpostgresqlflexibleservers.FirewallRuleProperties{
			StartIPAddress: new(test.start), EndIPAddress: new(test.end),
		}
		require.Equal(t, test.want, isAllPublicIPv4Rule(properties))
	}
	require.False(t, isAllPublicIPv4Rule(nil))
}
