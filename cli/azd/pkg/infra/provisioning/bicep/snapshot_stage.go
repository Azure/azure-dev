// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/azure/azure-dev/cli/azd/pkg/azure"
	"github.com/azure/azure-dev/cli/azd/pkg/osutil"
)

var snapshotParameterName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// stageSnapshot uses the deployment's compiled inputs, so Bicep does not have to resolve
// imports or environment variables from a relocated copy of the source .bicepparam.
func stageSnapshot(template azure.RawArmTemplate, params azure.ArmParameters) (string, func(), error) {
	content, values, err := snapshotParameters(params)
	if err != nil {
		return "", nil, err
	}

	dir, err := osutil.MkdirPrivateTemp()
	if err != nil {
		return "", nil, fmt.Errorf("creating private snapshot directory: %w", err)
	}
	cleanup := func() {
		if err := os.RemoveAll(dir); err != nil {
			log.Print("provision validation: could not remove private snapshot directory")
		}
	}

	for _, file := range []struct {
		name string
		data []byte
	}{
		{"template.json", template},
		{"parameters.json", values},
		{"deployment.bicepparam", []byte(content)},
	} {
		if err := os.WriteFile(filepath.Join(dir, file.name), file.data, osutil.PermissionFileOwnerOnly); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("writing private snapshot input: %w", err)
		}
	}
	return filepath.Join(dir, "deployment.bicepparam"), cleanup, nil
}

// Keep values in JSON so quotes, nested objects and numbers are not translated into Bicep literals.
func snapshotParameters(params azure.ArmParameters) (string, []byte, error) {
	var content strings.Builder
	content.WriteString("using './template.json'\n")
	values := make(map[string]any)
	var assignments strings.Builder
	usedNames := make(map[string]bool, len(params))
	for name := range params {
		usedNames[strings.ToLower(name)] = true
	}
	resolvedName := "azdSnapshotValues"
	for usedNames[strings.ToLower(resolvedName)] {
		resolvedName += "_"
	}
	for _, name := range slices.Sorted(maps.Keys(params)) {
		if !snapshotParameterName.MatchString(name) {
			return "", nil, fmt.Errorf("cannot represent an ARM parameter name in Bicep")
		}
		param := params[name]
		if ref := param.KeyVaultReference; ref != nil {
			id, err := arm.ParseResourceID(ref.KeyVault.ID)
			if err != nil || !strings.EqualFold(id.ResourceType.String(), "Microsoft.KeyVault/vaults") ||
				id.SubscriptionID == "" || id.ResourceGroupName == "" || id.Name == "" {
				return "", nil, fmt.Errorf("cannot represent a Key Vault parameter reference in Bicep")
			}
			// Keep the reference, not the referenced value.
			parts := []string{id.SubscriptionID, id.ResourceGroupName, id.Name, ref.SecretName}
			if ref.SecretVersion != "" {
				parts = append(parts, ref.SecretVersion)
			}
			for i, part := range parts {
				parts[i] = snapshotBicepString(part)
			}
			fmt.Fprintf(&assignments, "param %s = az.getSecret(%s)\n", name, strings.Join(parts, ", "))
			continue
		}
		values[name] = param.Value
		fmt.Fprintf(&assignments, "param %s = %s.%s\n", name, resolvedName, name)
	}
	if len(values) > 0 {
		fmt.Fprintf(&content, "var %s = loadJsonContent('./parameters.json')\n", resolvedName)
	}
	content.WriteString(assignments.String())
	data, err := json.Marshal(values)
	if err != nil {
		return "", nil, fmt.Errorf("cannot serialize parameters for local snapshot")
	}
	return content.String(), data, nil
}

func snapshotBicepString(value string) string {
	escaped := strings.NewReplacer("\\", "\\\\", "'", "\\'", "${", "\\${", "\n", "\\n", "\r", "\\r", "\t", "\\t")
	return "'" + escaped.Replace(value) + "'"
}
