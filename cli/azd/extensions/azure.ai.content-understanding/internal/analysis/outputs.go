// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Defines analysis output plans and dry-run records and checks whether destinations alias input files.

package analysis

import (
	"os"
	"runtime"
	"strings"

	"azure.ai.content-understanding/internal/localio"
)

type OutputOptions struct {
	File, Directory, Report, Existing string
	LLMInput                          bool
}

type Output struct {
	Input Input
	Path  *string
}

type Plan struct {
	Outputs  []Output
	Existing string
	Report   string
	LLMInput bool

	index     urlIndex
	targets   []resultTarget
	reportErr error
}

type DryRunOutput struct {
	Input          string  `json:"input"`
	Output         *string `json:"output"`
	ResultJSONPath *string `json:"result_json_path"`
	Status         string  `json:"status,omitempty"`
	Exists         bool    `json:"exists"`
	Skipped        bool    `json:"skipped"`
	Reason         string  `json:"reason,omitempty"`
	Error          string  `json:"error,omitempty"`
}

type DryRun struct {
	DryRun   bool           `json:"dryRun"`
	Analyzer string         `json:"analyzerId"`
	Outputs  []DryRunOutput `json:"outputs"`
}

// pathKey preserves the existing index key for an already absolute path.
func pathKey(absolute string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(absolute)
	}
	return absolute
}

// AliasesInput detects lexical and physical aliases of discovered local files.
// An unresolved destination is treated as unsafe.
func AliasesInput(path string, inputs []Input) bool {
	resolved, err := localio.ResolveDestination(path)
	return err != nil || aliasesInput(resolved, inputs)
}

func aliasesInput(path string, inputs []Input) bool {
	info, err := os.Stat(path)
	for _, input := range inputs {
		if input.Path != "" && (pathKey(path) == pathKey(input.Path) ||
			(err == nil && input.identity != nil && os.SameFile(info, input.identity))) {
			return true
		}
	}
	return false
}
