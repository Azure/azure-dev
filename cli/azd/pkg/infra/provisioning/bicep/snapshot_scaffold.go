// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"encoding/json"
	"iter"
	"regexp"
	"strings"
)

// These checks recognize the shapes emitted by resources/scaffold/templates/resources.bicept
// and its Azure Verified Modules. A binding can reference data that remains elsewhere in
// template.json, so replacing the binding alone does not make arbitrary expressions safe.
type snapshotOutputIndex map[string]map[string]snapshotModuleOutput

type snapshotModuleOutput struct {
	Type  string          `json:"type"`
	Ref   string          `json:"$ref"`
	Value json.RawMessage `json:"value"`
}

// Index only unambiguous inline siblings in the same deployment scope.
func snapshotModuleOutputs(resources iter.Seq[json.RawMessage]) snapshotOutputIndex {
	modules := make(snapshotOutputIndex)
	for raw := range resources {
		var resource snapshotDeploymentResource
		if json.Unmarshal(raw, &resource) != nil || !strings.EqualFold(resource.Type, "Microsoft.Resources/deployments") {
			continue
		}
		key := strings.ToLower(resource.Name)
		if _, exists := modules[key]; exists {
			modules[key] = nil
			continue
		}
		// The recursive walk checks the template and rejects linked deployments.
		// Only decode the outputs here, regardless of the depth of its resources.
		var props struct {
			Template struct {
				Outputs map[string]snapshotModuleOutput
			}
		}
		if json.Unmarshal(resource.Properties, &props) == nil {
			modules[key] = props.Template.Outputs
		}
	}
	return modules
}

