// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package scaffold

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azure/azure-dev/cli/azd/pkg/exec"
	"github.com/azure/azure-dev/cli/azd/pkg/tools/bicep"
	"github.com/azure/azure-dev/cli/azd/test/mocks/mockinput"
	"github.com/otiai10/copy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Verify that the scaffolded infrastructure is valid bicep and free of lint errors.
//
// To have generated files saved under ./testdata, set SCAFFOLD_SAVE=true.
func TestExecInfra(t *testing.T) {
	template, err := Load()
	require.NoError(t, err)

	tests := []struct {
		name string
		spec InfraSpec
	}{
		{
			"API only",
			InfraSpec{
				Services: []ServiceSpec{
					{
						Name: "api",
						Port: 3100,
						Host: "containerapp",
					},
				},
			},
		},
		{
			"Web only",
			InfraSpec{
				Services: []ServiceSpec{
					{
						Name:     "web",
						Port:     3100,
						Frontend: &Frontend{},
						Host:     "containerapp",
					},
				},
			},
		},
		{
			"App Service Python",
			InfraSpec{
				Services: []ServiceSpec{
					{
						Name: "py",
						Port: 3100,
						Host: "appservice",
						Runtime: &RuntimeInfo{
							Type:    "python",
							Version: "3.11",
						},
					},
				},
			},
		},
		{
			"App Service Node",
			InfraSpec{
				Services: []ServiceSpec{
					{
						Name: "node",
						Port: 3100,
						Host: "appservice",
						Runtime: &RuntimeInfo{
							Type:    "node",
							Version: "22-lts",
						},
					},
				},
			},
		},
		{
			"API and web",
			InfraSpec{
				Services: []ServiceSpec{
					{
						Name: "api",
						Port: 3100,
						Backend: &Backend{
							Frontends: []ServiceReference{
								{
									Name: "web",
								},
							},
						},
						Host: "containerapp",
					},
					{
						Name: "web",
						Port: 3101,
						Frontend: &Frontend{
							Backends: []ServiceReference{
								{
									Name: "api",
								},
							},
						},
						Host: "containerapp",
					},
				},
			},
		},
		{
			"All",
			InfraSpec{
				AiFoundryProject: &AiFoundrySpec{
					Name: "project",
					Models: []AiFoundryModel{
						{
							AIModelModel: AIModelModel{
								Name:    "model",
								Version: "1.0",
							},
							Format: "OpenAI",
							Sku: AiFoundryModelSku{
								Name:      "S0",
								UsageName: "S0",
								Capacity:  1,
							},
						},
					},
				},
				DbPostgres: &DatabasePostgres{
					DatabaseName: "appdb",
				},
				DbMySql: &DatabaseMysql{
					DatabaseName: "mysqldb",
				},
				DbCosmosMongo: &DatabaseCosmosMongo{
					DatabaseName: "appdb",
				},
				DbCosmos: &DatabaseCosmos{
					DatabaseName: "cosmos",
				},
				DbRedis:        &DatabaseRedis{},
				ServiceBus:     &ServiceBus{},
				EventHubs:      &EventHubs{},
				StorageAccount: &StorageAccount{},
				KeyVault:       &KeyVault{},
				AISearch:       &AISearch{},
				Services: []ServiceSpec{
					{
						Name: "api",
						Port: 3100,
						Backend: &Backend{
							Frontends: []ServiceReference{
								{
									Name: "web",
								},
							},
						},
						DbCosmosMongo: &DatabaseReference{
							DatabaseName: "appdb",
						},
						DbRedis: &DatabaseReference{
							DatabaseName: "redis",
						},
						DbPostgres: &DatabaseReference{
							DatabaseName: "appdb",
						},
						DbCosmos: &DatabaseReference{
							DatabaseName: "cosmos",
						},
						DbMySql: &DatabaseReference{
							DatabaseName: "mysqldb",
						},
						ServiceBus:       &ServiceBus{},
						EventHubs:        &EventHubs{},
						StorageAccount:   &StorageReference{},
						KeyVault:         &KeyVaultReference{},
						AISearch:         &AISearchReference{},
						AiFoundryProject: &AiFoundrySpec{},
						Host:             "containerapp",
					},
					{
						Name: "web",
						Port: 3101,
						Frontend: &Frontend{
							Backends: []ServiceReference{
								{
									Name: "api",
								},
							},
						},
						Host: "containerapp",
					},
					{
						Name: "app",
						Port: 3000,
						Host: "appservice",
						Runtime: &RuntimeInfo{
							Type:    "python",
							Version: "3.11",
						},
					},
				},
			},
		},
		{
			"API with Postgres",
			InfraSpec{
				DbPostgres: &DatabasePostgres{
					DatabaseName: "appdb",
				},
				KeyVault: &KeyVault{},
				Services: []ServiceSpec{
					{
						Name: "api",
						Port: 3100,
						DbPostgres: &DatabaseReference{
							DatabaseName: "appdb",
						},
						Host: "containerapp",
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			err := ExecInfra(
				template,
				tt.spec,
				dir)
			require.NoError(t, err)

			if v := os.Getenv("SCAFFOLD_SAVE"); v != "" {
				dest := filepath.Join("testdata", strings.ReplaceAll(t.Name(), "/", "-"))
				err := os.MkdirAll(dest, 0700)
				require.NoError(t, err)

				err = copy.Copy(dir, dest)
				require.NoError(t, err)
			}

			if testing.Short() {
				return
			}

			ctx := t.Context()
			cli := bicep.NewCli(mockinput.NewMockConsole(), exec.NewCommandRunner(nil))

			res, err := cli.Build(ctx, filepath.Join(dir, "main.bicep"))
			require.NoError(t, err)

			var diagnostics struct {
				Runs []struct {
					Results []struct {
						RuleID  string
						Level   string
						Message struct {
							Text string
						}
					}
				}
			}
			require.NoError(t, json.Unmarshal([]byte(res.LintErr), &diagnostics))
			for _, run := range diagnostics.Runs {
				for _, diagnostic := range run.Results {
					if diagnostic.Level != "warning" {
						continue
					}

					// These parameters are always set by the scaffold, whether or not
					// the generated template references them.
					if diagnostic.RuleID == "no-unused-params" &&
						(strings.Contains(diagnostic.Message.Text, "principalId") ||
							strings.Contains(diagnostic.Message.Text, "principalType")) {
						continue
					}

					assert.Failf(t, "found bicep lint error", "lint rule: %s", diagnostic.RuleID)
				}
			}
		})
	}
}
