// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cli_test

import (
	"context"
	"encoding/json"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/azure/azure-dev/cli/azd/pkg/extensions"
	"github.com/stretchr/testify/require"
)

func Test_CLI_SpringExtension_BundleInstallsWithoutBaseTarget(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping CLI extension bundle install test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()

	installSpringExtensionFixture(t, ctx, tempDirWithDiagnostics(t))
}

func environmentWithout(environment []string, keys ...string) []string {
	result := make([]string, 0, len(environment))
	for _, entry := range environment {
		name, _, _ := strings.Cut(entry, "=")
		if slices.ContainsFunc(keys, func(key string) bool {
			return strings.EqualFold(name, key)
		}) {
			continue
		}
		result = append(result, entry)
	}
	return result
}

func installSpringExtensionFixture(t *testing.T, ctx context.Context, configDir string) {
	t.Helper()
	extensionSourceDir := filepath.Join(azdSourcePath(t), "extensions", "azure.springboot")
	extensionDir := tempDirWithDiagnostics(t)
	require.NoError(t, os.CopyFS(extensionDir, extensionSourceFS{os.DirFS(extensionSourceDir)}))
	bundlePath := filepath.Join(tempDirWithDiagnostics(t), "azure.springboot_0.1.0.zip")

	cli := newSpringCLI(t)
	cli.WorkingDirectory = extensionDir
	cli.Env = environmentWithout(cli.Env, "AZD_CONFIG_DIR")
	cli.Env = append(cli.Env, "AZD_CONFIG_DIR="+configDir)

	installExtensionDeveloperToolFastStub(t, ctx, configDir)

	_, err := cli.RunCommand(
		ctx,
		"x", "build",
		"--skip-install",
	)
	require.NoError(t, err)

	_, err = cli.RunCommand(
		ctx,
		"x", "pack",
		"--bundle",
		"--output", bundlePath,
	)
	require.NoError(t, err)
	require.FileExists(t, bundlePath)

	_, err = cli.RunCommand(ctx, "extension", "install", bundlePath)
	require.NoError(t, err)

	var config struct {
		Extension struct {
			Installed map[string]*struct {
				Source    string `json:"source"`
				Providers []struct {
					Name       string  `json:"name"`
					Type       string  `json:"type"`
					BaseTarget *string `json:"baseTarget"`
				} `json:"providers"`
			} `json:"installed"`
		} `json:"extension"`
	}

	configPath := filepath.Join(configDir, "config.json")
	// #nosec G304 G703 -- fixed config.json under the isolated azd test configuration directory.
	content, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(content, &config))
	installed, ok := config.Extension.Installed["azure.springboot"]
	require.True(t, ok, "bundle-installed extension missing from config")
	require.NotNil(t, installed)
	require.Equal(t, "bundle", installed.Source)
	require.Len(t, installed.Providers, 1)
	require.Equal(t, "springbootapp", installed.Providers[0].Name)
	require.Equal(t, "service-target", installed.Providers[0].Type)
	require.Nil(t, installed.Providers[0].BaseTarget)
}

func installExtensionDeveloperToolFastStub(t *testing.T, ctx context.Context, configDir string) {
	t.Helper()
	binaryName := "microsoft-azd-extensions"
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	relativePath := filepath.Join("extensions", "microsoft.azd.extensions", binaryName)
	absolutePath := filepath.Join(configDir, relativePath)
	// #nosec G703 -- fixed developer-tool path under the isolated test configuration directory.
	require.NoError(t, os.MkdirAll(filepath.Dir(absolutePath), 0o750))

	// #nosec G204 G702 -- fixed package and fresh test-owned output path, without shell interpolation.
	build := osexec.CommandContext(ctx, "go", "build", "-o", absolutePath, ".")
	build.Dir = filepath.Join(azdSourcePath(t), "extensions", "microsoft.azd.extensions")
	output, err := build.CombinedOutput()
	require.NoError(t, err, "building developer extension fast stub: %s", output)

	config := map[string]any{}
	configPath := filepath.Join(configDir, "config.json")
	// #nosec G304 G703 -- fixed config.json under the isolated test configuration directory.
	if content, err := os.ReadFile(configPath); err == nil {
		require.NoError(t, json.Unmarshal(content, &config))
	} else {
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	extensionSection, _ := config["extension"].(map[string]any)
	if extensionSection == nil {
		extensionSection = map[string]any{}
		config["extension"] = extensionSection
	}
	installed, _ := extensionSection["installed"].(map[string]any)
	if installed == nil {
		installed = map[string]any{}
		extensionSection["installed"] = installed
	}
	installed["microsoft.azd.extensions"] = &extensions.Extension{
		Id:          "microsoft.azd.extensions",
		Namespace:   "x",
		Version:     "0.14.0",
		Path:        relativePath,
		DisplayName: "azd extensions Developer Kit",
		Description: "Local functional-test developer tooling.",
		Usage:       "azd x <command> [options]",
		Capabilities: []extensions.CapabilityType{
			extensions.CustomCommandCapability,
			extensions.MetadataCapability,
		},
	}
	content, err := json.Marshal(config)
	require.NoError(t, err)
	// #nosec G703 -- fixed config.json under the isolated test configuration directory.
	require.NoError(t, os.WriteFile(configPath, content, 0o600))
}
