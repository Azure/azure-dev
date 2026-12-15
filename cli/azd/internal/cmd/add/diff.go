// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package add

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/braydonk/yaml"
	"github.com/pmezard/go-difflib/difflib"

	"github.com/azure/azure-dev/cli/azd/pkg/output"
	"github.com/azure/azure-dev/cli/azd/pkg/project"
)

// DiffBlocks previews resources added or updated between old and new. It omits removed resources.
func DiffBlocks(old map[string]*project.ResourceConfig, new map[string]*project.ResourceConfig) (string, error) {
	var preview strings.Builder
	for _, key := range slices.Sorted(maps.Keys(new)) {
		newContent, err := yaml.Marshal(new[key])
		if err != nil {
			return "", fmt.Errorf("marshaling new %s: %w", key, err)
		}

		oldResource, exists := old[key]
		if !exists {
			startDiffBlock(&preview)
			preview.WriteString(output.WithSuccessFormat("+  %s:\n", key))
			writeDiffLines(&preview, "+", yamlLines(newContent))
			continue
		}

		oldContent, err := yaml.Marshal(oldResource)
		if err != nil {
			return "", fmt.Errorf("marshaling old %s: %w", key, err)
		}
		if bytes.Equal(oldContent, newContent) {
			continue
		}

		startDiffBlock(&preview)
		fmt.Fprintf(&preview, "   %s:\n", key)
		oldLines, newLines := yamlLines(oldContent), yamlLines(newContent)
		for _, change := range difflib.NewMatcher(oldLines, newLines).GetOpCodes() {
			switch change.Tag {
			case 'e':
				writeDiffLines(&preview, " ", oldLines[change.I1:change.I2])
			case 'd':
				writeDiffLines(&preview, "-", oldLines[change.I1:change.I2])
			case 'i':
				writeDiffLines(&preview, "+", newLines[change.J1:change.J2])
			case 'r':
				writeDiffLines(&preview, "-", oldLines[change.I1:change.I2])
				writeDiffLines(&preview, "+", newLines[change.J1:change.J2])
			}
		}
	}

	return preview.String(), nil
}

func startDiffBlock(preview *strings.Builder) {
	if preview.Len() > 0 {
		preview.WriteByte('\n')
	}
}

func yamlLines(contents []byte) []string {
	return strings.Split(strings.TrimSuffix(string(contents), "\n"), "\n")
}

func writeDiffLines(preview *strings.Builder, prefix string, lines []string) {
	for _, line := range lines {
		if line == "" {
			continue
		}
		switch prefix {
		case "+":
			preview.WriteString(output.WithSuccessFormat("+      %s\n", line))
		case "-":
			preview.WriteString(output.WithErrorFormat("-      %s\n", line))
		default:
			fmt.Fprintf(preview, "       %s\n", line)
		}
	}
}
