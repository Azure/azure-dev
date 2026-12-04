// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package springmodel

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func springConfigFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	return root
}

func TestSpringPropertiesEscapesAndDocuments(t *testing.T) {
	documents, err := parseSpringProperties("# comment\nescaped\\ key: a\\tvalue\\\n  continued\n" +
		"unicode=\\uD83D\\uDE00\nx=old\nx=new\n#---\nx=profile\nempty\n")
	require.NoError(t, err)
	require.Len(t, documents, 2)
	require.Equal(t, "a\tvaluecontinued", documents[0]["escaped key"])
	require.Equal(t, "\U0001f600", documents[0]["unicode"])
	require.Equal(t, "new", documents[0]["x"])
	require.Equal(t, "profile", documents[1]["x"])
	require.Equal(t, "", documents[1]["empty"])
	for _, value := range []string{`x=\uZZZZ`, `x=\uD83D`, `x=\uDE00`} {
		_, err := parseSpringProperties(value)
		require.Error(t, err)
		require.NotContains(t, err.Error(), value)
	}
}

func TestSpringConfigurationProfileAndSourcePrecedence(t *testing.T) {
	root := springConfigFixture(t, map[string]string{
		"src/main/resources/application.yaml":            "spring:\n  datasource:\n    username: yaml\n",
		"src/main/resources/application.properties":      "spring.profiles.active=prod\nspring.datasource.username=base\n",
		"src/main/resources/application-prod.properties": "spring.datasource.username=prod\n",
	})
	input := ConfigInput{Root: root, Environment: map[string]string{}}
	configuration, err := LoadConfiguration(t.Context(), input)
	require.NoError(t, err)
	value, present, err := configuration.resolve("spring.datasource.username", false)
	require.NoError(t, err)
	require.True(t, present)
	require.Equal(t, "prod", value)
	require.Equal(t, []string{"prod"}, configuration.profiles)
	input.Environment["SPRING_DATASOURCE_USERNAME"] = "environment"
	configuration, err = LoadConfiguration(t.Context(), input)
	require.NoError(t, err)
	value, _, err = configuration.resolve("spring.datasource.username", false)
	require.NoError(t, err)
	require.Equal(t, "environment", value)
}

func TestSpringConfigurationRejectsAmbiguousOverrideAliases(t *testing.T) {
	input := ConfigInput{
		Root: t.TempDir(),
		Environment: map[string]string{
			"SPRING_DATASOURCE_USERNAME": "first",
			"spring.datasource.username": "second",
		},
	}
	_, err := LoadConfiguration(t.Context(), input)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "first")
	require.NotContains(t, err.Error(), "second")
}

func TestSpringConfigurationDefersSelectorsWithoutChoosingDefaultProfiles(t *testing.T) {
	for _, selector := range []string{
		"spring.profiles.active=${PROFILE}",
		"spring.config.import=${IMPORT}",
	} {
		root := springConfigFixture(t, map[string]string{
			"src/main/resources/application.properties": selector + "\nspring.datasource.url=jdbc:h2:mem:test",
		})
		configuration, err := LoadConfiguration(t.Context(), ConfigInput{Root: root, AllowPending: true})
		require.NoError(t, err)
		require.True(t, configuration.selectionPending)
		require.Empty(t, configuration.profiles)
		intent, err := InferDatasource(configuration, Dependencies{H2: true}, false)
		require.NoError(t, err)
		require.True(t, intent.SelectionPending)
		require.Empty(t, intent.Engine)
		_, err = LoadConfiguration(t.Context(), ConfigInput{Root: root})
		require.Error(t, err)
	}
}

