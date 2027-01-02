// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"bytes"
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
	template, params, unresolved, err := prepareSnapshotInputs(template, params)
	if err != nil {
		return "", nil, err
	}
	content, err := snapshotParameters(params, unresolved)
	if err != nil {
		return "", nil, err
	}

	if len(unresolved) > 0 {
		log.Print("provision validation: secure inputs remain unresolved in the local snapshot")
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

	root, err := os.OpenRoot(dir)
	if err != nil {
		cleanup()
		return "", nil, fmt.Errorf("opening private snapshot directory: %w", err)
	}
	defer root.Close()

	for _, file := range []struct {
		name string
		data []byte
	}{
		{"template.json", template},
		{"deployment.bicepparam", []byte(content)},
	} {
		err := writeSnapshotInput(root, file.name, file.data)
		if err != nil {
			root.Close()
			cleanup()
			return "", nil, fmt.Errorf("writing private snapshot input: %w", err)
		}
	}
	return filepath.Join(dir, "deployment.bicepparam"), cleanup, nil
}

func writeSnapshotInput(root *os.Root, name string, data []byte) error {
	file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, osutil.PermissionFileOwnerOnly)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

// Emit an expression for each value instead of loading an aggregate JSON file. Splitting
// objects and arrays into their constituent literals avoids Bicep's limit on a single string.
func snapshotParameters(params azure.ArmParameters, unresolved map[string]bool) (string, error) {
	var content strings.Builder
	content.WriteString("using './template.json'\n")
	names := make(map[string]bool, len(params)+len(unresolved))
	for name := range params {
		names[name] = true
	}
	maps.Copy(names, unresolved)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if !snapshotParameterName.MatchString(name) {
			return "", fmt.Errorf("cannot represent an ARM parameter name in Bicep")
		}
		if unresolved[name] {
			fmt.Fprintf(&content, "param %s = sys.externalInput('azd.secureParameter', %s)\n",
				name, snapshotBicepString(name))
			continue
		}
		param := params[name]
		if ref := param.KeyVaultReference; ref != nil {
			id, err := arm.ParseResourceID(ref.KeyVault.ID)
			if err != nil || !strings.EqualFold(id.ResourceType.String(), "Microsoft.KeyVault/vaults") ||
				id.SubscriptionID == "" || id.ResourceGroupName == "" || id.Name == "" {
				return "", fmt.Errorf("cannot represent a Key Vault parameter reference in Bicep")
			}
			// Keep the reference, not the referenced value.
			parts := []string{id.SubscriptionID, id.ResourceGroupName, id.Name, ref.SecretName}
			if ref.SecretVersion != "" {
				parts = append(parts, ref.SecretVersion)
			}
			for i, part := range parts {
				parts[i] = snapshotBicepString(part)
			}
			fmt.Fprintf(&content, "param %s = az.getSecret(%s)\n", name, strings.Join(parts, ", "))
			continue
		}
		data, err := json.Marshal(param.Value)
		if err != nil {
			return "", fmt.Errorf("cannot serialize a parameter for local snapshot")
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			return "", fmt.Errorf("cannot read a serialized parameter for local snapshot")
		}
		fmt.Fprintf(&content, "param %s = ", name)
		if err := writeSnapshotValue(&content, value); err != nil {
			return "", err
		}
		content.WriteByte('\n')
	}
	return content.String(), nil
}

func writeSnapshotValue(content *strings.Builder, value any) error {
	switch value := value.(type) {
	case nil:
		content.WriteString("null")
	case bool:
		fmt.Fprint(content, value)
	case string:
		// The Bicep evaluator limits individual string values to 131,072
		// characters; fail safely if a value cannot be represented.
		if len(value) > 131072 && len([]rune(value)) > 131072 {
			return fmt.Errorf("a snapshot parameter string exceeds the Bicep expression limit")
		}
		content.WriteString(snapshotBicepString(value))
	case json.Number:
		fmt.Fprintf(content, "sys.json('%s')", value)
	case []any:
		content.WriteString("[\n")
		for _, elem := range value {
			if err := writeSnapshotValue(content, elem); err != nil {
				return err
			}
			content.WriteByte('\n')
		}
		content.WriteByte(']')
	case map[string]any:
		content.WriteString("{\n")
		for _, key := range slices.Sorted(maps.Keys(value)) {
			fmt.Fprintf(content, "%s: ", snapshotBicepString(key))
			if err := writeSnapshotValue(content, value[key]); err != nil {
				return err
			}
			content.WriteByte('\n')
		}
		content.WriteByte('}')
	default:
		return fmt.Errorf("cannot represent a serialized parameter in Bicep")
	}
	return nil
}

func snapshotBicepString(value string) string {
	escaped := strings.NewReplacer("\\", "\\\\", "'", "\\'", "${", "\\${", "\n", "\\n", "\r", "\\r", "\t", "\\t")
	return "'" + escaped.Replace(value) + "'"
}
