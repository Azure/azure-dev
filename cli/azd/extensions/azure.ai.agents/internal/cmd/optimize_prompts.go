// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// optimize_prompts.go contains interactive resolution functions for the
// optimize command: system prompt, skill directory, config confirmation,
// and target model selection.

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/pkg/agents/optconfig"
	"azureaiagent/internal/pkg/agents/optimize_api"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/fatih/color"
)

// resolveOptimizeSystemPrompt resolves the agent's system prompt:
//
//  1. Saved baseline: instruction from metadata.yaml (already resolved).
//  2. Resolved instruction: inline text or a file reference.
//  3. Interactive prompt: ask the user to provide inline text or a file path.
//
// Relative file paths are resolved against agentProject.
func resolveOptimizeSystemPrompt(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	cfg *OptimizeConfig,
	agentProject string,
	hasProject bool,
	noPrompt bool,
) error {
	// Resolve relative instruction file paths against the agent project directory.
	if cfg.Agent.Instruction.File != "" && hasProject && !filepath.IsAbs(cfg.Agent.Instruction.File) {
		cfg.Agent.Instruction.File = filepath.Join(agentProject, cfg.Agent.Instruction.File)
	}

	// Step 1: Config explicitly declares a file reference — validate it's readable.
	if cfg.Agent.Instruction.File != "" {
		if _, err := os.Stat(cfg.Agent.Instruction.File); err != nil {
			return fmt.Errorf("instruction file %q from config is not accessible: %w",
				cfg.Agent.Instruction.File, err)
		}
		return nil
	}

	// Step 1b: Config already has inline instruction — nothing to do.
	if cfg.Agent.Instruction.Value != "" {
		return nil
	}

	// Step 2: Interactive prompt — ask user to provide inline text or a file path.
	if noPrompt {
		return fmt.Errorf("instruction is required for optimization.\n\n" +
			"Provide it via one of:\n" +
			"  1. Set optimization_configuration.baseline_agent_configuration.system_prompt " +
			"in your --config file\n" +
			"  2. Save baseline instructions in .agent_configs/baseline/metadata.yaml\n" +
			"  3. Run without --no-prompt to enter it interactively")
	}

	if azdClient == nil {
		return fmt.Errorf("instruction is required but could not open interactive prompt")
	}

	inputChoices := []*azdext.SelectChoice{
		{Label: "Type inline", Value: "inline"},
		{Label: "Load from file", Value: "file"},
	}
	defaultIdx := int32(0)
	selResp, selErr := azdClient.Prompt().Select(ctx, &azdext.SelectRequest{
		Options: &azdext.SelectOptions{
			Message: "No instruction found in config or baseline. " +
				"How would you like to provide it?",
			Choices:       inputChoices,
			SelectedIndex: &defaultIdx,
		},
	})
	if selErr != nil {
		return fmt.Errorf("prompting for instruction input method: %w", selErr)
	}

	if inputChoices[int(*selResp.Value)].Value == "file" {
		pathResp, pathErr := azdClient.Prompt().Prompt(ctx, &azdext.PromptRequest{
			Options: &azdext.PromptOptions{
				Message:        "Path to instruction file",
				IgnoreHintKeys: true,
			},
		})
		if pathErr != nil {
			return fmt.Errorf("prompting for instruction file path: %w", pathErr)
		}
		filePath := strings.TrimSpace(pathResp.Value)
		// Resolve relative paths against the agent project directory.
		if !filepath.IsAbs(filePath) && hasProject {
			filePath = filepath.Join(agentProject, filePath)
		}
		if _, err := os.Stat(filePath); err != nil {
			return fmt.Errorf("instruction file %q is not accessible: %w", filePath, err)
		}
		cfg.Agent.Instruction.File = filePath
	} else {
		resp, promptErr := azdClient.Prompt().Prompt(ctx, &azdext.PromptRequest{
			Options: &azdext.PromptOptions{
				Message:        "Enter the agent's instruction",
				IgnoreHintKeys: true,
			},
		})
		if promptErr != nil {
			return fmt.Errorf("prompting for instruction: %w", promptErr)
		}
		cfg.Agent.Instruction.Value = strings.TrimSpace(resp.Value)
	}

	return nil
}