func TestSpringConfigurationResolvesLocationAndProfileSelectors(t *testing.T) {
	root := springConfigFixture(t, map[string]string{
		"src/main/resources/custom.properties":      "spring.profiles.active=${PROFILE}",
		"src/main/resources/custom-prod.properties": "spring.datasource.username=profile",
	})
	configuration, err := LoadConfiguration(t.Context(), ConfigInput{
		Root: root, Environment: map[string]string{"SPRING_CONFIG_NAME": "${NAME}", "NAME": "custom", "PROFILE": "prod"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"prod"}, configuration.profiles)
	value, _, err := configuration.resolve("spring.datasource.username", false)
	require.NoError(t, err)
	require.Equal(t, "profile", value)
}

func TestSpringConfigurationHikariKeysAndPlaceholders(t *testing.T) {
	for _, yaml := range []bool{false, true} {
		name := "application.properties"
		content := "spring.datasource.hikari.data-source-properties[azure.clientId]=${AZURE_CLIENT_ID:}\n" +
			"spring.datasource.url=${POSTGRES_URL:jdbc:postgresql://localhost:5432/petclinic}\n"
		if yaml {
			name = "application.yaml"
			content = "spring:\n  datasource:\n    url: '${POSTGRES_URL:jdbc:postgresql://localhost:5432/petclinic}'\n" +
				"    hikari:\n      data-source-properties:\n        azure.clientId: '${AZURE_CLIENT_ID:}'\n"
		}
		root := springConfigFixture(t, map[string]string{"src/main/resources/" + name: content})
		configuration, err := LoadConfiguration(t.Context(), ConfigInput{
			Root: root, Environment: map[string]string{
				"AZURE_CLIENT_ID": "client", "POSTGRES_URL": "jdbc:postgresql://actual.example/petclinic",
			},
		})
		require.NoError(t, err)
		client, present, err := configuration.resolve(hikariPropertiesPrefix+"[azure.clientId]", false)
		require.NoError(t, err)
		require.True(t, present)
		require.Equal(t, "client", client)
		url, _, err := configuration.resolve("spring.datasource.url", false)
		require.NoError(t, err)
		require.Equal(t, "jdbc:postgresql://actual.example/petclinic", url)
	}
}

func TestSpringConfigurationImportsAndActivatedDocuments(t *testing.T) {
	root := springConfigFixture(t, map[string]string{
		"src/main/resources/application.properties": "spring.profiles.active=prod\n" +
			"spring.config.import=extra.properties,comma.yml\nspring.datasource.username=base\n" +
			"#---\nspring.config.activate.on-profile=!prod\nspring.config.import=configserver:secret\n",
		"src/main/resources/extra.properties":      "spring.datasource.username=imported\n",
		"src/main/resources/extra-prod.properties": "spring.datasource.username=imported-profile\n",
		"src/main/resources/comma.yml": "spring:\n  config:\n    activate:\n      on-profile: staging,prod\n" +
			"custom:\n  activated: comma-or\n---\n" +
			"spring:\n  config:\n    activate:\n      on-profile:\n        - dev\n        - prod\n" +
			"custom:\n  list-activated: yaml-list-or\n",
	})
	configuration, err := LoadConfiguration(t.Context(), ConfigInput{Root: root})
	require.NoError(t, err)
	value, _, err := configuration.resolve("spring.datasource.username", false)
	require.NoError(t, err)
	require.Equal(t, "imported-profile", value)
	commaVal, _, err := configuration.resolve("custom.activated", false)
	require.NoError(t, err)
	require.Equal(t, "comma-or", commaVal)
	listVal, _, err := configuration.resolve("custom.list-activated", false)
	require.NoError(t, err)
	require.Equal(t, "yaml-list-or", listVal)
}

func TestSpringConfigurationRejectsUnsafeOrAmbiguousSources(t *testing.T) {
	for name, content := range map[string]string{
		"import cycle":       "spring.config.import=application.properties",
		"bad configserver":   "spring.config.import=optional:configserver:credential",
		"unsupported scheme": "spring.config.import=optional:vault:credential",
		"placeholder cycle":  "spring.datasource.url=${loop}\nloop=${spring.datasource.url}",
		"aliases":            "spring.datasource.username=one\nspring.datasource.user-name=two",
		"profile groups":     "spring.profiles.active=production\nspring.profiles.group.production=postgres\n",
	} {
		t.Run(name, func(t *testing.T) {
			root := springConfigFixture(t, map[string]string{"src/main/resources/application.properties": content})
			configuration, err := LoadConfiguration(t.Context(), ConfigInput{Root: root})
			if err == nil {
				_, _, err = configuration.resolve("spring.datasource.url", false)
			}
			require.Error(t, err)
			require.NotContains(t, err.Error(), "credential")
		})
	}

	t.Run("SPRING_APPLICATION_JSON rejected", func(t *testing.T) {
		root := springConfigFixture(t, map[string]string{
			"src/main/resources/application.properties": "spring.datasource.url=jdbc:h2:mem:petclinic\n",
		})
		_, err := LoadConfiguration(t.Context(), ConfigInput{
			Root: root,
			Environment: map[string]string{
				"SPRING_APPLICATION_JSON": `{"spring":{"datasource":{"url":"jdbc:postgresql://pg.example/petclinic"}}}`,
			},
		})
		require.ErrorContains(t, err, "SPRING_APPLICATION_JSON")
	})

	t.Run("YAML list spring.config.import loads imported datasource", func(t *testing.T) {
		root := springConfigFixture(t, map[string]string{
			"src/main/resources/application.yml": "spring:\n  config:\n    import:\n      - classpath:database.yml\n",
			"src/main/resources/database.yml": "spring:\n  datasource:\n" +
				"    url: jdbc:postgresql://pg.example:5432/petclinic?sslmode=verify-full\n" +
				"    username: imported_app\n",
		})
		configuration, err := LoadConfiguration(t.Context(), ConfigInput{Root: root})
		require.NoError(t, err)
		urlValue, _, err := configuration.resolve("spring.datasource.url", false)
		require.NoError(t, err)
		require.Equal(t, "jdbc:postgresql://pg.example:5432/petclinic?sslmode=verify-full", urlValue)
		userValue, _, err := configuration.resolve("spring.datasource.username", false)
		require.NoError(t, err)
		require.Equal(t, "imported_app", userValue)
	})
}

func TestSpringConfigServerImportHonorsOverridePrecedenceAndDisableFlag(t *testing.T) {
	root := springConfigFixture(t, map[string]string{
		"src/main/resources/application.yml": "spring:\n  application:\n    name: customers-service\n" +
			"  config:\n    import: optional:configserver:${CONFIG_SERVER_URL:http://localhost:8888/}\n",
	})
	postgresDeps := Dependencies{Database: true, PostgreSQL: true, AzureIdentity: true}
	jdbcURL := "jdbc:postgresql://pg.example:5432/customers?" +
		"sslmode=verify-full&sslrootcert=/etc/ssl/certs/ca-certificates.crt&" +
		"authenticationPluginClassName=" + AzurePostgreSQLPlugin + "&azure.managedIdentityEnabled=true"

	// 1. Database-free service with configserver import stays DatabaseNone.
	cfgFree, err := LoadConfiguration(t.Context(), ConfigInput{Root: root})
	require.NoError(t, err)
	freeDS, err := InferDatasource(cfgFree, Dependencies{}, true)
	require.NoError(t, err)
	require.Equal(t, DatabaseNone, freeDS.Engine)

	// 2. Pre-provision / Package (requireFinal=false) defers cleanly when URL is not yet overridden.
	cfgPending, err := LoadConfiguration(t.Context(), ConfigInput{Root: root, AllowPending: true})
	require.NoError(t, err)
	pendingDS, err := InferDatasource(cfgPending, postgresDeps, false)
	require.NoError(t, err)
	require.True(t, pendingDS.SelectionPending)

	// 3. Final verification fails closed without explicit container datasource overrides.
	_, err = InferDatasource(cfgFree, postgresDeps, true)
	require.ErrorContains(t, err, "Config Server imports require explicit container datasource overrides")

	// 4. Final verification succeeds when Container App env supplies SPRING_DATASOURCE_URL + USERNAME.
	cfgOverridden, err := LoadConfiguration(t.Context(), ConfigInput{
		Root: root,
		Environment: map[string]string{
			"SPRING_DATASOURCE_URL":      jdbcURL,
			"SPRING_DATASOURCE_USERNAME": "customers_app",
		},
	})
	require.NoError(t, err)
	finalDS, err := InferDatasource(cfgOverridden, postgresDeps, true)
	require.NoError(t, err)
	require.Equal(t, DatabasePostgreSQL, finalDS.Engine)
	require.Equal(t, "customers", finalDS.Name)
	require.Equal(t, "customers_app", finalDS.Username)

	// 5. SPRING_CLOUD_CONFIG_ENABLED=false disables configserver import completely.
	disabledRoot := springConfigFixture(t, map[string]string{
		"src/main/resources/application.properties": "spring.config.import=configserver:not-a-valid-url\n" +
			"spring.datasource.url=" + jdbcURL + "\nspring.datasource.username=customers_app\n",
	})
	cfgDisabled, err := LoadConfiguration(t.Context(), ConfigInput{
		Root:        disabledRoot,
		Environment: map[string]string{"SPRING_CLOUD_CONFIG_ENABLED": "false"},
	})
	require.NoError(t, err)
	disabledDS, err := InferDatasource(cfgDisabled, postgresDeps, true)
	require.NoError(t, err)
	require.Equal(t, DatabasePostgreSQL, disabledDS.Engine)
}

func TestSpringProfileSelectorsExpandBeforeSplittingAcrossScalarAndIndexedForms(t *testing.T) {
	t.Run("scalar placeholder and default with commas", func(t *testing.T) {
		root := springConfigFixture(t, map[string]string{
			"src/main/resources/application.properties": "spring.profiles.active=${DEPLOY_PROFILES:prod,database}\n" +
				"spring.profiles.include=${INCLUDED_PROFILES:common,audit}\n",
			"src/main/resources/application-database.properties": "spring.datasource.username=db_user\n",
		})
		cfgDefault, err := LoadConfiguration(t.Context(), ConfigInput{Root: root})
		require.NoError(t, err)
		require.Equal(t, []string{"common", "audit", "prod", "database"}, cfgDefault.profiles)

		cfgEnv, err := LoadConfiguration(t.Context(), ConfigInput{
			Root:        root,
			Environment: map[string]string{"DEPLOY_PROFILES": "prod,database", "INCLUDED_PROFILES": "metrics,trace"},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"metrics", "trace", "prod", "database"}, cfgEnv.profiles)
	})

	t.Run("indexed YAML default and include lists", func(t *testing.T) {
		root := springConfigFixture(t, map[string]string{
			"src/main/resources/application.yaml": "spring:\n  profiles:\n" +
				"    default:\n      - ${DEFAULT_PROFILES:local,h2}\n" +
				"    include:\n      - ${INCLUDE_FIRST:shared,telemetry}\n",
		})
		cfg, err := LoadConfiguration(t.Context(), ConfigInput{Root: root})
		require.NoError(t, err)
		require.Equal(t, []string{"shared", "telemetry", "local", "h2"}, cfg.profiles)
	})
}

func TestSpringConfigurationDoesNotReadHostExternalFiles(t *testing.T) {
	root := springConfigFixture(t, map[string]string{
		"src/main/resources/application.properties": "spring.datasource.username=packaged",
		"application.properties":                    "spring.datasource.username=host",
	})
	configuration, err := LoadConfiguration(t.Context(), ConfigInput{Root: root})
	require.NoError(t, err)
	value, _, err := configuration.resolve("spring.datasource.username", false)
	require.NoError(t, err)
	require.Equal(t, "packaged", value)
	_, err = LoadConfiguration(t.Context(), ConfigInput{
		Root:        root,
		Environment: map[string]string{"SPRING_CONFIG_LOCATION": "file:./application.properties"},
	})
	require.Error(t, err)
}

func TestSpringConfigurationHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := LoadConfiguration(ctx, ConfigInput{Root: t.TempDir()})
	require.ErrorIs(t, err, context.Canceled)
}

