// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build linux

package e2elive

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	promptInitialInstructions = "You are a concise assistant. Remember facts the user tells you."
	promptUpdatedInstructions = "You are a concise assistant. Always remember and accurately repeat facts the user tells you."
	promptCodeWord            = "AURORA"
)

// TestPromptAgentLive exercises the prompt-agent lifecycle against live Azure:
// init (--kind prompt) -> provision (no ACR) -> deploy v1 -> update instructions
// & deploy v2 + show -> multi-turn invoke (conversation caching) -> invoke
// --new-session (conversation reset) -> down --force --purge (state + RG cleanup).
//
// Requirement source: GitHub issue #10943 (source test case 3097996).
// Opt-in gate: AZURE_AI_AGENTS_E2E_LIVE=1.
// Model override: E2E_MODEL (defaults to gpt-5.4-mini).
func TestPromptAgentLive(t *testing.T) {
	if os.Getenv(liveEnvVar) != "1" {
		t.Skipf("set %s=1 to run the live prompt-agent E2E test", liveEnvVar)
	}

	model := promptE2EModelFromEnv(os.Getenv("E2E_MODEL"))
	r := newRunner(t, "prompt")
	r.forceCreateProject = true
	r.model = model

	ctx, cancel := context.WithTimeout(t.Context(), runTimeout)
	defer cancel()

	// Step 1: Init prompt agent in an empty directory (new Foundry project + model).
	initTail, err := r.phasePromptInit(ctx)
	require.NoError(t, err, "prompt init failed")
	require.True(t, hasPromptPreviewNotice(initTail),
		"expected prompt-agent preview notice in init output\n--- tail ---\n%s", tail(initTail, 2000))

	projectDir := r.findProjectDir()
	require.NotEmpty(t, projectDir, "expected scaffolded project directory with azure.yaml")
	r.projectDir = projectDir

	manifestPath := filepath.Join(projectDir, "azure.yaml")
	//nolint:gosec // manifestPath is under the test-controlled projectDir.
	manifestBytes, err := os.ReadFile(manifestPath)
	require.NoError(t, err, "read scaffolded azure.yaml")

	manifest, err := parsePromptProjectManifest(manifestBytes)
	require.NoError(t, err, "validate scaffolded azure.yaml")
	require.Equal(t, "prompt", manifest.Kind, "expected kind: prompt in azure.yaml")
	require.Equal(t, model, manifest.Model, "expected selected model %q in azure.yaml", model)
	require.Equal(t, promptInitialInstructions, manifest.Instructions,
		"expected --instructions value written to azure.yaml")

	// Step 2: Provision isolated Foundry project + model deployment; verify no ACR created.
	require.NoError(t, r.phaseProvision(ctx), "provision failed")

	envVals := r.azdEnvValues(ctx)
	rg := envVals["AZURE_RESOURCE_GROUP"]
	sub := envVals["AZURE_SUBSCRIPTION_ID"]
	projectEndpoint := envVals["FOUNDRY_PROJECT_ENDPOINT"]
	require.NotEmpty(t, rg, "AZURE_RESOURCE_GROUP must be set after provision")
	require.NotEmpty(t, projectEndpoint, "FOUNDRY_PROJECT_ENDPOINT must be set after provision")

	acrCount, err := r.countResourceGroupACRs(ctx, rg, sub)
	require.NoError(t, err, "check ACR absence in resource group %q", rg)
	require.Zero(t, acrCount, "prompt-agent provision must not create an ACR in %q", rg)

	// Step 3: Deploy v1 without Docker/ZIP packaging and verify endpoint + active v1.
	deployV1Out, deployV1Code := r.runAzd(ctx, projectDir, deployTimeout, "deploy", "--no-prompt")
	require.Zero(t, deployV1Code, "azd deploy (v1) failed")
	require.False(t, deployOutputHasPackagingStep(deployV1Out),
		"prompt-agent deploy must not run Docker/ZIP packaging")

	envVals = r.azdEnvValues(ctx)
	endpointKey := promptEndpointEnvKey(manifest.AgentService)
	require.Equal(t, expectedPromptEndpoint(projectEndpoint), envVals[endpointKey],
		"%s must point to <FOUNDRY_PROJECT_ENDPOINT>/openai/v1/responses", endpointKey)

	showV1, err := r.promptShowJSON(ctx, manifest.AgentService)
	require.NoError(t, err, "azd ai agent show --output json (v1)")
	require.Equal(t, "prompt", showV1.Kind)
	require.Equal(t, "1", showV1.Version)
	require.Equal(t, "active", strings.ToLower(showV1.Status))

	// Step 4: Update instructions in azure.yaml, re-deploy v2, and verify `azd ai agent show`.
	updatedYAML, err := updatePromptAgentInstructions(
		manifestBytes, manifest.AgentService, promptUpdatedInstructions,
	)
	require.NoError(t, err, "update instructions in azure.yaml")
	//nolint:gosec // manifestPath is under the test-controlled projectDir.
	require.NoError(t, os.WriteFile(manifestPath, updatedYAML, 0o600), "write updated azure.yaml")

	deployV2Out, deployV2Code := r.runAzd(ctx, projectDir, deployTimeout, "deploy", "--no-prompt")
	require.Zero(t, deployV2Code, "azd deploy (v2) failed")
	require.False(t, deployOutputHasPackagingStep(deployV2Out),
		"prompt-agent v2 deploy must not run Docker/ZIP packaging")

	showV2, err := r.promptShowJSON(ctx, manifest.AgentService)
	require.NoError(t, err, "azd ai agent show --output json (v2)")
	require.Equal(t, "prompt", showV2.Kind)
	require.Equal(t, "2", showV2.Version)
	require.Equal(t, "active", strings.ToLower(showV2.Status))
	require.Equal(t, promptUpdatedInstructions, showV2.Instructions)

	showTableOut, showTableCode := r.runAzd(ctx, projectDir, monitorTimeout,
		"ai", "agent", "show", manifest.AgentService)
	require.Zero(t, showTableCode, "azd ai agent show (table) failed")
	require.NoError(t, promptShowTableMatches(showTableOut, "prompt", "2", "active"))

	// Step 5: Multi-turn invoke verifies Foundry conv_... caching and recall of AURORA.
	turn1Out, turn1Code := r.runAzd(ctx, projectDir, invokeTimeout,
		"ai", "agent", "invoke", manifest.AgentService,
		fmt.Sprintf("Remember the code word %s. Reply OK.", promptCodeWord))
	require.Zero(t, turn1Code, "turn 1 invoke failed")
	require.NotEmpty(t, strings.TrimSpace(agentResponseRegion(turn1Out)),
		"turn 1 invoke must stream a non-empty reply")

	turn1Convs, err := findPromptConversationIDs(r.configDir, r.agentName)
	require.NoError(t, err, "read persisted conversation state after turn 1")
	require.Len(t, turn1Convs, 1, "expected exactly one cached conversation ID after turn 1")
	conv1 := turn1Convs[0]
	require.True(t, strings.HasPrefix(conv1, "conv_"),
		"expected Foundry conv_... conversation ID, got %q", conv1)

	turn2Out, turn2Code := r.runAzd(ctx, projectDir, invokeTimeout,
		"ai", "agent", "invoke", manifest.AgentService,
		"What code word did I ask you to remember?")
	require.Zero(t, turn2Code, "turn 2 invoke failed")
	require.True(t, containsCodeWord(agentResponseRegion(turn2Out), promptCodeWord),
		"turn 2 response must recall %s, got:\n%s", promptCodeWord, agentResponseRegion(turn2Out))

	turn2Convs, err := findPromptConversationIDs(r.configDir, r.agentName)
	require.NoError(t, err, "read persisted conversation state after turn 2")
	require.Equal(t, []string{conv1}, turn2Convs,
		"turn 2 must reuse cached conversation ID %q", conv1)

	// Step 6: --new-session discards cached conversation and starts a fresh conv_...
	resetOut, resetCode := r.runAzd(ctx, projectDir, invokeTimeout,
		"ai", "agent", "invoke", manifest.AgentService, "--new-session",
		"What code word did I ask you to remember?")
	require.Zero(t, resetCode, "--new-session invoke failed")
	require.False(t, containsCodeWord(agentResponseRegion(resetOut), promptCodeWord),
		"--new-session response must not know %s, got:\n%s", promptCodeWord, agentResponseRegion(resetOut))

	resetConvs, err := findPromptConversationIDs(r.configDir, r.agentName)
	require.NoError(t, err, "read persisted conversation state after --new-session")
	require.Len(t, resetConvs, 1, "expected one cached conversation ID after --new-session")
	conv2 := resetConvs[0]
	require.True(t, strings.HasPrefix(conv2, "conv_"),
		"expected Foundry conv_... conversation ID after --new-session, got %q", conv2)
	require.NotEqual(t, conv1, conv2, "--new-session must create a new conversation ID")

	// Step 7: Down --force --purge deletes remote agent, clears local conversation state,
	// and tears down the isolated Azure resource group.
	_, downCode := r.runAzd(ctx, projectDir, teardownTimeout,
		"down", "--force", "--purge", "--no-prompt")
	require.Zero(t, downCode, "azd down --force --purge failed")

	postDownConvs, err := findPromptConversationIDs(r.configDir, r.agentName)
	require.NoError(t, err, "read persisted conversation state after down")
	require.Empty(t, postDownConvs, "predown must clear local conversation state")

	rgExistsArgs := []string{"group", "exists", "--name", rg}
	if sub != "" {
		rgExistsArgs = append(rgExistsArgs, "--subscription", sub)
	}
	rgOut, rgCode := r.runQuiet(ctx, projectDir, tagTimeout, "az", rgExistsArgs...)
	require.Zero(t, rgCode, "az group exists failed: %s", truncate(rgOut, 200))
	require.Equal(t, "false", strings.ToLower(strings.TrimSpace(rgOut)),
		"resource group %q must be deleted after azd down", rg)
}