// resolveOptimizeSkillDir resolves the agent's skill directory:
//  1. Saved baseline: skill_dir from metadata.yaml (already resolved).
//  2. Auto-detect: look for a "skills/" folder in the agent project — confirm with user.
//  3. Interactive prompt: ask the user to provide a path or skip.
func resolveOptimizeSkillDir(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	cfg *OptimizeConfig,
	agentProject string,
	noPrompt bool,
) error {
	// Step 1: Auto-detect common skill directory names.
	var detectedDir string
	for _, candidate := range []string{"skills", "skill"} {
		dir := filepath.Join(agentProject, candidate)
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			detectedDir = dir
			break
		}
	}

	if noPrompt {
		// In no-prompt mode, use whatever was detected (may be empty).
		cfg.SkillDir = detectedDir
		return nil
	}

	if azdClient == nil {
		cfg.SkillDir = detectedDir
		return nil
	}

	if detectedDir != "" {
		// Found a skill directory — ask user to confirm or provide a different one.
		choices := []*azdext.SelectChoice{
			{Label: fmt.Sprintf("Use detected: %s", detectedDir), Value: "use"},
			{Label: "Provide a different path", Value: "other"},
			{Label: "Skip (no skills)", Value: "skip"},
		}
		defaultIdx := int32(0)
		selResp, selErr := azdClient.Prompt().Select(ctx, &azdext.SelectRequest{
			Options: &azdext.SelectOptions{
				Message:       fmt.Sprintf("Found skills directory: %s", detectedDir),
				Choices:       choices,
				SelectedIndex: &defaultIdx,
			},
		})
		if selErr != nil {
			cfg.SkillDir = detectedDir
			return nil
		}

		switch choices[int(*selResp.Value)].Value {
		case "use":
			cfg.SkillDir = detectedDir
			return nil
		case "skip":
			return nil
		case "other":
			// Fall through to path prompt below.
		}
	} else {
		// No skill directory found — ask if they want to provide one.
		resp, promptErr := azdClient.Prompt().Confirm(ctx, &azdext.ConfirmRequest{
			Options: &azdext.ConfirmOptions{
				Message:      "No skills directory found. Would you like to provide one?",
				DefaultValue: new(bool), // default false
			},
		})
		if promptErr != nil || !resp.GetValue() {
			return nil // skip skills
		}
	}

	// Prompt for a custom path.
	pathResp, pathErr := azdClient.Prompt().Prompt(ctx, &azdext.PromptRequest{
		Options: &azdext.PromptOptions{
			Message:        "Path to skills directory",
			IgnoreHintKeys: true,
		},
	})
	if pathErr != nil {
		return fmt.Errorf("prompting for skills directory: %w", pathErr)
	}

	dir := strings.TrimSpace(pathResp.Value)
	if dir == "" {
		return nil
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(agentProject, dir)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return fmt.Errorf("skills directory %q is not accessible or not a directory", dir)
	}

	cfg.SkillDir = dir
	return nil
}

