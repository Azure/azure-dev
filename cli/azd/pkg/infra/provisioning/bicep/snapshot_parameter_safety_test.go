// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/azure/azure-dev/cli/azd/pkg/azure"
	"github.com/stretchr/testify/require"
)

func TestSnapshotParameterSafety(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, template string
		params         azure.ArmParameters
		unsafe         bool
		unresolved     string
	}{
		{"plain value", `{"parameters":{"name":{"type":"string"}}}`,
			azure.ArmParameters{"name": {Value: "synthetic"}}, false, ""},
		{"secure string case-insensitive", `{"parameters":{"Secret":{"type":"secureString"}}}`,
			azure.ArmParameters{"secret": {Value: "synthetic"}}, false, "Secret"},
		{"secure object", `{"parameters":{"p":{"type":"secureObject"}}}`,
			azure.ArmParameters{"p": {Value: map[string]string{"fixture": "example"}}}, false, "p"},
		{"secure literal default", `{"parameters":{"p":{"type":"securestring","defaultValue":"synthetic"}}}`,
			nil, false, "p"},
		{"no populated secure value", `{"parameters":{"p":{"type":"securestring","defaultValue":null}}}`,
			nil, false, ""},
		{"secure reference with escaped name",
			`{"parameters":{"p":{"$ref":"#/definitions/a~1b"}},"definitions":{"a/b":{"type":"secureObject"}}}`,
			azure.ArmParameters{"p": {Value: map[string]string{"fixture": "example"}}}, false, "p"},
		{"nested secure array",
			`{"parameters":{"p":{"type":"object","properties":{` +
				`"children":{"type":"array","items":{"type":"securestring"}}}}}}`,
			azure.ArmParameters{"p": {Value: map[string]any{"children": []string{"synthetic"}}}}, false, "p"},
		{"unknown ref", `{"parameters":{"p":{"$ref":"#/definitions/missing"}}}`,
			azure.ArmParameters{"p": {Value: "synthetic"}}, false, "p"},
		{"undeclared populated input", `{"parameters":{}}`,
			azure.ArmParameters{"p": {Value: "synthetic"}}, true, ""},
		{"only key vault reference", `{"parameters":{"p":{"type":"securestring"}}}`,
			azure.ArmParameters{"p": {KeyVaultReference: &azure.KeyVaultParameterReference{}}}, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			template := azure.RawArmTemplate(tc.template)
			if tc.unsafe {
				path, cleanup, err := stageSnapshot(template, tc.params)
				require.ErrorIs(t, err, errUnsafeSnapshotParameters)
				require.Empty(t, path)
				require.Nil(t, cleanup)
			} else {
				staged, params, unresolved, err := prepareSnapshotInputs(template, tc.params)
				require.NoError(t, err)
				if tc.unresolved == "" {
					require.Empty(t, unresolved)
					require.Equal(t, template, staged)
					require.Equal(t, len(tc.params), len(params))
				} else {
					require.Equal(t, map[string]bool{tc.unresolved: true}, unresolved)
					require.Empty(t, params)
					require.NotContains(t, string(staged), "synthetic")
					require.NotContains(t, string(staged), "defaultValue")
				}
			}
		})
	}
}

func TestSnapshotSchemaClassifierReusesCompletedDefinitions(t *testing.T) {
	t.Parallel()

	const ref = "#/definitions/label"
	classifier := snapshotSchemaClassifier{
		definitions:    map[string]*snapshotParameterSchema{"label": {Type: "string"}},
		active:         make(map[string]bool),
		knownNonSecure: make(map[string]bool),
	}

	require.False(t, classifier.mayBeSecure(&snapshotParameterSchema{Ref: ref}))
	require.Equal(t, map[string]bool{"label": true}, classifier.knownNonSecure)
	require.Empty(t, classifier.active)

	// A sibling schema still needs checking even when the reference is cached.
	require.True(t, classifier.mayBeSecure(&snapshotParameterSchema{
		Ref:        ref,
		Properties: map[string]*snapshotParameterSchema{"value": {Type: "secureString"}},
	}))
	require.False(t, classifier.mayBeSecure(&snapshotParameterSchema{Ref: ref}))
}