var snapshotSecretName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,253}$`)
var snapshotVaultSecretName = regexp.MustCompile(`^[a-zA-Z0-9-]{1,127}$`)

// Key Vault's copy loop reads only the secret array. Keep the loop and its
// item count intact when the values already come from secure parameters.
func snapshotVaultSecrets(raw json.RawMessage, parent map[string]snapshotParameterInfo) bool {
	var entries []map[string]string
	if json.Unmarshal(raw, &entries) != nil || len(entries) == 0 {
		return false
	}
	for _, entry := range entries {
		if len(entry) != 2 || !snapshotVaultSecretName.MatchString(entry["name"]) ||
			!snapshotStringReference(entry["value"], parent, true) {
			return false
		}
	}
	return true
}

// The scaffold's Redis and Cosmos modules assemble Key Vault exports at deployment
// time. Keep the conditions and copy counts. Only accept the module's lookups,
// never literal values or expressions that could leave a secret in a variable.
const (
	snapshotAccountID  = `resourceId\('Microsoft.DocumentDB/databaseAccounts', parameters\('name'\)\)`
	snapshotRedisID    = `resourceId\('Microsoft.Cache/redis', parameters\('name'\)\)`
	snapshotAPIVersion = `, '\d{4}-\d{2}-\d{2}'`
	snapshotRedisKey   = `listKeys\(` + snapshotRedisID + snapshotAPIVersion + `\)\.(?:primary|secondary)Key`
)

var snapshotExportEntry = regexp.MustCompile(
	`^, if\(contains\(parameters\('secretsExportConfiguration'\), '([a-zA-Z]+)'\), ` +
		`createArray\(createObject\('name', parameters\('secretsExportConfiguration'\)\.([a-zA-Z]+), 'value', (?:` +
		`listKeys\(` + snapshotAccountID + snapshotAPIVersion + `\)\.(?:primary|secondary)(?:Readonly)?MasterKey|` +
		`listConnectionStrings\(` + snapshotAccountID + snapshotAPIVersion +
		`\)\.connectionStrings\[[0-3]\]\.connectionString|` +
		snapshotRedisKey + `|format\('rediss://:\{0\}@\{1\}:6380', ` + snapshotRedisKey +
		`, reference\('redis'\)\.hostName\)` +
		`)\)\), createArray\(\)\)`,
)

func snapshotVaultExports(expression string) bool {
	body, ok := strings.CutPrefix(expression, "[union(createArray()")
	if !ok {
		return false
	}
	for {
		entry := snapshotExportEntry.FindStringSubmatch(body)
		if len(entry) != 3 || entry[1] != entry[2] {
			return false
		}
		body = body[len(entry[0]):]
		if body == ")]" {
			return true
		}
	}
}

func snapshotVaultIteration(expression string, parent map[string]snapshotParameterInfo) bool {
	secrets := parent["secrets"]
	if !secrets.sensitive || secrets.schema == nil || !strings.EqualFold(secrets.schema.Type, "array") {
		return false
	}
	return expression == "[coalesce(parameters('secrets'), createArray())[copyIndex()].value]" ||
		expression == "[tryGet(coalesce(parameters('secrets'), createArray())[copyIndex()], 'contentType')]"
}

func snapshotScaffoldSecrets(
	raw json.RawMessage, parent map[string]snapshotParameterInfo, variables map[string]json.RawMessage,
	modules snapshotOutputIndex, nextInput func() string,
) (json.RawMessage, error) {
	var wrapper map[string]json.RawMessage
	if json.Unmarshal(raw, &wrapper) != nil || len(wrapper) != 1 {
		return nil, errUnsafeSnapshotParameters
	}
	var list []map[string]string
	if json.Unmarshal(wrapper["secureList"], &list) != nil || len(list) == 0 {
		return nil, errUnsafeSnapshotParameters
	}
	for _, entry := range list {
		if !snapshotSecretName.MatchString(entry["name"]) {
			return nil, errUnsafeSnapshotParameters
		}
		switch {
		case len(entry) == 2 && (snapshotSecureStringExpression(entry["value"], parent) ||
			snapshotScaffoldDatabaseURL(entry["value"], entry["name"], parent, variables, modules)):
			entry["value"] = nextInput()
		case len(entry) == 3 && (snapshotStringReference(entry["identity"], parent, false) ||
			snapshotScaffoldOutput(entry["identity"], "resourceId", "", modules)) &&
			(snapshotStringReference(entry["keyVaultUrl"], parent, false) ||
				snapshotScaffoldOutput(entry["keyVaultUrl"], "exportedSecrets", entry["name"], modules)):
			entry["identity"], entry["keyVaultUrl"] = nextInput(), nextInput()
		default:
			return nil, errUnsafeSnapshotParameters
		}
	}
	// Preserve entry order, count, and reference names. Values remain unknown,
	// rather than becoming empty strings or otherwise misleading the evaluator.
	return json.Marshal(map[string][]map[string]string{"secureList": list})
}

// Bicep emits these references for outputs of inline modules in the same
// resource group. Reject cross-scope references, dynamic names, and
// replacements for the scaffold's known public metadata outputs.
var snapshotScaffoldReference = regexp.MustCompile(
	`(?i)^\[reference\(resourceId\('Microsoft.Resources/deployments', '([a-z0-9_-]+)'\)` + snapshotAPIVersion +
		`\)\.outputs\.([a-zA-Z]+)\.value(?:\['([a-z0-9-]+)'\]\.secretUri)?\]$`,
)

func snapshotScaffoldOutput(
	expression, field, entryName string, modules snapshotOutputIndex,
) bool {
	match := snapshotScaffoldReference.FindStringSubmatch(expression)
	if entryName == "redis-pass" {
		entryName = "redis-password"
	}
	if len(match) != 4 || !strings.EqualFold(match[2], field) || match[3] != entryName {
		return false
	}
	module := match[1]
	output := modules[strings.ToLower(module)][field]
	var value string
	switch field {
	case "resourceId":
		return strings.HasSuffix(strings.ToLower(module), "identity") && strings.EqualFold(output.Type, "string") &&
			json.Unmarshal(output.Value, &value) == nil &&
			value == "[resourceId('Microsoft.ManagedIdentity/userAssignedIdentities', parameters('name'))]"
	case "fqdn":
		return (strings.EqualFold(module, "postgresServer") || strings.EqualFold(module, "mysqlServer")) &&
			strings.EqualFold(output.Type, "string") && json.Unmarshal(output.Value, &value) == nil &&
			value == "[reference('flexibleServer').fullyQualifiedDomainName]"
	case "exportedSecrets":
		return snapshotScaffoldVaultURI(module, entryName, output)
	default:
		return false
	}
}

// Match the public AVM outputs used by the scaffold, not an arbitrary "secret"
// output. The URI is used only to classify the shape; no reference is evaluated.
func snapshotScaffoldVaultURI(module, entryName string, output snapshotModuleOutput) bool {
	var value string
	if output.Ref != "#/definitions/secretsOutputType" || json.Unmarshal(output.Value, &value) != nil {
		return false
	}
	known := (strings.EqualFold(module, "redisDeployment") &&
		(entryName == "redis-password" || entryName == "redis-url")) ||
		(strings.EqualFold(module, "cosmosMongo") && entryName == "mongodb-url")
	return known && value == "[if(not(equals(parameters('secretsExportConfiguration'), null())), "+
		"toObject(reference('secretsExport').outputs.secretsSet.value, "+
		"lambda('secret', last(split(lambdaVariables('secret').secretResourceId, '/'))), "+
		"lambda('secret', lambdaVariables('secret'))), createObject())]"
}

var snapshotScaffoldDatabaseFormat = regexp.MustCompile(
	`^\[format\('(postgresql|mysql)://\{0\}:\{1\}@\{2\}:(5432|3306)/\{3\}', ` +
		`variables\('([a-zA-Z]+)'\), parameters\('([a-zA-Z]+)'\), ` +
		`(reference\(.*\)\.outputs\.fqdn\.value), variables\('([a-zA-Z]+)'\)\)\]$`,
)

var snapshotDatabaseIdentifier = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,62}$`)

func snapshotScaffoldDatabaseURL(
	expression, name string, parent map[string]snapshotParameterInfo, variables map[string]json.RawMessage,
	modules snapshotOutputIndex,
) bool {
	match := snapshotScaffoldDatabaseFormat.FindStringSubmatch(expression)
	if len(match) != 7 {
		return false
	}
	prefix, port, key, user := "postgres", "5432", "db-url", "psqladmin"
	if match[1] == "mysql" {
		prefix, port, key, user = "mysql", "3306", "mysql-url", "mysqladmin"
	}
	if match[2] != port || name != key || match[3] != prefix+"DatabaseUser" ||
		match[4] != prefix+"DatabasePassword" || match[6] != prefix+"DatabaseName" ||
		!snapshotStringParameter(match[4], parent, true) {
		return false
	}
	var declaredUser, database string
	return json.Unmarshal(variables[match[3]], &declaredUser) == nil && declaredUser == user &&
		json.Unmarshal(variables[match[6]], &database) == nil && snapshotDatabaseIdentifier.MatchString(database) &&
		snapshotScaffoldOutput("["+match[5]+"]", "fqdn", "", modules)
}