// promptOptimizeConfigConfirmation shows the resolved values from the baseline
// config and lets the user confirm or override instruction file, skills
// directory, and tools file.
func promptOptimizeConfigConfirmation(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	cfg *OptimizeConfig,
	agentProject string,
) error {
	if azdClient == nil {
		return nil // non-fatal — skip confirmation prompts
	}
	prompt := azdClient.Prompt()

	// Instruction file.
	instrDefault := relativeDisplay(cfg.Agent.Instruction.File, agentProject)
	resp, err := prompt.Prompt(ctx, &azdext.PromptRequest{
		Options: &azdext.PromptOptions{
			Message:        "Instruction file",
			DefaultValue:   instrDefault,
			IgnoreHintKeys: true,
		},
	})
	if err != nil {
		return fmt.Errorf("prompting for instruction file: %w", err)
	}
	if value := strings.TrimSpace(resp.Value); value != "" {
		if !filepath.IsAbs(value) && agentProject != "" {
			value = filepath.Join(agentProject, value)
		}
		if _, err := os.Stat(value); err != nil {
			return fmt.Errorf("instruction file %q is not accessible: %w", value, err)
		}
		cfg.Agent.Instruction.File = value
		cfg.Agent.Instruction.Value = ""
	}

	// Skills directory.
	skillDefault := relativeDisplay(cfg.SkillDir, agentProject)
	resp, err = prompt.Prompt(ctx, &azdext.PromptRequest{
		Options: &azdext.PromptOptions{
			Message:        "Skills directory (enter to skip)",
			DefaultValue:   skillDefault,
			IgnoreHintKeys: true,
		},
	})
	if err != nil {
		return fmt.Errorf("prompting for skills directory: %w", err)
	}
	if value := strings.TrimSpace(resp.Value); value != "" {
		if !filepath.IsAbs(value) && agentProject != "" {
			value = filepath.Join(agentProject, value)
		}
		cfg.SkillDir = value
	} else {
		cfg.SkillDir = ""
	}

	// Tools file.
	toolsDefault := relativeDisplay(cfg.ToolsFile, agentProject)
	resp, err = prompt.Prompt(ctx, &azdext.PromptRequest{
		Options: &azdext.PromptOptions{
			Message:        "Tools file (enter to skip)",
			DefaultValue:   toolsDefault,
			IgnoreHintKeys: true,
		},
	})
	if err != nil {
		return fmt.Errorf("prompting for tools file: %w", err)
	}
	if value := strings.TrimSpace(resp.Value); value != "" {
		if !filepath.IsAbs(value) && agentProject != "" {
			value = filepath.Join(agentProject, value)
		}
		cfg.ToolsFile = value
	} else {
		cfg.ToolsFile = ""
	}

	return nil
}

// resolveOptimizeEvalModel prompts the user to select an evaluation model
// when --eval-model was not provided. In --no-prompt mode, returns an error.
func resolveOptimizeEvalModel(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	cfg *OptimizeConfig,
	noPrompt bool,
	envName string,
) error {
	if noPrompt {
		return fmt.Errorf("eval_model is required: use --eval-model <model> to specify the evaluation model")
	}

	if azdClient == nil {
		return fmt.Errorf("eval_model is required but cannot prompt")
	}

	deployedModel := getDeployedModelFromEnv(ctx, azdClient, envName)

	selected, err := promptModelSelection(ctx, azdClient, "Select the model for evaluation", deployedModel, envName)
	if err != nil {
		return err
	}

	cfg.Options.EvalModel = selected
	return nil
}

// resolveOptimizeDataset prompts the user to provide a dataset when none was
// specified via config or --dataset flag. In --no-prompt mode, returns an error.
func resolveOptimizeDataset(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	cfg *OptimizeConfig,
	agentProject string,
	noPrompt bool,
) error {
	if noPrompt {
		return fmt.Errorf(
			"a dataset is required: use --dataset <file-or-name:version>, or provide a dataset " +
				"in your evaluation configuration, or run 'azd ai eval generate' to generate one")
	}

	if azdClient == nil {
		return fmt.Errorf("dataset is required but cannot prompt")
	}

	file, ref, err := promptDatasetSelection(ctx, azdClient, agentProject)
	if err != nil {
		return err
	}
	cfg.DatasetFile = file
	cfg.Dataset = ref
	return nil
}

// hasModelConfig reports whether OptimizationConfig contains a
// "model_search_space" entry.
func hasModelConfig(oc optconfig.OptimizationConfig) bool {
	if oc == nil {
		return false
	}
	_, ok := oc["model_search_space"]
	return ok
}

// promptOptimizeGoal asks whether to improve quality or reduce cost. Improve quality returns an
// empty goal so the service default applies.
func promptOptimizeGoal(ctx context.Context, azdClient *azdext.AzdClient) (string, error) {
	if azdClient == nil {
		return "", nil
	}
	choices := []*azdext.SelectChoice{
		{Label: "Improve quality", Value: ""},
		{Label: "Reduce cost (search cheaper models that preserve quality)", Value: optimize_api.GoalReduceCost},
	}
	defaultIndex := int32(0)
	resp, err := azdClient.Prompt().Select(ctx, &azdext.SelectRequest{
		Options: &azdext.SelectOptions{
			Message:       "Select an optimization goal",
			Choices:       choices,
			SelectedIndex: &defaultIndex,
		},
	})
	if err != nil {
		return "", exterrors.FromPrompt(err, "failed to select an optimization goal")
	}
	if resp.Value == nil {
		return "", nil
	}
	return choices[int(*resp.Value)].Value, nil
}