func TestSnapshotNestedSecureParameters(t *testing.T) {
	t.Parallel()
	const emptyListType = `{"type":"array","items":{"type":"secureString"}}`
	const objectWithList = `"type":"secureObject","properties":{"secureList":` + emptyListType + `}`
	const root = `{"parameters":{"parent":{"type":"secureString"}},"resources":%s}`
	const deployment = `{"type":"Microsoft.Resources/deployments","properties":{
        "template":{"parameters":{"child":%s},"resources":%s},"parameters":%s}}`
	for _, form := range []string{`[%s]`, `{"module":%s}`} {
		for _, tc := range []struct {
			name, schema, binding string
			rejected              bool
		}{
			{"no binding", `{"type":"secureString"}`, `{}`, false},
			{"parent secure parameter", `{"type":"secureString"}`,
				`{"child":{"value":"[parameters('parent')]"}}`, false},
			{"non-secret empty defaults", `{"type":"secureObject","defaultValue":{}}`, `{}`, false},
			{"empty child list", emptyListType, `{"child":{"value":[]}}`, false},
			{"object with empty child list", `{` + objectWithList + `}`,
				`{"child":{"value":{"secureList":[]}}}`, false},
			{"default object with empty child list", `{` + objectWithList + `,"defaultValue":{"secureList":[]}}`,
				`{}`, false},
			{"scaffold empty secrets wrapper", `{"type":"secureObject"}`,
				`{"child":{"value":{"secureList":[]}}}`, false},
			{"scaffold empty secrets wrapper default", `{"type":"secureObject","defaultValue":{"secureList":[]}}`,
				`{}`, false},
			{"unclassified empty member", `{"type":"secureObject"}`,
				`{"child":{"value":{"other":[]}}}`, true},
			{"populated secrets wrapper", `{"type":"secureObject"}`,
				`{"child":{"value":{"secureList":[1]}}}`, true},
			{"unclassified computed parameter", `{"type":"secureObject"}`,
				`{"child":{"value":"[createObject()]"}}`, true},
			{"literal default", `{"type":"secureString","defaultValue":"synthetic"}`, `{}`, true},
			{"literal binding", `{"type":"secureString"}`, `{"child":{"value":"synthetic"}}`, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				child := fmt.Sprintf(deployment, tc.schema, `[]`, tc.binding)
				// Exercise more than one depth as well as the two collection forms.
				outer := fmt.Sprintf(deployment, `{"type":"string"}`, fmt.Sprintf(form, child), `{}`)
				if tc.name == "parent secure parameter" {
					outer = child
				}
				template := azure.RawArmTemplate(fmt.Sprintf(root, fmt.Sprintf(form, outer)))
				staged, _, _, err := prepareSnapshotInputs(template, nil)
				if tc.rejected {
					require.ErrorIs(t, err, errUnsafeSnapshotParameters)
					require.Empty(t, staged)
				} else {
					require.NoError(t, err)
					require.Equal(t, template, staged)
				}
			})
		}
	}
}

func TestSnapshotRootSecureDefaultsAndOverrides(t *testing.T) {
	t.Parallel()
	template := azure.RawArmTemplate(`{"parameters":{
    "s":{"type":"secureString","defaultValue":""},
    "o":{"type":"secureObject","defaultValue":{}},
    "q":{"type":"secureString","defaultValue":"synthetic-unused"},
    "p":{"type":"secureString","defaultValue":"synthetic-replaced"}
 }}`)
	params := azure.ArmParameters{"p": {Value: "synthetic-supplied"}, "q": {Value: ""}}
	staged, sanitized, unresolved, err := prepareSnapshotInputs(template, params)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"p": true}, unresolved)
	require.Equal(t, azure.ArmParameters{"q": {Value: ""}}, sanitized)
	require.Equal(t, "synthetic-supplied", params["p"].Value)
	require.NotContains(t, string(staged), "synthetic")
	var schema snapshotTemplateSchema
	require.NoError(t, json.Unmarshal(staged, &schema))
	require.JSONEq(t, `""`, string(schema.Parameters["s"].Default))
	require.JSONEq(t, `{}`, string(schema.Parameters["o"].Default))
}

