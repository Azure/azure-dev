// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package scaffold

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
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
			"API and Web with long names",
			InfraSpec{
				Services: []ServiceSpec{
					{
						Name: "contoso-order-processing-backend-api",
						Port: 3100,
						Host: "containerapp",
						Backend: &Backend{
							Frontends: []ServiceReference{{Name: "contoso-order-processing-frontend-web"}},
						},
					},
					{
						Name: "contoso-order-processing-frontend-web",
						Port: 3100,
						Host: "containerapp",
						Frontend: &Frontend{
							Backends: []ServiceReference{{Name: "contoso-order-processing-backend-api"}},
						},
					},
				},
			},
		},
		{
			"API with a name near the label limit",
			InfraSpec{
				Services: []ServiceSpec{
					{
						Name: strings.Repeat("a", 60),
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
							Name:    "model",
							Version: "1.0",
							Format:  "OpenAI",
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

			lintErrs := strings.SplitSeq(res.LintErr, "\n")
			for lintErr := range lintErrs {
				if lintErr == "" {
					continue
				}

				// suppress these errors
				if strings.Contains(lintErr, "no-unused-params: Parameter \"principalId\" ") ||
					strings.Contains(lintErr, "no-unused-params: Parameter \"principalType\" ") {
					// we always set principalId and principalType regardless of whether they are used
					// in the current implementation
					continue
				}

				assert.Failf(t, "found bicep lint error", "lint: %s", lintErr)
			}
		})
	}
}

// A Container App has the same shortened name where it is created and in the URLs that point to it.
func TestExecInfra_LongContainerAppNames(t *testing.T) {
	template, err := Load()
	require.NoError(t, err)

	const api = "contoso-order-processing-backend-api"
	const web = "contoso-order-processing-frontend-web"
	dir := t.TempDir()
	err = ExecInfra(template, InfraSpec{
		Services: []ServiceSpec{
			{
				Name:    api,
				Port:    3100,
				Host:    "containerapp",
				Backend: &Backend{Frontends: []ServiceReference{{Name: web}}},
			},
			{
				Name:     web,
				Port:     3100,
				Host:     "containerapp",
				Frontend: &Frontend{Backends: []ServiceReference{{Name: api}}},
			},
		},
	}, dir)
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(dir, "resources.bicep"))
	require.NoError(t, err)
	// the templates have CRLF line endings in a checkout with autocrlf
	bicep := strings.ReplaceAll(string(content), "\r\n", "\n")

	for _, name := range []string{api, web} {
		appName := ServiceContainerAppName(name)
		// the app, and the lookup of the image it runs
		assert.Equal(t, 2, strings.Count(bicep, "    name: '"+appName+"'\n"))
		assert.Contains(t, bicep, "'https://"+appName+".${containerAppsEnvironment.outputs.defaultDomain}'")
		// azd finds the app of a service by this tag, so it keeps the full name
		assert.Contains(t, bicep, "'azd-service-name': '"+name+"'")
		assert.Equal(t, 1, strings.Count(bicep, "'"+name+"'"))
		assert.NotContains(t, bicep, "https://"+name)
	}
}

func TestExecInfra_LongDeploymentNames(t *testing.T) {
	template, err := Load()
	require.NoError(t, err)

	moduleName := regexp.MustCompile(`(?m)^module \S+ '[^']+' = \{\r?\n  name: '([^']+)'`)
	for _, host := range []HostKind{ContainerAppKind, AppServiceKind} {
		// over the limit with a suffix, and on its own
		for _, length := range []int{60, deploymentNameLimit + 1} {
			t.Run(fmt.Sprintf("%s %d", host, length), func(t *testing.T) {
				files, err := ExecInfraFs(template, InfraSpec{
					Services: []ServiceSpec{{
						Name:    strings.Repeat("a", length),
						Port:    3100,
						Host:    host,
						Runtime: &RuntimeInfo{Type: "python", Version: "3.13"},
					}},
				})
				require.NoError(t, err)

				content, err := fs.ReadFile(files, "resources.bicep")
				require.NoError(t, err)

				modules := moduleName.FindAllStringSubmatch(string(content), -1)
				require.NotEmpty(t, modules)
				for _, module := range modules {
					assert.LessOrEqual(t, len(module[1]), deploymentNameLimit, module[1])
				}
			})
		}
	}
}

func TestExecInfra_SameContainerAppName(t *testing.T) {
	template, err := Load()
	require.NoError(t, err)

	const long = "databasemigrations-migrationservice"
	short := ServiceContainerAppName(long)

	_, err = ExecInfraFs(template, InfraSpec{
		Services: []ServiceSpec{
			{Name: long, Port: 3100, Host: ContainerAppKind},
			{Name: short, Port: 3100, Host: ContainerAppKind},
		},
	})
	require.ErrorContains(t, err, long)
	require.ErrorContains(t, err, "'"+short+"'")
	require.ErrorContains(t, err, "azure.yaml")
}