// resolveOptimizeTargetModels prompts the user to select model candidates
// for optimization. Fetches actual deployments from the
// Foundry project, excludes currentModel, and allows multi-select. When required (reduce_cost),
// the opt-in question is skipped and at least one model must be selected. discoverable is false when
// the azd environment's deployments do not belong to the project the job targets.
func resolveOptimizeTargetModels(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	cfg *OptimizeConfig,
	envName string,
	currentModel string,
	required bool,
	discoverable bool,
) error {
	if azdClient == nil {
		if required {
			return exterrors.Validation(exterrors.CodeInvalidParameter,
				"goal reduce_cost requires target models but cannot prompt",
				"pass --target-model <deployment> (repeatable)")
		}
		return nil
	}
	if !discoverable {
		if required {
			return exterrors.Validation(exterrors.CodeInvalidParameter,
				"goal reduce_cost requires target models, but model deployments cannot be listed for "+
					"the project set by --project-endpoint",
				"pass --target-model <deployment> (repeatable)")
		}
		return nil
	}

	if !required {
		resp, promptErr := azdClient.Prompt().Confirm(ctx, &azdext.ConfirmRequest{
			Options: &azdext.ConfirmOptions{
				Message:      "Would you like to specify target models for optimization?",
				DefaultValue: new(bool), // default false
			},
		})
		if promptErr != nil {
			return exterrors.FromPrompt(promptErr, "failed to confirm target model selection")
		}
		if !resp.GetValue() {
			return nil
		}
	}

	// Fetch deployed models from the Foundry project.
	deployments, ok := discoverDeploymentsFromEnv(ctx, azdClient, envName)
	if !ok {
		return exterrors.Validation(exterrors.CodeInvalidParameter,
			"target models cannot be selected because the Foundry project's model deployments could not be "+
				"listed from the azd environment",
			"pass --target-model <deployment> (repeatable)")
	}
	choices := optimizeModelChoices(deployments, currentModel)
	if required && len(choices) == 0 {
		return exterrors.Validation(exterrors.CodeInvalidParameter,
			"goal reduce_cost requires a model deployment other than the current model, but none was found",
			"deploy another model in the Foundry project, or pass --target-model <deployment>")
	}

	message := "Select target models for optimization"
	if required {
		message = "Select cheaper target models to compare"
	}
	if currentModel != "" {
		message = fmt.Sprintf("%s (baseline: %s, excluded)", message, currentModel)
	}

	multiResp, multiErr := azdClient.Prompt().MultiSelect(ctx, &azdext.MultiSelectRequest{
		Options: &azdext.MultiSelectOptions{
			Message: message,
			Choices: choices,
		},
	})
	if multiErr != nil {
		return exterrors.FromPrompt(multiErr, "failed to select target models")
	}

	var models []string
	for _, v := range multiResp.Values {
		models = append(models, v.Value)
	}

	if len(models) > 0 {
		setModelSearchSpace(cfg, models)
	} else if required {
		return exterrors.Validation(exterrors.CodeInvalidParameter,
			"goal reduce_cost requires at least one target model",
			"select at least one model, or pass --target-model <deployment>")
	}

	return nil
}

// recommendedOptimizationModels is the set of model names recommended as
// optimization models by the server (exact match, case-insensitive).
var recommendedOptimizationModels = []string{
	"gpt-5",
	"gpt-5.1",
	"gpt-5.2",
	"gpt-5.4",
	"gpt-5.5",
	"deepseek-v4-pro",
	"deepseek-v3.2",
}

// isRecommendedOptimizationModel checks whether a model name matches a
// recommended optimization model (exact match, case-insensitive).
func isRecommendedOptimizationModel(modelName string) bool {
	for _, rec := range recommendedOptimizationModels {
		if strings.EqualFold(modelName, rec) {
			return true
		}
	}
	return false
}