func TestSnapshotScaffoldSecureLists(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, metadata, entries string
		unresolved              int
	}{
		{"protected parameter", "Container Apps", `[{"name":"db-url","value":"[parameters('p')]"}]`, 1},
		{"protected format arguments", "Container Apps",
			`[{"name":"db-url","value":"[format('synthetic:{0}', parameters('p'))]"}]`, 1},
		{"unclassified expression", "Container Apps",
			`[{"name":"db-url","value":"[resourceGroup().location]"}]`, -1},
		{"unknown parameter", "Container Apps", `[{"name":"db-url","value":"[parameters('unknown')]"}]`, -1},
		{"ordinary parameter in value", "Container Apps", `[{"name":"db-url","value":"[parameters('identity')]"}]`, -1},
		{"key vault references", "Container Apps",
			`[{"name":"db-url","identity":"[parameters('identity')]","keyVaultUrl":"[parameters('uri')]"}]`, 2},
		{"genuinely empty list", "Container Apps", `[]`, 0},
		{"literal rejected", "Container Apps", `[{"name":"db-url","value":"synthetic"}]`, -1},
		{"unknown module rejected", "Custom module", `[{"name":"db-url","value":"[parameters('p')]"}]`, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, collection := range []string{`[%s]`, `{"app":%s}`} {
				child := fmt.Sprintf(`{"type":"Microsoft.Resources/deployments","location":"eastus","properties":{
					"parameters":{"secrets":{"value":{"secureList":%s}}},
					"template":{"metadata":{"name":%q},"parameters":{"secrets":{"type":"secureObject"}}}
				}}`, tc.entries, tc.metadata)
				raw := azure.RawArmTemplate(fmt.Sprintf(`{
					"parameters":{
						"AZDSNAPSHOTSECURE0":{"type":"string","defaultValue":"original"},
						"p":{"type":"secureString"},
						"identity":{"type":"string"},
						"uri":{"type":"string"}
					},
					"resources":%s}`, fmt.Sprintf(collection, child)))
				staged, _, unresolved, err := prepareSnapshotInputs(raw, nil)
				if tc.unresolved < 0 {
					require.ErrorIs(t, err, errUnsafeSnapshotParameters)
					require.Nil(t, staged)
					continue
				}
				require.NoError(t, err)
				require.Len(t, unresolved, tc.unresolved)
				if tc.unresolved == 0 {
					require.Equal(t, raw, staged)
					continue
				}
				require.Contains(t, string(staged), `"name":"db-url"`)
				require.Contains(t, string(staged), `"location":"eastus"`)
				require.Contains(t, string(staged), `"AZDSNAPSHOTSECURE0":{"type":"string","defaultValue":"original"}`)
				require.Contains(t, string(staged), `"azdSnapshotSecure1":{"type":"secureString"}`)
				require.NotContains(t, string(staged), "parameters('p')")
				require.NotContains(t, string(staged), "synthetic:{0}")
				require.NotContains(t, string(staged), "parameters('identity')")
				require.NotContains(t, string(staged), "parameters('uri')")
				require.Contains(t, string(raw), tc.entries)
			}
		})
	}
}