// phasePromptInit drives `azd ai agent init --kind prompt ...` over a PTY and
// returns the captured raw output tail so the caller can assert the preview notice.
func (r *runner) phasePromptInit(ctx context.Context) (string, error) {
	c, err := newConsole(initCols, initRows)
	if err != nil {
		return "", err
	}
	defer c.close()
	r.c = c

	ictx, cancel := context.WithTimeout(ctx, initTimeout)
	defer cancel()

	args := []string{
		"ai", "agent", "init",
		"--kind", "prompt",
		"--agent-name", r.agentName,
		"--instructions", promptInitialInstructions,
	}
	//nolint:gosec // azd is a trusted fixed binary; args are test-controlled.
	cmd := exec.CommandContext(ictx, "azd", args...)
	cmd.Dir = r.testDir
	cmd.Env = r.env
	cmd.Stdin = c.tty()
	cmd.Stdout = c.tty()
	cmd.Stderr = c.tty()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start azd ai agent init --kind prompt: %w", err)
	}

	exited := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(exited)
	}()

	driveErr := r.driveInit(ictx, exited)
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		<-exited
	}

	rawTail := c.tailString()
	if driveErr != nil {
		return rawTail, driveErr
	}
	if code := exitCode(waitErr); code != 0 {
		return rawTail, fmt.Errorf("azd ai agent init --kind prompt exited %d\n--- tail ---\n%s",
			code, tail(rawTail, 2000))
	}
	return rawTail, nil
}

