// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package analysis

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

	workingDir string
	targets    []resultTarget
	reportErr  error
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

func pathKey(path, workingDirectory string) string {
	absolute := filepath.Clean(path)
	if !filepath.IsAbs(absolute) {
		absolute = filepath.Join(workingDirectory, absolute)
	}
	if runtime.GOOS == "windows" {
		return strings.ToLower(absolute)
	}
	return absolute
}

func urlPathKey(path, workingDirectory string) string {
	return strings.ToLower(pathKey(path, workingDirectory))
}

// AliasesInput detects lexical and physical aliases of discovered local files.
func AliasesInput(path string, inputs []Input, workingDirectory string) bool {
	info, err := os.Stat(path)
	for _, input := range inputs {
		if input.Path != "" && (pathKey(path, workingDirectory) == pathKey(input.Path, workingDirectory) ||
			(err == nil && input.identity != nil && os.SameFile(info, input.identity))) {
			return true
		}
	}
	return false
}