func TestSnapshotNestedScaffoldScopes(t *testing.T) {
	t.Parallel()
	raw := azure.RawArmTemplate(`{
		"parameters":{"p":{"type":"secureString"},"AZDSNAPSHOTSECURE0":{"type":"string"}},
		"resources":[{"type":"Microsoft.Resources/deployments","properties":{
			"expressionEvaluationOptions":{"scope":"inner"},
			"parameters":{"p":{"value":"[parameters('p')]"}},
			"template":{
				"parameters":{"p":{"type":"secureString"},"AZDSNAPSHOTSECURE1":{"type":"string"}},
				"resources":{"app":{"type":"Microsoft.Resources/deployments","properties":{
					"parameters":{"secrets":{"value":{"secureList":[{"name":"db-url","value":"[parameters('p')]"}]}}},
					"template":{"metadata":{"name":"Container Apps"},"parameters":{"secrets":{"type":"secureObject"}}}
				}}}
			}
		}}]
	}`)
	staged, _, unresolved, err := prepareSnapshotInputs(raw, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"azdSnapshotSecure1": true}, unresolved)
	var root struct {
		Parameters map[string]json.RawMessage
		Resources  []struct {
			Properties struct {
				Parameters map[string]json.RawMessage
				Template   struct {
					Parameters map[string]json.RawMessage
					Resources  map[string]struct {
						Properties struct {
							Parameters map[string]json.RawMessage
						}
					}
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(staged, &root))
	require.Len(t, root.Resources, 1)
	for _, scope := range []string{"outer", ""} {
		replacement := ""
		if scope != "" {
			replacement = `"expressionEvaluationOptions":{"scope":"outer"},`
		}
		unsafeScope := strings.Replace(string(raw), `"expressionEvaluationOptions":{"scope":"inner"},`, replacement, 1)
		_, _, _, err = prepareSnapshotInputs(azure.RawArmTemplate(unsafeScope), nil)
		require.ErrorIs(t, err, errUnsafeSnapshotParameters, scope)
	}

	child := root.Resources[0].Properties
	require.JSONEq(t, `{"type":"secureString"}`, string(root.Parameters["azdSnapshotSecure1"]))
	require.JSONEq(t, `{"value":"[parameters('azdSnapshotSecure1')]"}`, string(child.Parameters["azdSnapshotSecure0"]))
	require.JSONEq(t, `{"type":"secureString"}`, string(child.Template.Parameters["azdSnapshotSecure0"]))
	require.JSONEq(t, `{"value":{"secureList":[{"name":"db-url","value":"[parameters('azdSnapshotSecure0')]"}]}}`,
		string(child.Template.Resources["app"].Properties.Parameters["secrets"]))
}

func TestSnapshotComputedBindings(t *testing.T) {
	t.Parallel()
	const template = `{
		"parameters":{"adminPassword":{"type":"secureString"},"name":{"type":"string"}},
		"resources":[{"type":"Microsoft.Resources/deployments","properties":{
			"parameters":{"token":{"value":%q},"count":"[if(true(), createObject('value', 2), createObject())]"},
			"template":{"parameters":{"token":{"type":"secureString"},"count":{"type":"int"}}}
		}}]
	}`
	for _, tc := range []struct {
		name, expression string
		safe             bool
	}{
		{"formatted", "[format('{0}-suffix', parameters('adminPassword'))]", true},
		{"variable", "[variables('connectionString')]", false},
		{"mixed", "[format('{0}-{1}', parameters('adminPassword'), variables('connectionString'))]", false},
		{"ordinary parameter", "[format('{0}', parameters('name'))]", false},
		{"undeclared", "[format('{0}', parameters('other'))]", false},
		{"literal", "synthetic-literal", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := fmt.Sprintf(template, tc.expression)
			if !tc.safe {
				raw = strings.Replace(raw, `"resources":`,
					`"variables":{"connectionString":"synthetic-plaintext"},"resources":`, 1)
			}
			staged, _, unresolved, err := prepareSnapshotInputs(azure.RawArmTemplate(raw), nil)
			if !tc.safe {
				require.ErrorIs(t, err, errUnsafeSnapshotParameters)
				require.Nil(t, staged)
				return
			}
			require.NoError(t, err)
			require.Equal(t, map[string]bool{"azdSnapshotSecure0": true}, unresolved)
			require.Contains(t, string(staged), `"token":{"value":"[parameters('azdSnapshotSecure0')]"}`)
			require.Contains(t, string(staged), "createObject('value', 2)")
			require.NotContains(t, string(staged), "suffix")
		})
	}
}

func TestSnapshotScaffoldOutputDependencies(t *testing.T) {
	t.Parallel()
	const db = `[format('postgresql://{0}:{1}@{2}:5432/{3}', variables('postgresDatabaseUser'), ` +
		`parameters('postgresDatabasePassword'), reference(resourceId('Microsoft.Resources/deployments', ` +
		`'postgresServer'), '2025-04-01').outputs.fqdn.value, variables('postgresDatabaseName'))]`
	const raw = `{
		"parameters":{"postgresDatabasePassword":{"type":"secureString"}},
		"variables":{"postgresDatabaseUser":"psqladmin","postgresDatabaseName":"appdb"},
		"resources":{
			"db":{"type":"Microsoft.Resources/deployments","name":"postgresServer","properties":{"template":{
				"outputs":{"fqdn":{"type":"string","value":"[reference('flexibleServer').fullyQualifiedDomainName]"}}
			}}},
			"app":{"type":"Microsoft.Resources/deployments","properties":{
				"parameters":{"secrets":{"value":{"secureList":[{"name":"db-url","value":"` + db + `"}]}}},
				"template":{"metadata":{"name":"Container Apps"},"parameters":{"secrets":{"type":"secureObject"}}}
			}}
		}
	}`
	staged, _, unresolved, err := prepareSnapshotInputs(azure.RawArmTemplate(raw), nil)
	require.NoError(t, err)
	require.Len(t, unresolved, 1)
	require.NotContains(t, string(staged), "postgresql://")
	for _, dep := range []string{
		"psqladmin", "appdb", "[reference('flexibleServer').fullyQualifiedDomainName]", "postgresServer",
	} {
		bad := strings.Replace(raw, dep, "[variables('untrusted')]", 1)
		staged, _, _, err := prepareSnapshotInputs(azure.RawArmTemplate(bad), nil)
		require.ErrorIs(t, err, errUnsafeSnapshotParameters, dep)
		require.Nil(t, staged)
	}
}

func TestSnapshotKeyVaultExports(t *testing.T) {
	t.Parallel()
	const lookup = "listKeys(resourceId('Microsoft.Cache/redis', parameters('name')), '2024-03-01').primaryKey"
	const export = "[union(createArray(), if(contains(parameters('secretsExportConfiguration'), " +
		"'primaryAccessKeyName'), createArray(createObject('name', parameters('secretsExportConfiguration')." +
		"primaryAccessKeyName, 'value', " + lookup + ")), createArray()))]"
	require.True(t, snapshotVaultExports(export))
	for _, replacement := range []string{"'literal'", "variables('connectionString')", "parameters('unprotected')"} {
		require.False(t, snapshotVaultExports(strings.Replace(export, lookup, replacement, 1)))
	}
	require.False(t, snapshotVaultExports(strings.Replace(export, "primaryAccessKeyName", "other", 1)))
	require.False(t, snapshotVaultExports(export+"trailing"))
}

func TestSnapshotKeyVaultSecretNamesAndValues(t *testing.T) {
	t.Parallel()
	parent := map[string]snapshotParameterInfo{
		"p":     {sensitive: true, schema: &snapshotParameterSchema{Type: "secureString"}},
		"plain": {schema: &snapshotParameterSchema{Type: "string"}},
	}
	for _, name := range []string{"AZURE-OPENAI-KEY", "SqlPassword", "1key", strings.Repeat("a", 127)} {
		raw := json.RawMessage(fmt.Sprintf(`[{"name":%q,"value":"[parameters('p')]"}]`, name))
		require.True(t, snapshotVaultSecrets(raw, parent), name)
	}
	for _, name := range []string{"", "bad_name", strings.Repeat("a", 128), "[parameters('p')]"} {
		raw := json.RawMessage(fmt.Sprintf(`[{"name":%q,"value":"[parameters('p')]"}]`, name))
		require.False(t, snapshotVaultSecrets(raw, parent), name)
	}
	require.False(t, snapshotVaultSecrets(json.RawMessage(`[{"name":"key","value":"literal"}]`), parent))
	require.False(t, snapshotVaultSecrets(json.RawMessage(`[{"name":"key","value":"[parameters('plain')]"}]`), parent))
}

func TestSnapshotKeyVaultIteration(t *testing.T) {
	t.Parallel()
	parent := map[string]snapshotParameterInfo{
		"secrets": {sensitive: true, schema: &snapshotParameterSchema{Type: "array"}},
	}
	const value = "[coalesce(parameters('secrets'), createArray())[copyIndex()].value]"
	const contentType = "[tryGet(coalesce(parameters('secrets'), createArray())[copyIndex()], 'contentType')]"
	require.True(t, snapshotVaultIteration(value, parent))
	require.True(t, snapshotVaultIteration(contentType, parent))
	require.False(t, snapshotVaultIteration(strings.Replace(value, "copyIndex()", "0", 1), parent))
	require.False(t, snapshotVaultIteration(value, nil))
}

func TestSnapshotKeyVaultOutputDependencies(t *testing.T) {
	t.Parallel()
	const identity = "[resourceId('Microsoft.ManagedIdentity/userAssignedIdentities', parameters('name'))]"
	const vault = "[if(not(equals(parameters('secretsExportConfiguration'), null())), " +
		"toObject(reference('secretsExport').outputs.secretsSet.value, " +
		"lambda('secret', last(split(lambdaVariables('secret').secretResourceId, '/'))), " +
		"lambda('secret', lambdaVariables('secret'))), createObject())]"
	modules := snapshotOutputIndex{
		"appidentity": {"resourceId": {Type: "string", Value: json.RawMessage(fmt.Sprintf("%q", identity))}},
		"redisdeployment": {"exportedSecrets": {
			Ref: "#/definitions/secretsOutputType", Value: json.RawMessage(fmt.Sprintf("%q", vault)),
		}},
	}
	const identityRef = "[reference(resourceId('Microsoft.Resources/deployments', 'appIdentity'), " +
		"'2025-04-01').outputs.resourceId.value]"
	const redisRef = "[reference(resourceId('Microsoft.Resources/deployments', 'redisDeployment'), " +
		"'2025-04-01').outputs.exportedSecrets.value['redis-url'].secretUri]"
	require.True(t, snapshotScaffoldOutput(identityRef, "resourceId", "", modules))
	require.True(t, snapshotScaffoldOutput(redisRef, "exportedSecrets", "redis-url", modules))
	require.False(t, snapshotScaffoldOutput(redisRef, "exportedSecrets", "mongodb-url", modules))
	modules["appidentity"]["resourceId"] = snapshotModuleOutput{Type: "string", Value: json.RawMessage(`"literal"`)}
	require.False(t, snapshotScaffoldOutput(identityRef, "resourceId", "", modules))
	modules["redisdeployment"]["exportedSecrets"] = snapshotModuleOutput{
		Ref: "#/definitions/secretsOutputType", Value: json.RawMessage(`"literal"`),
	}
	require.False(t, snapshotScaffoldOutput(redisRef, "exportedSecrets", "redis-url", modules))
}

// Outer evaluation resolves descendants against the enclosing template, not the
// child template's secure declaration with the same name.
func TestSnapshotNestedSecureBindingScope(t *testing.T) {
	t.Parallel()
	const template = `{
		"parameters":{"p":{"type":"string"},"rootSecure":{"type":"secureString"}},
		"resources":[{"type":"Microsoft.Resources/deployments","properties":{
			%s
			"parameters":{"p":{"value":"[parameters('rootSecure')]"}},
			"template":{"parameters":{"p":{"type":"secureString"}},"resources":[
				{"type":"Microsoft.Resources/deployments","properties":{
					"parameters":{"token":{"value":"[parameters('p')]"}},
					"template":{"parameters":{"token":{"type":"secureString"}}}
				}}
			]}
		}}]
	}`
	for _, tc := range []struct {
		name, scope string
		safe        bool
	}{
		{"inner", `"expressionEvaluationOptions":{"scope":"inner"},`, true},
		{"outer", `"expressionEvaluationOptions":{"scope":"outer"},`, false},
		{"omitted", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := azure.RawArmTemplate(fmt.Sprintf(template, tc.scope))
			staged, _, _, err := prepareSnapshotInputs(raw, azure.ArmParameters{
				"p": {Value: "synthetic-ordinary-parent"}, "rootSecure": {Value: "synthetic-secure-parent"},
			})
			if tc.safe {
				require.NoError(t, err)
				require.NotNil(t, staged)
			} else {
				require.ErrorIs(t, err, errUnsafeSnapshotParameters)
				require.Nil(t, staged)
			}
		})
	}
}

func TestSnapshotNonSensitiveNestedBindingWithUnknownScope(t *testing.T) {
	t.Parallel()
	raw := azure.RawArmTemplate(`{
		"resources":[{"type":"Microsoft.Resources/deployments","properties":{
			"template":{"resources":[{"type":"Microsoft.Resources/deployments","properties":{
				"parameters":{"name":{"value":"synthetic"}},
				"template":{"parameters":{"name":{"type":"string"}}}
			}}]}
		}}]
	}`)
	staged, _, _, err := prepareSnapshotInputs(raw, nil)
	require.NoError(t, err)
	require.Equal(t, raw, staged)
}