func TestSpringConfigurationListOverridesReplaceLowerPriorityEntries(t *testing.T) {
	t.Run("env scalar replaces YAML list", func(t *testing.T) {
		root := springConfigFixture(t, map[string]string{
			"src/main/resources/application.yml":              "spring:\n  profiles:\n    active:\n      - local\n",
			"src/main/resources/application-local.properties": "spring.datasource.url=jdbc:h2:mem:local\n",
			"src/main/resources/application-prod.properties":  "spring.datasource.url=jdbc:postgresql://pg.example/prod\n",
		})
		cfg, err := LoadConfiguration(t.Context(), ConfigInput{
			Root:        root,
			Environment: map[string]string{"SPRING_PROFILES_ACTIVE": "prod"},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"prod"}, cfg.profiles)
		urlValue, present, err := cfg.resolve("spring.datasource.url", false)
		require.NoError(t, err)
		require.True(t, present)
		require.Equal(t, "jdbc:postgresql://pg.example/prod", urlValue)
	})

	t.Run("indexed env list replaces properties scalar", func(t *testing.T) {
		root := springConfigFixture(t, map[string]string{
			"src/main/resources/application.properties": "spring.profiles.active=local\n",
		})
		cfg, err := LoadConfiguration(t.Context(), ConfigInput{
			Root:        root,
			Environment: map[string]string{"SPRING_PROFILES_ACTIVE_0": "prod"},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"prod"}, cfg.profiles)
	})

	t.Run("shorter indexed list replaces longer YAML list", func(t *testing.T) {
		root := springConfigFixture(t, map[string]string{
			"src/main/resources/application.yml": "spring:\n  profiles:\n    active:\n      - local\n      - dev\n",
		})
		cfg, err := LoadConfiguration(t.Context(), ConfigInput{
			Root:        root,
			Environment: map[string]string{"SPRING_PROFILES_ACTIVE_0": "prod"},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"prod"}, cfg.profiles)
	})

	t.Run("empty override clears YAML list", func(t *testing.T) {
		root := springConfigFixture(t, map[string]string{
			"src/main/resources/application.yml": "spring:\n  profiles:\n    active:\n      - local\n",
		})
		cfg, err := LoadConfiguration(t.Context(), ConfigInput{
			Root:        root,
			Environment: map[string]string{"SPRING_PROFILES_ACTIVE": ""},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"default"}, cfg.profiles)
	})

	t.Run("mixed scalar and indexed in one source fails closed", func(t *testing.T) {
		root := springConfigFixture(t, map[string]string{
			"src/main/resources/application.properties": "",
		})
		_, err := LoadConfiguration(t.Context(), ConfigInput{
			Root: root,
			Environment: map[string]string{
				"SPRING_PROFILES_ACTIVE":   "prod",
				"SPRING_PROFILES_ACTIVE_0": "dev",
			},
		})
		require.ErrorContains(t, err, "conflicting scalar and indexed")
	})
}