// countResourceGroupACRs returns the number of Container Registry resources in rg.
func (r *runner) countResourceGroupACRs(ctx context.Context, rg, sub string) (int, error) {
	args := []string{
		"resource", "list",
		"--resource-group", rg,
		"--resource-type", "Microsoft.ContainerRegistry/registries",
		"--output", "json",
	}
	if sub != "" {
		args = append(args, "--subscription", sub)
	}
	stdout, stderr, code := r.runCommandSplit(ctx, r.projectDir, tagTimeout, "az", args...)
	if code != 0 {
		return 0, fmt.Errorf("az resource list failed (exit %d): %s", code, truncate(stderr, 300))
	}
	return parseAzureResourceCount(stdout)
}

// promptShowJSON runs `azd ai agent show <service> --output json` and parses stdout.
func (r *runner) promptShowJSON(ctx context.Context, serviceName string) (*promptShowSummary, error) {
	stdout, stderr, code := r.runCommandSplit(ctx, r.projectDir, monitorTimeout,
		"azd", "ai", "agent", "show", serviceName, "--output", "json")
	if code != 0 {
		return nil, fmt.Errorf("azd ai agent show --output json failed (exit %d): %s",
			code, truncate(stderr+stdout, 400))
	}
	return parsePromptShowJSON(stdout)
}

// runCommandSplit runs a command with separated stdout and stderr so structured
// JSON parsers are not corrupted by stderr diagnostics.
func (r *runner) runCommandSplit(
	ctx context.Context, dir string, timeout time.Duration, name string, args ...string,
) (string, string, int) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	//nolint:gosec // name and args are fixed, test-controlled values.
	cmd := exec.CommandContext(cctx, name, args...)
	cmd.Dir = dir
	cmd.Env = r.env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), exitCode(err)
}
