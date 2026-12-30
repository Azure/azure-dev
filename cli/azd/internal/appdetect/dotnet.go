// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package appdetect

import (
	"context"
	"fmt"
	"io/fs"
	"log"
	"path/filepath"
	"strings"

	"github.com/azure/azure-dev/cli/azd/pkg/tools/dotnet"
)

type dotNetDetector struct {
	dotnetCli *dotnet.Cli
}

func (dd *dotNetDetector) Language() Language {
	return DotNet
}

func (dd *dotNetDetector) DetectProject(ctx context.Context, path string, entries []fs.DirEntry) (*Project, error) {
	var hasProjectFile bool
	var hasStartupFile bool
	var projFileName string
	var startUpFileName string

	for _, entry := range entries {
		name := entry.Name()
		ext := filepath.Ext(name)

		// This detection logic doesn't work if Program.cs has been renamed, or moved into a different directory.
		// A true detection of an "Application" is much harder since ASP .NET applications are just libraries
		// that are ran with "dotnet run".
		switch strings.ToLower(name) {
		case "program.cs", "program.fs", "program.vb":
			hasStartupFile = true
			startUpFileName = name
		}

		switch ext {
		case ".csproj", ".fsproj", ".vbproj":
			hasProjectFile = true
			projFileName = name
		}
	}

	if hasProjectFile && hasStartupFile {
		projectPath := filepath.Join(path, projFileName)
		if reason, err := dd.unsupportedReason(ctx, projectPath); err != nil {
			log.Printf("error checking if %s can be hosted: %v", projectPath, err)
		} else if reason != "" {
			log.Printf("skipping %s: %s", projectPath, reason)
			return nil, fmt.Errorf("%s cannot be hosted: %s: %w", projectPath, reason, filepath.SkipDir)
		}

		return &Project{
			Language:      DotNet,
			Path:          path,
			DetectionRule: "Inferred by presence of: " + fmt.Sprintf("%s, %s", projFileName, startUpFileName),
		}, nil
	}

	return nil, nil
}

// unsupportedReason returns why azd does not support the project as a hosted application, or an empty string if it does.
func (dd *dotNetDetector) unsupportedReason(ctx context.Context, projectPath string) (string, error) {
	properties, err := dd.dotnetCli.GetMsBuildProperties(
		ctx, projectPath, "RuntimeIdentifier", "UseWPF", "UseWindowsForms")
	if err != nil {
		return "", err
	}

	switch {
	case properties["RuntimeIdentifier"] == "browser-wasm":
		return "it is a browser-wasm project", nil
	case strings.EqualFold(properties["UseWPF"], "true"), strings.EqualFold(properties["UseWindowsForms"], "true"):
		return "it needs the Windows desktop runtime", nil
	}

	return "", nil
}