// resolveOptimizeOptimizationModel prompts the user to select an optimization
// model. Recommended deployments (gpt-5 family, deepseek) are listed first,
// followed by the remaining deployments. If the user picks a model not in
// the recommended set, a warning is printed.
func resolveOptimizeOptimizationModel(ctx context.Context, azdClient *azdext.AzdClient, cfg *OptimizeConfig, envName string) error {
	if azdClient == nil {
		return nil
	}

	// Fetch deployments once and build a single list: recommended first, then others.
	deployments := listDeploymentsFromEnv(ctx, azdClient, envName)

	var recommended, others []*azdext.SelectChoice
	seen := make(map[string]bool)
	for _, d := range deployments {
		if seen[d.Name] {
			continue
		}
		label := d.Name
		if d.ModelName != "" && d.ModelName != d.Name {
			label = fmt.Sprintf("%s (%s)", d.Name, d.ModelName)
		}
		choice := &azdext.SelectChoice{Label: label, Value: d.Name}
		if isRecommendedOptimizationModel(d.ModelName) {
			recommended = append(recommended, choice)
		} else {
			others = append(others, choice)
		}
		seen[d.Name] = true
	}

	choices := append(recommended, others...)
	if len(choices) == 0 {
		return nil
	}

	defaultIndex := int32(0)
	selectResp, selectErr := azdClient.Prompt().Select(ctx, &azdext.SelectRequest{
		Options: &azdext.SelectOptions{
			Message:       "Select an optimization model (gpt-5 family recommended)",
			Choices:       choices,
			SelectedIndex: &defaultIndex,
		},
	})
	if selectErr != nil || selectResp.Value == nil {
		return nil
	}

	selected := choices[int(*selectResp.Value)].Value

	// Warn if the selected deployment's model is not in the recommended set.
	for _, d := range deployments {
		if d.Name == selected && !isRecommendedOptimizationModel(d.ModelName) {
			fmt.Printf("%s deployment %q uses model %q which is not a recommended "+
				"optimization model (gpt-5 family recommended). The server may reject it.\n",
				color.YellowString("Warning:"), selected, d.ModelName)
			break
		}
	}

	cfg.Options.OptimizationModel = selected
	return nil
}

// optimizeModelChoices returns MultiSelectChoice items for Foundry project deployments. The baseline
// model (currentModel) is excluded from the list since it is already used as the baseline.
func optimizeModelChoices(deployments []FoundryDeploymentInfo, currentModel string) []*azdext.MultiSelectChoice {
	var choices []*azdext.MultiSelectChoice
	seen := make(map[string]bool)

	// Exclude the baseline model from candidate choices.
	if currentModel != "" {
		seen[currentModel] = true
	}

	for _, d := range deployments {
		if seen[d.Name] {
			continue
		}
		label := d.Name
		if d.ModelName != "" && d.ModelName != d.Name {
			label = fmt.Sprintf("%s (%s)", d.Name, d.ModelName)
		}
		choices = append(choices, &azdext.MultiSelectChoice{
			Label: label,
			Value: d.Name,
		})
		seen[d.Name] = true
	}

	return choices
}

// listDeploymentsFromEnv reads AZURE_AI_PROJECT_ID from the specified (or
// current) azd environment and returns the Foundry project's model
// deployments. Returns nil on failure.
func listDeploymentsFromEnv(ctx context.Context, azdClient *azdext.AzdClient, envName string) []FoundryDeploymentInfo {
	deployments, _ := discoverDeploymentsFromEnv(ctx, azdClient, envName)
	return deployments
}

// discoverDeploymentsFromEnv lists the model deployments of the azd environment's Foundry project.
// ok is false when the project cannot be determined or its deployments cannot be listed.
func discoverDeploymentsFromEnv(
	ctx context.Context, azdClient *azdext.AzdClient, envName string,
) (deployments []FoundryDeploymentInfo, ok bool) {
	env := getExistingEnvironment(ctx, envName, azdClient)
	if env == nil {
		return nil, false
	}

	v, err := azdClient.Environment().GetValue(ctx, &azdext.GetEnvRequest{
		EnvName: env.Name,
		Key:     "AZURE_AI_PROJECT_ID",
	})
	if err != nil || v.Value == "" {
		return nil, false
	}

	project, err := extractProjectDetails(v.Value)
	if err != nil {
		return nil, false
	}

	cred, err := newAgentCredential()
	if err != nil {
		return nil, false
	}

	deployments, err = listProjectDeployments(
		ctx, cred,
		project.SubscriptionId,
		project.ResourceGroupName,
		project.AccountName,
	)
	return deployments, err == nil
}
