// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"azure.ai.content-understanding/internal/testutil"

	"github.com/stretchr/testify/require"
)

func TestInstalledHostOffline(t *testing.T) {
	host := os.Getenv("CU_SMOKE_HOST")
	if host == "" {
		t.Skip("Run through ci-smoke.ps1 with a released azd host and built extension")
	}
	artifact := os.Getenv("CU_SMOKE_EXTENSION")
	require.NotEmpty(t, artifact)
	binary, err := filepath.Abs(artifact)
	require.NoError(t, err)
	version := os.Getenv("CU_SMOKE_VERSION")
	require.NotEmpty(t, version)
	body, err := os.ReadFile(binary) // #nosec G304 G703 -- Explicit CI build artifact, not command input.
	require.NoError(t, err)
	digest := sha256.Sum256(body)
	t.Logf("host=%s platform=%s/%s extension=%s sha256=%x", host, runtime.GOOS, runtime.GOARCH, version, digest)

	work := filepath.Join(testutil.TempDir(t), "host smoke 空白")
	require.NoError(t, os.Mkdir(work, 0o700))
	// azd 1.37.0 cannot quote both an installed executable path and a schema argument containing spaces on Windows.
	configDirectory := filepath.Join(testutil.TempDir(t), "config")
	coverage := filepath.Join(work, "coverage")
	require.NoError(t, os.Mkdir(coverage, 0o700))
	environment := []string{}
	for _, value := range os.Environ() {
		key, _, _ := strings.Cut(value, "=")
		key = strings.ToUpper(key)
		if strings.HasPrefix(key, "AZURE_") || strings.HasPrefix(key, "AZD_") ||
			strings.HasPrefix(key, "CU_") || strings.HasPrefix(key, "ARM_") ||
			key == "HOME" || key == "USERPROFILE" || key == "HTTP_PROXY" ||
			key == "HTTPS_PROXY" || key == "ALL_PROXY" || key == "NO_PROXY" || key == "NO_COLOR" {
			continue
		}
		environment = append(environment, value)
	}
	environment = append(environment,
		"HOME="+work, "USERPROFILE="+work, "AZD_CONFIG_DIR="+configDirectory,
		"AZURE_CONFIG_DIR="+filepath.Join(work, "azure"), "AZURE_DEV_COLLECT_TELEMETRY=no",
		"AZD_SKIP_UPDATE_CHECK=true", "NO_COLOR=1",
		"GOCOVERDIR="+coverage,
		"HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1",
		"ALL_PROXY=http://127.0.0.1:1", "NO_PROXY=localhost,127.0.0.1,::1")
	run := func(success bool, args ...string) []byte {
		t.Helper()
		// Cleanup runs after the test context is canceled; every host call still has a bounded lifetime.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
		defer cancel()
		// #nosec G204 G702 -- CI supplies the checksum-verified host executable.
		command := exec.CommandContext(ctx, host, append(args, "--no-prompt")...)
		command.Dir = work
		command.Env = environment
		output, err := command.CombinedOutput()
		t.Logf("azd %s", strings.Join(args, " "))
		require.NoError(t, ctx.Err(), string(output))
		if success {
			require.NoError(t, err, string(output))
		} else {
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, string(output))
			require.NotZero(t, exit.ExitCode())
		}
		return output
	}
	require.Contains(t, string(run(true, "version")), "1.37.0")
	registry := map[string]any{
		"schemaVersion": "1.0",
		"extensions": []any{map[string]any{
			"id": extensionID, "namespace": "ai.cu", "displayName": "CU smoke",
			"description": "Offline installed-host smoke",
			"versions": []any{map[string]any{
				"version": version, "requiredAzdVersion": ">=1.37.0",
				"capabilities": []string{"custom-commands", "metadata"},
				"usage":        "azd ai cu <command>",
				"examples": []any{map[string]string{
					"name": "help", "description": "Show help", "usage": "azd ai cu --help",
				}},
				"artifacts": map[string]any{
					runtime.GOOS + "/" + runtime.GOARCH: map[string]any{
						"url": binary, "entryPoint": filepath.Base(binary),
						"checksum": map[string]string{"algorithm": "sha256", "value": hex.EncodeToString(digest[:])},
					},
				},
			}},
		}},
	}
	data, err := json.Marshal(registry)
	require.NoError(t, err)
	path := filepath.Join(work, "registry.json")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	run(true, "extension", "source", "add", "--name", "cu-smoke", "--type", "file", "--location", path)
	t.Cleanup(func() {
		run(true, "extension", "source", "remove", "cu-smoke")
	})
	run(true, "extension", "install", extensionID, "--source", "cu-smoke", "--version", version)
	uninstalled := false
	t.Cleanup(func() {
		if !uninstalled {
			run(true, "extension", "uninstall", extensionID)
		}
	})
	require.Contains(t, string(run(true, "extension", "list", "--installed", "-o", "json")), extensionID)
	require.Contains(t, string(run(true, "ai", "cu", "--help")), "analyzer")
	require.Contains(t, string(run(true, "ai", "cu", "infra", "generate", "--help")), "human-readable")
	for _, args := range [][]string{{"ai", "cu", "env-var"}, {"ai", "cu", "env-var", "--help"}} {
		help := string(run(true, args...))
		require.Contains(t, help, "Supported environment variables")
		for _, variable := range environmentVariables {
			require.Contains(t, help, variable.Name)
			require.Contains(t, help, "Default: "+variable.Default)
		}
	}
	environment = append(environment, "CU_API_KEY=private-smoke-key")
	listed := string(run(true, "ai", "cu", "env-var", "list", "-o", "json"))
	require.Contains(t, listed, `"name": "CU_API_KEY"`)
	require.Contains(t, listed, `"value": "********"`)
	require.NotContains(t, listed, "private-smoke-key")
	keyFailure := string(run(false, "ai", "cu", "doctor",
		"--endpoint", "https://resource.services.ai.azure.com", "-o", "json"))
	require.Contains(t, keyFailure, "The CU service request could not be completed.",
		"a signed-out host must reach the blocked HTTP transport instead of requiring Entra authentication")
	require.NotContains(t, keyFailure, "private-smoke-key")
	environment = environment[:len(environment)-1]
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{"invalid region", []string{"--location", "invalid"}, "CU-supported"},
		{"empty environment", []string{"--environment", ""}, "--environment cannot be empty"},
		{"empty models", []string{"--models", ""}, "--models cannot be empty"},
		{"empty endpoint", []string{"--foundry-endpoint", ""}, "--foundry-endpoint cannot be empty"},
		{"conflicting prefix", []string{"--foundry-endpoint", "foundry", "--foundry-prefix", ""},
			"Remove --foundry-endpoint or --foundry-prefix"},
		{"conflicting roles", []string{"--assign-roles=false", "--no-assign-roles=false"},
			"Use --assign-roles or --no-assign-roles"},
	} {
		target := filepath.Join(work, "not-generated", test.name)
		args := append([]string{"ai", "cu", "infra", "generate", "--output-dir", target}, test.args...)
		require.Contains(t, string(run(false, args...)), test.want, test.name)
		require.NoDirExists(t, target, test.name)
	}
	var actual map[string]string
	require.NoError(t, json.Unmarshal(run(true, "ai", "cu", "version", "-o", "json"), &actual))
	require.Equal(t, map[string]string{"name": extensionID, "version": version}, actual)

	run(true, "ai", "cu", "config", "set", "CU_ENDPOINT", "https://resource.services.ai.azure.com")
	var userDefaults map[string]string
	require.NoError(t, json.Unmarshal(run(true, "config", "get",
		"extensions.ai-content-understanding"), &userDefaults))
	require.Equal(t, map[string]string{"CU_ENDPOINT": "https://resource.services.ai.azure.com"}, userDefaults)
	run(true, "config", "set", "extensions.ai-content-understanding.CU_API_VERSION", "2027-01-01-preview")
	require.NoError(t, json.Unmarshal(run(true, "ai", "cu", "config", "list", "-o", "json"), &userDefaults))
	require.Equal(t, map[string]string{
		"CU_ENDPOINT": "https://resource.services.ai.azure.com", "CU_API_VERSION": "2027-01-01-preview",
	}, userDefaults)
	for _, flag := range []string{"--endpoint", "--api-version"} {
		output := run(false, "ai", "cu", "analyzer", "list", flag, "")
		require.Contains(t, string(output), "must not be empty")
	}
	var unchanged map[string]string
	require.NoError(t, json.Unmarshal(run(true, "ai", "cu", "config", "list", "-o", "json"), &unchanged))
	require.Equal(t, userDefaults, unchanged)
	run(true, "ai", "cu", "config", "unset", "CU_ENDPOINT")
	run(false, "ai", "cu", "config", "get", "CU_ENDPOINT")

	analyzeHelp := string(run(true, "ai", "cu", "analyze", "--help"))
	for _, option := range []string{"--reuse", "reuse-only", "--force", "--no-result-json", "CU_ON_EXISTS"} {
		require.Contains(t, analyzeHelp, option)
	}
	const inputName = "analysis.pdf"
	require.NoError(t, os.WriteFile(filepath.Join(work, inputName), []byte("synthetic smoke input"), 0o600))
	// Match savedEnvelope's API version instead of the 2027 user default set above.
	analysisArgs := []string{"ai", "cu", "analyze", inputName, "-a", "prebuilt-image",
		"--endpoint", "https://resource.services.ai.azure.com", "--api-version", "2025-11-01", "-o", "json"}
	require.Contains(t, string(run(true, append(analysisArgs, "--dry-run")...)), `"status": "analyzed"`)
	strictMiss := run(false, append(analysisArgs, "--on-existing", "reuse-only")...)
	require.Contains(t, string(strictMiss), "no saved result JSON")
	require.NoError(t, os.WriteFile(filepath.Join(work, "blocked"), []byte("not a directory"), 0o600))
	badReport := filepath.Join("blocked", "report.json")
	blockedArgs := append(analysisArgs, "--report-file", badReport)
	normalFailure := string(run(false, blockedArgs...))
	require.Contains(t, normalFailure, "Cannot save the analysis report")
	require.Contains(t, normalFailure, "output parent must be a directory")
	require.NotContains(t, normalFailure, `"status": "analyzed"`)
	previewFailure := string(run(false, append(blockedArgs, "--dry-run")...))
	require.Contains(t, previewFailure, "Cannot save the analysis report")
	require.Contains(t, previewFailure, "report.json")
	require.Contains(t, previewFailure, `"status": "analyzed"`)
	require.NoFileExists(t, filepath.Join(work, badReport))
	resultPath := filepath.Join(work, inputName+".result.json")
	require.NoFileExists(t, resultPath)
	require.NoError(t, os.WriteFile(resultPath, []byte(savedEnvelope), 0o600))
	skipped := string(run(true, analysisArgs...))
	require.Contains(t, skipped, "SKIPPED: result JSON already exists")
	require.NotContains(t, skipped, `"status"`)
	reused := string(run(true, append(analysisArgs, "-u")...))
	require.Contains(t, reused, "Reused saved result")
	require.NotContains(t, reused, `"markdown": "Picture"`)

	schema := filepath.Join(work, "schema with spaces.json")
	definition := `{"baseAnalyzerId":"prebuilt-document","models":{"completion":"gpt-4.1"},` +
		`"fieldSchema":{"fields":{"Total":{"type":"number","method":"extract","description":"Synthetic total."}}}}`
	require.NoError(t, os.WriteFile(schema, []byte(definition), 0o600))
	var result struct {
		OK     bool `json:"ok"`
		Strict bool `json:"strict"`
	}
	output := run(true, "ai", "cu", "analyzer", "validate", "--schema", schema, "--strict", "--spec", "-o", "json")
	require.NoError(t, json.Unmarshal(output, &result))
	require.True(t, result.OK)
	require.True(t, result.Strict)
	invalidDefinition := "{\n  \"baseAnalyzerId\":\"prebuilt-document\",\n" +
		"  \"fieldSchema\":{\"fields\":{\"private-field\":{\n    \"type\":\"currency\"\n  }}}\n}"
	require.NoError(t, os.WriteFile(schema, []byte(invalidDefinition), 0o600))
	diagnostic := string(run(false, "ai", "cu", "analyzer", "validate", "--schema", schema, "--spec"))
	require.Contains(t, diagnostic, "Line 4, column 5")
	require.NotContains(t, diagnostic, "private-field")
	require.NotContains(t, diagnostic, "currency")
	require.NoError(t, os.WriteFile(schema, []byte("{invalid"), 0o600))
	require.Contains(t, string(run(false, "ai", "cu", "analyzer", "validate", "--schema", schema)), "ERROR")
	run(true, "extension", "uninstall", extensionID)
	uninstalled = true
	// azd 1.37.0 emits consoleMessage events, not [], when nothing is installed.
	require.Contains(t, string(run(true, "extension", "list", "--installed", "-o", "json")), "No extensions installed")
}
