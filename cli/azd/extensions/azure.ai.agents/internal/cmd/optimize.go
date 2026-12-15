// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// optimize.go implements the top-level "optimize" command, which submits
// agent optimization jobs. It resolves the agent, loads or builds a config,
// resolves any required local inputs, and polls for results.
//
// Subcommands (status, list, cancel, download, apply, deploy) are registered here
// and implemented in their own files.

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/pkg/agents/agent_yaml"
	"azureaiagent/internal/pkg/agents/optconfig"
	"azureaiagent/internal/pkg/agents/optimize_api"
	"azureaiagent/internal/pkg/paths"
	projectpkg "azureaiagent/internal/project"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/environment/azdcontext"
	"github.com/azure/azure-dev/cli/azd/pkg/output"
	"github.com/fatih/color"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// optimizeAgentContext holds the resolved agent name and project directory
// for an optimization operation.
type optimizeAgentContext struct {
	agentName    string // deployed agent name
	agentVersion string // deployed agent version (empty = latest)
	agentProject string // agent project directory (empty if not in an azd project)
	serviceName  string // azd service name (env key prefix source); empty for standalone --agent
	promptAgent  bool   // prompt agents use their deployed service-side definition
	project      *azdext.ProjectConfig
	service      *azdext.ServiceConfig
}

// resolveOptimizeAgent resolves the agent name and project directory.
// Resolution order:
//  1. azd project context — if --agent is given it is matched as a service
//     name; otherwise the single agent service is auto-selected (or the user
//     is prompted). The Foundry agent name is read from the environment.
//  2. No azd project — --agent is treated as the Foundry agent name directly.
//  3. Error with guidance.
func resolveOptimizeAgent(ctx context.Context, flagValue, envName string, noPrompt bool) (*optimizeAgentContext, error) {
	// Try resolving from azd project first — --agent (if set) is interpreted
	// as a service name, consistent with show/delete/run.
	azdClient, err := azdext.NewAzdClient()
	if err == nil {
		defer azdClient.Close()

		svc, project, svcErr := resolveAgentService(ctx, azdClient, flagValue, noPrompt)
		if isServiceGateError(svcErr) {
			return nil, svcErr
		}
		if svcErr == nil && svc != nil && project != nil {
			agentProject := filepath.Join(project.Path, svc.RelativePath)
			serviceKey := toServiceKey(svc.Name)
			validation, validationErr := projectpkg.ValidateAgentServiceDefinition(svc, project.Path)
			if validationErr != nil {
				return nil, validationErr
			}
			promptAgent := validation.Kind == agent_yaml.AgentKindPrompt

			// Read agent name and version from azd environment.
			if env := getExistingEnvironment(ctx, envName, azdClient); env != nil {
				nameKey := fmt.Sprintf("AGENT_%s_NAME", serviceKey)
				if v, e := azdClient.Environment().GetValue(ctx, &azdext.GetEnvRequest{
					EnvName: env.Name,
					Key:     nameKey,
				}); e == nil && v.Value != "" {
					version := ""
					versionKey := fmt.Sprintf("AGENT_%s_VERSION", serviceKey)
					if vv, ve := azdClient.Environment().GetValue(ctx, &azdext.GetEnvRequest{
						EnvName: env.Name,
						Key:     versionKey,
					}); ve == nil {
						version = vv.Value
					}
					return &optimizeAgentContext{
						agentName:    v.Value,
						agentVersion: version,
						agentProject: agentProject,
						serviceName:  svc.Name,
						promptAgent:  promptAgent,
						project:      project,
						service:      svc,
					}, nil
				}
			}

			// Service resolved in the azd project, but no deployed agent name
			// was found in the environment. Return an explicit error so the
			// service name isn't silently reused as a Foundry agent name.
			return nil, fmt.Errorf(
				"service '%s' resolved in azd project but no deployed agent name found "+
					"(expected environment variable AGENT_%s_NAME) — run 'azd deploy' first",
				svc.Name, serviceKey,
			)
		}
	}

	// Outside an azd project (or project resolution failed): treat --agent as
	// the Foundry agent name directly, matching the eval without-project path.
	if flagValue != "" {
		return &optimizeAgentContext{agentName: flagValue}, nil
	}

	return nil, fmt.Errorf("agent name is required: use --agent <name>, or run from an azd project after 'azd deploy'")
}

// resolveRequestAgent resolves the local agent for an optimization request file. --agent selects the
// service; otherwise the agent service deployed under the request's agent name is preferred, then the
// project's default agent service. It returns nil when there is no local agent service to use.
func (a *OptimizeAction) resolveRequestAgent(ctx context.Context, requestAgent string) (*optimizeAgentContext, error) {
	serviceName := a.flags.agent
	hasAgentServices := false
	if azdClient, err := azdext.NewAzdClient(); err == nil {
		defer azdClient.Close()
		resp, err := azdClient.Project().Get(ctx, &azdext.EmptyRequest{})
		if err != nil && !isNoAzdProjectError(err) {
			return nil, fmt.Errorf("loading the azd project for the optimization request: %w", err)
		}
		if err == nil && resp.GetProject() != nil {
			for _, svc := range resp.Project.Services {
				hasAgentServices = hasAgentServices || svc.Host == AiAgentHost
			}
			if serviceName == "" && hasAgentServices {
				serviceName = findAgentServiceByName(ctx, azdClient, resp.Project, a.envName, requestAgent)
			}
		}
	}
	if !hasAgentServices && a.flags.agent == "" {
		return nil, nil
	}
	resolved, err := resolveOptimizeAgent(ctx, serviceName, a.envName, a.noPrompt)
	if err != nil && a.flags.agent == "" {
		return nil, fmt.Errorf("resolving the local agent for the optimization request: %w\n\n"+
			"Use --agent <service> to select the agent service in azure.yaml", err)
	}
	return resolved, err
}

// isNoAzdProjectError reports whether a Project().Get failure means there is no local azd project.
// Other failures, such as a malformed azure.yaml, must not be mistaken for a missing project.
func isNoAzdProjectError(err error) bool {
	st, ok := status.FromError(err)
	if !ok {
		return false
	}
	if st.Code() == codes.Unavailable {
		// No azd host is listening, so there is no project context to read.
		return true
	}
	return st.Code() == codes.Unknown && st.Message() == azdcontext.ErrNoProject.Error() &&
		len(st.Proto().Details) == 0
}

// findAgentServiceByName returns the agent service whose deployed agent name matches agentName.
// It returns "" when no service or more than one service matches.
func findAgentServiceByName(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	project *azdext.ProjectConfig,
	envName, agentName string,
) string {
	if agentName == "" {
		return ""
	}
	env := getExistingEnvironment(ctx, envName, azdClient)
	if env == nil {
		return ""
	}
	matched := ""
	for _, name := range slices.Sorted(maps.Keys(project.Services)) {
		svc := project.Services[name]
		if svc.Host != AiAgentHost {
			continue
		}
		value, err := azdClient.Environment().GetValue(ctx, &azdext.GetEnvRequest{
			EnvName: env.Name,
			Key:     fmt.Sprintf("AGENT_%s_NAME", toServiceKey(svc.Name)),
		})
		if err != nil || value.Value != agentName {
			continue
		}
		if matched != "" {
			// Ambiguous: let the caller prompt for the service or require --agent.
			return ""
		}
		matched = svc.Name
	}
	return matched
}

// warnRequestAgentOverride reports when the resolved local agent replaces the request file's target.
func (a *OptimizeAction) warnRequestAgentOverride(requested optconfig.AgentRef, resolved *optimizeAgentContext) {
	switch {
	case requested.Name != resolved.agentName && a.flags.agent != "":
		a.warn("--agent selects agent %q; ignoring target_configuration.name %q from the request file",
			resolved.agentName, requested.Name)
	case requested.Name != resolved.agentName:
		a.warn("the request file targets agent %q, but the local agent project (service %q) is deployed as %q; "+
			"optimizing %q", requested.Name, resolved.serviceName, resolved.agentName, resolved.agentName)
	case resolved.agentProject != "" && requested.Version != "" && requested.Version != resolved.agentVersion:
		localVersion := resolved.agentVersion
		if localVersion == "" {
			localVersion = "latest"
		}
		a.warn("the request file pins version %q of agent %q, but the local agent project is deployed as "+
			"version %q; using the local version to match the local baseline",
			requested.Version, resolved.agentName, localVersion)
	}
}

// warn writes a non-fatal notice for the user.
func (a *OptimizeAction) warn(format string, args ...any) {
	if a.noticeWriter == nil {
		return
	}
	fmt.Fprintln(a.noticeWriter, output.WithWarningFormat("WARNING: "+format, args...))
}

// optimizeFlags holds CLI flags for the optimize (submit) command.
type optimizeFlags struct {
	output            string
	configFile        string // path to YAML config file
	evalConfigFile    string
	evalName          string
	agent             string   // agent name override
	dataset           string   // existing dataset file or registered dataset name
	evalModel         string   // model for evaluation
	optimizationModel string   // model for optimization reasoning (gpt-5 family)
	evaluators        []string // built-in or custom evaluator names
	maxCandidates     int      // max optimization candidates to generate
	goal              string   // improve_quality or reduce_cost
	targetModels      []string // model deployments to search as candidate serving models
	noWait            bool     // return immediately after submission
	pollInterval      int      // polling interval in seconds
	optimizeConnectionFlags
}

// newOptimizeCommand creates the top-level "optimize" command and registers its subcommands.
func newOptimizeCommand(extCtx *azdext.ExtensionContext) *cobra.Command {
	flags := &optimizeFlags{}
	action := &OptimizeAction{flags: flags, envName: extCtx.Environment, noPrompt: extCtx.NoPrompt}

	cmd := &cobra.Command{
		Use:   "optimize [agent-name]",
		Short: "Optimize AI agents, prompts, and skills.",
		Long: `Optimize AI agents and prompts, or learn skills from agent traces.

When run without a subcommand, submits an optimization job.
Use --eval to reuse an agent-targeted evaluation from an azure.ai.eval service,
or --eval-config to select an evaluation configuration file.
Use --config for an optimization request file (YAML or JSON).
In an azd project, agent and prompt requests target the local agent service
(selected with --agent or matched by deployed name): its deployed name and version
replace the request's target, and a hosted agent's local baseline replaces authored
baseline values, with a warning, even with --no-prompt. Outside a project, or for
skill requests without --agent, the request's target is sent as authored.
Interactive runs ask before replacing a different target agent.
Optimization can call the agent's tools with its permissions.
Skill optimization requires --config with type skill_optimization and a trace window.
It uses recorded feedback without requiring a dataset or a new evaluation run.
Generated skill versions are not automatically attached or deployed to an agent.
Use --goal reduce_cost with --target-model to search for cheaper serving models;
interactive runs prompt for the goal and target models when the flags are omitted.
Omitted optional optimization settings use service defaults.
Legacy agent eval.yaml files are not supported.`,
		Example: `  # Optimize (auto-detect agent from azd project)
  azd ai agent optimize

  # Optimize a specific agent
  azd ai agent optimize my-agent

  # Full control via config file
  azd ai agent optimize --config spec.yaml

  # Learn skills from traces using a skill_optimization request
  azd ai agent optimize --config skill-optimize.yaml

  # Reuse an evaluation from the new evaluation workflow
  azd ai agent optimize --eval quality --optimize-model optimizer-deployment

  # Reduce cost by searching cheaper serving models
  azd ai agent optimize --goal reduce_cost --target-model gpt-4.1-mini --target-model gpt-4.1-nano

  # Subcommands
  azd ai agent optimize status <id> --watch
  azd ai agent optimize list
  azd ai agent optimize cancel <id>
  azd ai agent optimize deploy --candidate <id>`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateOptimizeCommandFlags(cmd, flags, args); err != nil {
				return err
			}
			ctx := azdext.WithAccessToken(cmd.Context())
			setupDebugLogging(cmd.Flags())

			// Positional arg fills in agent name
			if len(args) > 0 && flags.agent == "" {
				flags.agent = args[0]
			}

			// Read extCtx fields here (after PersistentPreRunE has populated them
			// from -e / AZD_ENVIRONMENT), not at command construction time.
			action.envName = extCtx.Environment
			flags.output = extCtx.OutputFormat
			action.noPrompt = extCtx.NoPrompt || flags.output == "json"
			return action.Run(ctx, cmd)
		},
	}

	cmd.Flags().StringVarP(&flags.configFile, "config", "c", "", "Optimization request file (YAML or JSON)")
	cmd.Flags().StringVar(&flags.evalConfigFile, "eval-config", "", "Evaluation configuration from 'azd ai eval init'")
	cmd.Flags().StringVar(&flags.evalName, "eval", "", "Evaluation name to reuse from the selected evaluation configuration")
	cmd.Flags().StringVarP(&flags.agent, "agent", "a", "",
		"Agent service name from azure.yaml, or Foundry agent name outside a project")
	cmd.Flags().StringVarP(&flags.dataset, "dataset", "d", "", "Local JSONL file or registered dataset as name:version")
	cmd.Flags().StringVarP(&flags.evalModel, "eval-model", "m", "", "Model for evaluation-driven agent optimization")
	cmd.Flags().StringVar(&flags.optimizationModel, "optimize-model", "",
		"Model for optimization reasoning (gpt-5 family recommended; required)")
	cmd.Flags().StringArrayVar(&flags.evaluators, "evaluator", nil,
		"Built-in or custom evaluator name (repeatable; required when not set in config)")
	cmd.Flags().IntVar(&flags.maxCandidates, "max-candidates", 0,
		"Maximum number of optimization candidates to generate (must be >= 1; service default when omitted)")
	cmd.Flags().StringVar(&flags.goal, "goal", "",
		"Optimization goal: improve_quality or reduce_cost (service default improve_quality)")
	cmd.Flags().StringSliceVar(&flags.targetModels, "target-model", nil,
		"Model deployment to search as a candidate serving model (repeatable or comma-separated)")
	cmd.Flags().BoolVar(&flags.noWait, "no-wait", false, "Submit job and return immediately without waiting for completion")
	cmd.Flags().IntVar(&flags.pollInterval, "poll-interval", 10, "Polling interval in seconds")
	flags.optimizeConnectionFlags.register(cmd)
	azdext.RegisterFlagOptions(cmd, azdext.FlagOptions{
		Name: "output", AllowedValues: []string{"json", "table"}, Default: "table",
	})

	cmd.AddCommand(newOptimizeStatusCommand(extCtx))
	cmd.AddCommand(newOptimizeListCommand(extCtx))
	cmd.AddCommand(newOptimizeCancelCommand(extCtx))
	cmd.AddCommand(newOptimizeDownloadCommand(extCtx))
	cmd.AddCommand(newOptimizeApplyCommand(extCtx))
	cmd.AddCommand(newOptimizeDeployCommand(extCtx))

	return cmd
}

// optimizeLearnMoreURL documents what agent optimization runs and changes.
const optimizeLearnMoreURL = "https://learn.microsoft.com/azure/foundry/agents/how-to/optimize-agent-targets"

// OptimizeAction implements the optimize (submit job) command.
type OptimizeAction struct {
	flags        *optimizeFlags
	envName      string
	noPrompt     bool
	serviceName  string // azd service name for per-agent env key derivation
	promptAgent  bool   // deployed prompt agents use the service-side definition
	project      *azdext.ProjectConfig
	service      *azdext.ServiceConfig
	client       *optimize_api.OptimizeClient
	noticeWriter io.Writer
	// deployedModel returns the environment's default model deployment; nil uses the azd environment.
	deployedModel func(ctx context.Context) string
	// confirm asks a yes/no question; nil uses the azd prompt service.
	confirm func(ctx context.Context, message string) (bool, error)
	// envProjectEndpoint is the selected azd environment's FOUNDRY_PROJECT_ENDPOINT, read when
	// --project-endpoint is set.
	envProjectEndpoint string
	// crossProject is true when --project-endpoint targets a project other than the azd environment's.
	crossProject bool
}

// detectCrossProject records whether an explicit --project-endpoint targets a Foundry project other
// than the selected azd environment's, whose local agent, versions, and baseline would not apply.
func (a *OptimizeAction) detectCrossProject(ctx context.Context) {
	a.envProjectEndpoint, a.crossProject = "", false
	if a.flags.projectEndpoint == "" || a.flags.endpoint != "" {
		return
	}
	a.envProjectEndpoint = strings.TrimRight(endpointFromNamedEnv(ctx, a.envName), "/")
	a.crossProject = a.envProjectEndpoint != "" &&
		!strings.EqualFold(strings.TrimRight(a.flags.projectEndpoint, "/"), a.envProjectEndpoint)
}

// deploymentsDiscoverable reports whether the azd environment's model deployments belong to the
// project the job is submitted to.
func (a *OptimizeAction) deploymentsDiscoverable() bool {
	return a.flags.projectEndpoint == "" || (a.envProjectEndpoint != "" && !a.crossProject)
}

// crossProjectError rejects local agent resolution against a different Foundry project.
func (a *OptimizeAction) crossProjectError(reason string) error {
	return exterrors.Validation(
		exterrors.CodeConflictingArguments,
		fmt.Sprintf("%s, but --project-endpoint targets a different Foundry project than the azd environment",
			reason),
		"use --config <request.yaml> without --agent to optimize an agent in that project, or select the "+
			"matching azd environment with --environment",
	)
}

// Run resolves inputs, submits a GA optimization job, and optionally polls for results.
func (a *OptimizeAction) Run(ctx context.Context, cmd *cobra.Command) error {
	out := cmd.OutOrStdout()
	jsonOutput := a.flags.output == "json"
	if jsonOutput {
		out = cmd.ErrOrStderr()
	}
	a.noticeWriter = out
	a.detectCrossProject(ctx)

	cfg, configSource, agentProject, err := a.resolveConfig(ctx)
	if err != nil {
		return err
	}
	hasProject := agentProject != ""

	if err := a.applyOverrides(ctx, cfg, agentProject); err != nil {
		return err
	}
	if cfg.isSkillOptimization() {
		fmt.Fprintf(out, "\n  %s Skill optimization publishes skill versions.\n"+
			"  Skills are not automatically attached or deployed to an agent.\n\n", color.CyanString("Note:"))
	} else {
		fmt.Fprintf(out, "\n  %s Optimization creates candidate agents as draft versions.\n"+
			"  Your live agent versions are not affected until you explicitly deploy a candidate.\n",
			color.CyanString("Note:"))
		fmt.Fprintf(out, "  %s\n  Learn more: %s\n\n",
			output.WithWarningFormat("Your agent's tools and permissions may be used during optimization."),
			optimizeLearnMoreURL)
	}
	endpoint, err := a.flags.resolve(ctx, a.envName)
	if err != nil {
		return err
	}

	bold := color.New(color.Bold)

	if cfg.isSkillOptimization() {
		_, _ = bold.Fprintln(out, "Optimizing skills from agent traces...")
	} else {
		_, _ = bold.Fprintf(out, "Optimizing agent %q...\n", cfg.Agent.Name)
	}
	if configSource != "" {
		fmt.Fprintf(out, "  Config: %s\n", configSource)
	}

	resp, client, err := a.submitJob(ctx, out, endpoint, cfg, agentProject)
	if err != nil {
		return err
	}

	finalStatus := resp
	polled := false
	if !a.flags.noWait && !optimize_api.IsTerminal(resp.Status) {
		finalStatus, err = pollOptimizeJob(
			cmd, client, a.flags.pollInterval, resp.ID, a.envName, !a.crossProject, jsonOutput)
		if err != nil {
			return err
		}
		polled = true
	}
	if jsonOutput {
		if err := printOptimizeStatusJSON(cmd.OutOrStdout(), finalStatus); err != nil {
			return err
		}
	} else if optimize_api.IsTerminal(finalStatus.Status) {
		if !polled {
			if err := client.LoadCandidates(ctx, finalStatus); err != nil {
				return fmt.Errorf("failed to load optimization candidates: %w", err)
			}
		}
		if a.crossProject {
			printOptimizeResultsForProject(ctx, out, finalStatus, false, a.envName, endpoint)
		} else {
			printOptimizeResults(ctx, out, finalStatus, hasProject, a.envName)
		}
	}
	return optimizeJobError(finalStatus)
}

// resolveConfig loads a GA request or reuses a canonical eval configuration.
// Returns the config, its source path
// (empty if using defaults), and the agent project directory.
// resolveSkillRequestAgent keeps a skill request's authored evaluation target unless --agent selects another one.
func (a *OptimizeAction) resolveSkillRequestAgent(
	ctx context.Context,
	cfg *OptimizeConfig,
) (*OptimizeConfig, string, string, error) {
	resolved, err := resolveOptimizeAgent(ctx, a.flags.agent, a.envName, true)
	if err != nil && a.flags.agent != "" {
		return nil, "", "", err
	}
	if err != nil {
		return cfg, a.flags.configFile, "", nil
	}
	a.warnLocalSkills(resolved.agentProject)
	if a.flags.agent == "" && cfg.Agent.Name != resolved.agentName {
		a.warn("the request file targets agent %q, but the local agent project (service %q) is deployed as %q; "+
			"using %q from the request file. Use --agent %s to target the local agent",
			cfg.Agent.Name, resolved.serviceName, resolved.agentName, cfg.Agent.Name, resolved.serviceName)
		return cfg, a.flags.configFile, "", nil
	}
	if a.flags.agent == "" && cfg.Agent.Version != "" && resolved.agentVersion != "" &&
		cfg.Agent.Version != resolved.agentVersion {
		a.warn("the request file pins version %q of agent %q, but the local agent project is deployed as "+
			"version %q; using version %q from the request file",
			cfg.Agent.Version, cfg.Agent.Name, resolved.agentVersion, cfg.Agent.Version)
	}
	if err := projectpkg.RequireAgentFeatures(resolved.service, resolved.project.GetPath(), a.noticeWriter); err != nil {
		return nil, "", "", err
	}
	a.serviceName = resolved.serviceName
	a.promptAgent = resolved.promptAgent
	if a.flags.agent != "" {
		cfg.Agent.Name = resolved.agentName
		cfg.Agent.Version = resolved.agentVersion
	}

	return cfg, a.flags.configFile, resolved.agentProject, nil
}

func (a *OptimizeAction) resolveConfig(
	ctx context.Context,
) (cfg *OptimizeConfig, configSource, agentProject string, err error) {
	if a.flags.configFile != "" {
		cfg, err = LoadOptimizeConfig(a.flags.configFile)
		if err != nil {
			return nil, "", "", fmt.Errorf("%w\n\nCheck that the file path is correct and contains valid YAML", err)
		}
		if cfg.isSkillOptimization() && cfg.Request.TargetConfiguration == nil {
			if a.crossProject {
				return cfg, a.flags.configFile, "", nil
			}
			if resolved, err := resolveOptimizeAgent(ctx, a.flags.agent, a.envName, true); err == nil {
				a.warnLocalSkills(resolved.agentProject)
			}
			return cfg, a.flags.configFile, "", nil
		}
		if a.crossProject {
			if a.flags.agent != "" {
				return nil, "", "", a.crossProjectError("--agent selects a local agent service")
			}
			// The local project's agent, versions, and baseline belong to another project.
			return cfg, a.flags.configFile, "", nil
		}
		if cfg.isSkillOptimization() {
			return a.resolveSkillRequestAgent(ctx, cfg)
		}

		// The local agent project defines a hosted agent's baseline, so its identity wins over the file's.
		resolved, err := a.resolveRequestAgent(ctx, cfg.Agent.Name)
		if err != nil {
			return nil, "", "", err
		}
		if resolved != nil {
			a.warnRequestAgentOverride(cfg.Agent, resolved)
			if err := a.confirmRequestAgentRetarget(ctx, cfg.Agent.Name, resolved); err != nil {
				return nil, "", "", err
			}
			// Without a local project, a standalone --agent naming the same agent keeps the authored version.
			if resolved.agentProject != "" || resolved.agentName != cfg.Agent.Name {
				cfg.Agent.Version = resolved.agentVersion
			}
			cfg.Agent.Name = resolved.agentName
		}
		if resolved == nil || resolved.agentProject == "" {
			if cfg.Request.OptimizationConfiguration.Type == "agent_optimization" {
				a.warn("no local agent project was found; the request file's baseline_agent_configuration " +
					"is sent as authored")
			}
			return cfg, a.flags.configFile, "", nil
		}
		if err := projectpkg.RequireAgentFeatures(
			resolved.service,
			resolved.project.GetPath(),
			a.noticeWriter,
		); err != nil {
			return nil, "", "", err
		}
		agentProject = resolved.agentProject
		a.serviceName = resolved.serviceName
		a.promptAgent = resolved.promptAgent
		a.project, a.service = resolved.project, resolved.service

		return cfg, a.flags.configFile, agentProject, nil
	}

	if a.crossProject {
		return nil, "", "", a.crossProjectError("optimizing without --config uses the local agent and baseline")
	}
	resolved, err := resolveOptimizeAgent(ctx, a.flags.agent, a.envName, a.noPrompt)
	if err != nil {
		return nil, "", "", err
	}
	if err := projectpkg.RequireAgentFeatures(resolved.service, resolved.project.GetPath(), a.noticeWriter); err != nil {
		return nil, "", "", err
	}
	agentProject = resolved.agentProject
	a.serviceName = resolved.serviceName
	a.promptAgent = resolved.promptAgent
	a.project, a.service = resolved.project, resolved.service

	var choices []optimizeEvalChoice
	if a.flags.evalConfigFile != "" {
		evalConfig, err := readOptimizeEvalConfig(a.flags.evalConfigFile)
		if err != nil {
			return nil, "", "", err
		}
		choices, err = optimizeEvalChoices(
			evalConfig, a.flags.evalConfigFile, a.flags.evalName, resolved.agentName, resolved.serviceName)
		if err != nil {
			return nil, "", "", err
		}
	} else if resolved.project != nil {
		choices, err = projectOptimizeEvalChoices(
			resolved.project, a.flags.evalName, resolved.agentName, resolved.serviceName)
		if err != nil {
			return nil, "", "", err
		}
	}
	if len(choices) == 0 {
		if a.flags.evalName != "" || a.flags.evalConfigFile != "" {
			return nil, "", "", fmt.Errorf("no evaluation matches the selected eval and agent")
		}
		cfg = defaultOptimizeConfig(resolved.agentName)
		cfg.Agent.Version = resolved.agentVersion
	} else {
		index := 0
		if len(choices) > 1 {
			if a.noPrompt {
				return nil, "", "", fmt.Errorf("multiple evaluations match; specify --eval and, " +
					"if necessary, --eval-config to select one")
			}
			client, err := azdext.NewAzdClient()
			if err != nil {
				return nil, "", "", fmt.Errorf("creating evaluation selection client: %w", err)
			}
			defer client.Close()
			items := make([]*azdext.SelectChoice, len(choices))
			for i, choice := range choices {
				items[i] = &azdext.SelectChoice{Label: choice.name, Value: choice.name}
			}
			response, err := client.Prompt().Select(ctx, &azdext.SelectRequest{
				Options: &azdext.SelectOptions{Message: "Select an evaluation for optimization", Choices: items},
			})
			if err != nil {
				return nil, "", "", fmt.Errorf("selecting evaluation: %w", err)
			}
			if response.Value == nil || *response.Value < 0 || int(*response.Value) >= len(choices) {
				return nil, "", "", fmt.Errorf("evaluation selection was cancelled")
			}
			index = int(*response.Value)
		}
		cfg, err = optimizeConfigFromEval(choices[index], resolved.agentName, resolved.agentVersion, a.flags.evalModel)
		if err != nil {
			return nil, "", "", err
		}
		configSource = choices[index].name
	}

	return cfg, configSource, agentProject, nil
}

// applyOverrides applies CLI flag overrides, resolves baseline agent config,
// and interactively fills missing instruction/skills/model values.
func (a *OptimizeAction) applyOverrides(
	ctx context.Context,
	cfg *OptimizeConfig,
	agentProject string,
) error {
	if cfg.Request != nil &&
		(cfg.Request.OptimizationConfiguration.Type == "prompt_optimization" || cfg.isSkillOptimization()) {
		if a.flags.optimizationModel != "" {
			cfg.Options.OptimizationModel = a.flags.optimizationModel
		}
		return cfg.Validate()
	}
	// Apply --dataset flag before anything else.
	if a.flags.dataset != "" {
		cfg.TrainingSet = nil
		file, ref, err := resolveOptimizeDatasetInput(a.flags.dataset, agentProject)
		if err != nil {
			return err
		}
		cfg.DatasetFile = file
		cfg.Dataset = ref
	}

	// Ensure Options is initialized.
	if cfg.Options == nil {
		cfg.Options = &optconfig.Options{}
	}

	hasProject := agentProject != ""

	// CLI flags override config values (applied before prompts so prompts skip set values).
	if a.flags.evalModel != "" {
		cfg.Options.EvalModel = a.flags.evalModel
	}
	if a.flags.optimizationModel != "" {
		cfg.Options.OptimizationModel = a.flags.optimizationModel
	}
	if len(a.flags.evaluators) > 0 {
		// Append flag evaluators to any already in the config (deduped by name)
		// so --evaluator adds to config evaluators instead of replacing them.
		cfg.Evaluators = mergeEvaluators(cfg.Evaluators, evaluatorsFromFlags(a.flags.evaluators))
	}
	if a.flags.maxCandidates > 0 {
		cfg.Options.MaxCandidates = &a.flags.maxCandidates
	}
	if cfg.Request != nil {
		if hasProject && !a.promptAgent {
			a.mergeRequestBaseline(ctx, cfg, agentProject)
		}
		return cfg.Validate()
	}

	// Resolve agent config: try existing config pointer, then default baseline.
	if hasProject && !a.promptAgent {
		mergeAgentBaseline(cfg, agentProject)
	}

	// Create a single azd client for all interactive prompts and env lookups.
	// May be nil if running outside an azd project or if the gRPC connection fails.
	azdClient, _ := azdext.NewAzdClient()
	if azdClient != nil {
		defer azdClient.Close()
	}

	// If the model is still unknown, try the azd environment (set during deploy).
	if !a.promptAgent && cfg.Agent.Model == "" && azdClient != nil {
		if m := getDeployedModelFromEnv(ctx, azdClient, a.envName); m != "" {
			cfg.Agent.Model = m
		}
	}

	// When baseline config is detected, show resolved values and let the user confirm.
	if !a.promptAgent && cfg.Agent.ConfigFile != "" && hasProject && !a.noPrompt {
		if err := promptOptimizeConfigConfirmation(ctx, azdClient, cfg, agentProject); err != nil {
			return err
		}
		cfg.DeriveTargetAttributes = azdClient != nil
	}

	// Resolve relative skill_dir against agent project directory.
	if cfg.SkillDir != "" && hasProject && !filepath.IsAbs(cfg.SkillDir) {
		cfg.SkillDir = filepath.Join(agentProject, cfg.SkillDir)
	}

	// Resolve relative tools file paths against agent project directory.
	if cfg.ToolsFile != "" && hasProject && !filepath.IsAbs(cfg.ToolsFile) {
		cfg.ToolsFile = filepath.Join(agentProject, cfg.ToolsFile)
	}

	// Explicit GA inputs take precedence over a saved baseline and interactive input.
	if !a.promptAgent {
		if err := resolveOptimizeSystemPrompt(ctx, azdClient, cfg, agentProject, hasProject, a.noPrompt); err != nil {
			return err
		}
	}

	// Resolve skill_dir: auto-detect, check baseline, or prompt user.
	if !a.promptAgent && cfg.SkillDir == "" && hasProject {
		if err := resolveOptimizeSkillDir(ctx, azdClient, cfg, agentProject, a.noPrompt); err != nil {
			return err
		}
	}

	// Resolve eval_model: prompt user if not set.
	if cfg.Options.EvalModel == "" {
		if err := resolveOptimizeEvalModel(ctx, azdClient, cfg, a.noPrompt, a.envName); err != nil {
			return err
		}
	}

	// Resolve dataset: prompt user if neither file nor reference is set.
	if cfg.DatasetFile == "" && cfg.Dataset == nil && cfg.TrainingSet == nil {
		if err := resolveOptimizeDataset(ctx, azdClient, cfg, agentProject, a.noPrompt); err != nil {
			return err
		}
	}

	// Resolve the goal and model_search_space: flags first, then prompts.
	if err := a.resolveGoalAndTargetModels(ctx, azdClient, cfg); err != nil {
		return err
	}

	// Resolve optimization_model: prompt user if not set.
	if cfg.Options.OptimizationModel == "" && !a.noPrompt && a.deploymentsDiscoverable() {
		if err := resolveOptimizeOptimizationModel(ctx, azdClient, cfg, a.envName); err != nil {
			return err
		}
	}

	// Final validation after all overrides and prompts.
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}

	return nil
}

// resolveGoalAndTargetModels applies --goal and --target-model, prompting for whichever is missing.
// A reduce_cost goal requires at least one target model.
func (a *OptimizeAction) resolveGoalAndTargetModels(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	cfg *OptimizeConfig,
) error {
	if len(a.flags.targetModels) > 0 {
		setModelSearchSpace(cfg, targetModelSearchSpace(a.flags.targetModels))
	}
	cfg.Goal = a.flags.goal
	if cfg.Goal == "" && !a.noPrompt {
		goal, err := promptOptimizeGoal(ctx, azdClient)
		if err != nil {
			return err
		}
		cfg.Goal = goal
	}
	if hasModelConfig(cfg.Options.OptimizationConfig) {
		return nil
	}
	reduceCost := cfg.Goal == optimize_api.GoalReduceCost
	if a.noPrompt {
		if reduceCost {
			return exterrors.Validation(exterrors.CodeInvalidParameter,
				"--goal reduce_cost requires at least one --target-model when prompts are disabled",
				"pass --target-model <deployment> (repeatable), or use --config with "+
					"agent_optimization_space.model_search_space")
		}
		return nil
	}
	if a.promptAgent && !reduceCost {
		return nil
	}
	currentModel := cfg.Agent.Model
	if a.promptAgent && azdClient != nil {
		// Prompt agents send no baseline model, so resolve the serving model only to exclude it from the picker.
		envValues, _ := promptEnvValues(ctx, azdClient, a.envName)
		currentModel = promptAgentServingModel(a.project, a.service, envValues)
	}
	return resolveOptimizeTargetModels(
		ctx, azdClient, cfg, a.envName, currentModel, reduceCost, a.deploymentsDiscoverable())
}

// promptAgentServingModel resolves a prompt agent's model deployment the same way deploy does.
// It returns an empty string when the model cannot be resolved.
func promptAgentServingModel(
	project *azdext.ProjectConfig,
	service *azdext.ServiceConfig,
	envValues map[string]string,
) string {
	if project == nil || service == nil {
		return ""
	}
	serviceDir, _ := paths.JoinAllowRoot(project.Path, service.RelativePath)
	definition, isPrompt, err := promptDefinitionForService(service, project.Path, serviceDir)
	if err != nil || !isPrompt {
		return ""
	}
	model, err := projectpkg.ResolvePromptAgentModel(
		definition.Model, service, project.GetServices(), project.Path, envValues)
	if err != nil {
		return ""
	}
	return model
}

// targetModelSearchSpace trims and de-duplicates --target-model values.
func targetModelSearchSpace(models []string) []string {
	var result []string
	for _, model := range models {
		model = strings.TrimSpace(model)
		if !slices.ContainsFunc(result, func(existing string) bool { return strings.EqualFold(existing, model) }) {
			result = append(result, model)
		}
	}
	return result
}

// setModelSearchSpace stores candidate serving models in the optimization settings.
func setModelSearchSpace(cfg *OptimizeConfig, models []string) {
	modelJSON, _ := json.Marshal(models)
	if cfg.Options.OptimizationConfig == nil {
		cfg.Options.OptimizationConfig = make(optconfig.OptimizationConfig)
	}
	cfg.Options.OptimizationConfig["model_search_space"] = modelJSON
}

// mergeAgentBaseline resolves the baseline agent config and merges missing
// fields (instruction, model, skills, tools) into the OptimizeConfig.
func mergeAgentBaseline(cfg *OptimizeConfig, agentProject string) {
	var existing *optconfig.Config
	if cfg.Agent.ConfigFile != "" {
		existing = &optconfig.Config{Agent: cfg.Agent}
	}
	agentCfg := resolveAgentConfig(existing, agentProject)
	if agentCfg == nil {
		return
	}
	cfg.Agent.ConfigFile = agentCfg.ConfigFile
	if cfg.Agent.Instruction.IsEmpty() && agentCfg.InstructionFile != "" {
		cfg.Agent.Instruction.File = agentCfg.InstructionFile
	}
	if cfg.Agent.Model == "" {
		cfg.Agent.Model = agentCfg.Model
	}
	if cfg.SkillDir == "" {
		cfg.SkillDir = agentCfg.SkillDir
	}
	if cfg.ToolsFile == "" {
		cfg.ToolsFile = agentCfg.ToolsFile
	}
}

// mergeRequestBaseline resolves a hosted agent's baseline from the local agent project, because the
// service cannot read a hosted agent's prompt, skills, or tools. Local values replace authored
// baseline_agent_configuration values; authored values fill only parts the local project lacks.
func (a *OptimizeAction) mergeRequestBaseline(ctx context.Context, cfg *OptimizeConfig, agentProject string) {
	authored := cfg.Request.OptimizationConfiguration.BaselineAgentConfiguration
	if authored == nil {
		authored = &optimize_api.BaselineAgentConfiguration{}
	}
	cfg.Agent.Model = ""
	cfg.Agent.Instruction = optconfig.InstructionRef{}
	mergeAgentBaseline(cfg, agentProject)
	if cfg.SkillDir == "" {
		cfg.SkillDir = localSkillDir(agentProject)
	}
	for _, path := range []*string{&cfg.Agent.Instruction.File, &cfg.SkillDir, &cfg.ToolsFile} {
		if *path != "" && !filepath.IsAbs(*path) {
			*path = filepath.Join(agentProject, *path)
		}
	}
	var replaced []string
	switch {
	case cfg.Agent.Model == "" && authored.CurrentModel != "":
		cfg.Agent.Model = authored.CurrentModel
	case cfg.Agent.Model == "":
		// The environment-wide default is only a fallback when neither baseline names a model.
		cfg.Agent.Model = a.environmentModel(ctx)
	case authored.CurrentModel != "" && authored.CurrentModel != cfg.Agent.Model:
		replaced = append(replaced, "current_model")
	}
	if cfg.Agent.Instruction.IsEmpty() {
		cfg.Agent.Instruction.Value = authored.SystemPrompt
	} else if authored.SystemPrompt != "" {
		//nolint:gosec // the instruction path comes from the local agent project baseline
		if local, err := os.ReadFile(cfg.Agent.Instruction.File); err == nil && string(local) != authored.SystemPrompt {
			replaced = append(replaced, "system_prompt")
		}
	}
	if cfg.SkillDir != "" && authored.Skills != nil {
		if local, err := loadSkillsFromDir(cfg.SkillDir); err == nil && !sameJSON(local, authored.Skills) {
			replaced = append(replaced, "skills")
		}
	}
	if cfg.ToolsFile != "" && authored.Tools != nil {
		if local, _, err := loadToolDefinitions(cfg.ToolsFile); err == nil && !sameJSON(local, authored.Tools) {
			replaced = append(replaced, "tools")
		}
	}
	if len(replaced) > 0 {
		a.warn("baseline_agent_configuration %s in the request file differ from the local agent project; "+
			"using the local values", strings.Join(replaced, ", "))
	}
}

// environmentModel returns the azd environment's default model deployment, if any.
func (a *OptimizeAction) environmentModel(ctx context.Context) string {
	if a.deployedModel != nil {
		return a.deployedModel(ctx)
	}
	azdClient, err := azdext.NewAzdClient()
	if err != nil {
		return ""
	}
	defer azdClient.Close()
	return getDeployedModelFromEnv(ctx, azdClient, a.envName)
}

// confirmAction asks a yes/no question that defaults to yes.
func (a *OptimizeAction) confirmAction(ctx context.Context, message string) (bool, error) {
	if a.confirm != nil {
		return a.confirm(ctx, message)
	}
	azdClient, err := azdext.NewAzdClient()
	if err != nil {
		return false, fmt.Errorf("creating azd client: %w", err)
	}
	defer azdClient.Close()
	resp, err := azdClient.Prompt().Confirm(ctx, &azdext.ConfirmRequest{
		Options: &azdext.ConfirmOptions{Message: message, DefaultValue: new(true)},
	})
	if err != nil {
		return false, err
	}
	return resp.GetValue(), nil
}

// confirmRequestAgentRetarget asks before optimizing the local agent in place of a different request target.
func (a *OptimizeAction) confirmRequestAgentRetarget(
	ctx context.Context,
	requested string,
	resolved *optimizeAgentContext,
) error {
	if a.noPrompt || a.flags.agent != "" || requested == resolved.agentName {
		return nil
	}
	ok, err := a.confirmAction(ctx, fmt.Sprintf(
		"Optimize the local agent %q instead of %q from the request file?", resolved.agentName, requested))
	if err != nil {
		return exterrors.FromPrompt(err, "failed to confirm the optimization target")
	}
	if !ok {
		return exterrors.Cancelled("optimization cancelled; update target_configuration.name in the request file, " +
			"or use --agent <service> to select a different agent service")
	}
	return nil
}

// localSkillDir returns the agent project's local skills directory, if any.
func localSkillDir(agentProject string) string {
	if agentProject == "" {
		return ""
	}
	for _, name := range []string{"skills", "skill"} {
		dir := filepath.Join(agentProject, name)
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
	}
	return ""
}

// warnLocalSkills reports that skill optimization ignores the local agent project's skills directory.
func (a *OptimizeAction) warnLocalSkills(agentProject string) {
	if dir := localSkillDir(agentProject); dir != "" {
		a.warn("skill optimization uses the Foundry skills referenced in the request file; local skills in %q "+
			"are not uploaded or updated. Published skill versions must be attached to the agent explicitly", dir)
	}
}

// sameJSON reports whether two values have identical JSON encodings.
func sameJSON(left, right any) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftJSON, rightJSON)
}

// submitJob builds the optimization request, submits the job, saves the
// baseline config once the service accepts it, and prints initial status.
func (a *OptimizeAction) submitJob(
	ctx context.Context,
	out io.Writer,
	endpoint string,
	cfg *OptimizeConfig,
	agentProject string,
) (*optimize_api.OptimizeResponse, *optimize_api.OptimizeClient, error) {
	// Resolve relative local dataset paths against the agent project directory
	// so configs with project-relative entries work regardless of the caller's
	// working directory.
	if agentProject != "" {
		if cfg.DatasetFile != "" && !filepath.IsAbs(cfg.DatasetFile) {
			cfg.DatasetFile = filepath.Join(agentProject, cfg.DatasetFile)
		}
		if cfg.Dataset.IsLocal() && !filepath.IsAbs(cfg.Dataset.LocalURI) {
			cfg.Dataset.LocalURI = filepath.Join(agentProject, cfg.Dataset.LocalURI)
		}
		if cfg.ValidationDataset.IsLocal() && !filepath.IsAbs(cfg.ValidationDataset.LocalURI) {
			cfg.ValidationDataset.LocalURI = filepath.Join(agentProject, cfg.ValidationDataset.LocalURI)
		}
	}

	requestConfig := optimizeRequestConfig(cfg, a.promptAgent)
	optimizeReq, warnings, err := requestConfig.ToRequest()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to build optimization request: %w", err)
	}
	client := a.client
	if client == nil {
		credential, err := newAgentCredential()
		if err != nil {
			return nil, nil, err
		}
		client = optimize_api.NewOptimizeClient(endpoint, credential)
	}

	for _, w := range warnings {
		fmt.Fprintf(out, "  warning: %s\n", w)
	}

	resp, err := client.StartOptimize(ctx, optimizeReq)
	if err != nil {
		// The service owns request validation, so surface its response as-is.
		if _, ok := errors.AsType[*azcore.ResponseError](err); ok || exterrors.IsCancellation(err) {
			return nil, nil, exterrors.ServiceFromAzure(err, exterrors.OpStartOptimize)
		}
		return nil, nil, fmt.Errorf(
			"failed to submit optimization job: %w\n\nCheck that the project endpoint is reachable", err)
	}

	// Save the baseline only for accepted jobs so a rejected request leaves no local state.
	// Only agent_optimization requests carry a baseline resolved from the local project.
	if agentProject != "" && !a.promptAgent && !cfg.isSkillOptimization() &&
		(cfg.Request == nil || cfg.Request.OptimizationConfiguration.Type == "agent_optimization") {
		if err := cfg.saveBaseline(agentProject, optimizeReq); err != nil {
			fmt.Fprintf(out, "  warning: failed to save baseline config: %s\n", err)
		} else {
			baselineMetaPath := optconfig.BaselineConfigRelPath()
			fmt.Fprintf(out, "  Baseline saved to %s\n", baselineMetaPath)
			if cfg.Agent.ConfigFile == "" {
				cfg.Agent.ConfigFile = baselineMetaPath
			}
		}
	}

	fmt.Fprintf(out, "  Job ID: %s\n", color.CyanString(optimizeTerminalText(resp.ID)))
	fmt.Fprintf(out, "  Status: %s\n", optimizeTerminalText(resp.Status))

	if cfg.Agent.Name != "" && !a.crossProject {
		printOptimizePortalLink(ctx, out, cfg.Agent.Name, resp.ID, a.envName)
	}
	fmt.Fprintln(out)

	// A job in another project must not replace the local environment's job tracking.
	if a.crossProject {
		fmt.Fprintf(out, "  Check status: azd ai agent optimize status %s --project-endpoint %s\n\n",
			optimizeTerminalText(resp.ID), endpoint)
		return resp, client, nil
	}
	agentKeyName := optimizeEnvKeyName(a.serviceName, cfg.Agent.Name)
	if cfg.isSkillOptimization() {
		agentKeyName = ""
	}
	saveLastOptimizeJobID(ctx, agentKeyName, resp.ID, a.envName)

	return resp, client, nil
}

func optimizeRequestConfig(cfg *OptimizeConfig, promptAgent bool) *OptimizeConfig {
	if !promptAgent || cfg.Request != nil {
		return cfg
	}

	requestConfig := *cfg
	requestConfig.Agent = cfg.Agent
	requestConfig.Agent.Model = ""
	requestConfig.Agent.Instruction = optconfig.InstructionRef{}
	requestConfig.SkillDir = ""
	requestConfig.ToolsFile = ""
	if cfg.Options != nil {
		options := *cfg.Options
		options.OptimizationConfig = maps.Clone(cfg.Options.OptimizationConfig)
		for _, key := range []string{"model", "system_prompt", "skills", "tools"} {
			delete(options.OptimizationConfig, key)
		}
		if len(options.OptimizationConfig) == 0 {
			options.OptimizationConfig = nil
		}
		requestConfig.Options = &options
	}

	return &requestConfig
}

// pollOptimizeJob polls the optimization job until it reaches a terminal state.
// While polling it renders a live-updating candidate results table that shows
// completed candidates, the candidate currently being evaluated, and any
// queued candidates. The table is redrawn in place on each poll tick.
func pollOptimizeJob(
	cmd *cobra.Command,
	client *optimize_api.OptimizeClient,
	pollInterval int,
	operationID string,
	envName string,
	evalLinks bool,
	jsonOutput bool,
) (*optimize_api.OptimizeJobStatus, error) {
	if jsonOutput {
		poller := &optimize_api.Poller{
			Client: client, OperationID: operationID,
			Interval: time.Duration(pollInterval) * time.Second,
		}
		return poller.PollUntilDone(cmd.Context())
	}
	out := cmd.OutOrStdout()
	ctx := cmd.Context()
	spinFrames := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	frameIdx := 0

	// Track how many candidate rows have already been printed so we only
	// append new rows when new candidates complete.
	printedCandidates := 0
	headerPrinted := false
	showCost := false
	hasStatusLine := false

	// Create azdClient once for eval URL lookups across all candidates.
	var (
		evalAzdClient   *azdext.AzdClient
		evalEnvResolved string
	)
	if !evalLinks {
		// Eval links resolve against the azd environment's project, not the job's project.
	} else if c, err := azdext.NewAzdClient(); err == nil {
		evalAzdClient = c
		if env := getExistingEnvironment(ctx, envName, c); env != nil {
			evalEnvResolved = env.Name
		}
	}

	poller := &optimize_api.Poller{
		Client:            client,
		OperationID:       operationID,
		Interval:          time.Duration(pollInterval) * time.Second,
		IncludeCandidates: true,
		OnProgress: func(status *optimize_api.OptimizeJobStatus) {
			spin := spinFrames[frameIdx%len(spinFrames)]
			frameIdx++
			candidates := status.Candidates()
			completed := make([]optimize_api.CandidateResult, 0, len(candidates))
			for _, candidate := range candidates {
				if candidate.Status == "completed" {
					completed = append(completed, candidate)
				}
			}
			candidates = completed
			if status.OptimizationConfiguration.Type == optimize_api.SkillOptimizationType {
				candidates = nil
			}

			// Erase the previous status line (spinner / "Evaluating…") so the
			// new candidate row or header takes its place.
			if hasStatusLine {
				fmt.Fprintf(out, "\033[1A\033[2K")
				hasStatusLine = false
			}

			// Print the table header once before the first candidate row.
			// Eval and Strategy columns are always shown during polling.
			if !headerPrinted && len(candidates) > 0 {
				headerPrinted = true
				showCost = status.OptimizationConfiguration.Goal == optimize_api.GoalReduceCost ||
					slices.ContainsFunc(candidates, func(c optimize_api.CandidateResult) bool {
						return c.CostPerTask() != nil
					})
				header, sep := candidateTableHeaderWithCost(true, showCost, true)
				fmt.Fprintln(out, header)
				fmt.Fprintln(out, sep)
			}

			bestName := ""
			if best := status.BestCandidate(); best != nil {
				bestName = best.Name
			}

			// Append rows for newly completed candidates. Eval URLs are
			// constructed per-candidate on the spot using the lazily
			// initialized azdClient.
			for i := printedCandidates; i < len(candidates); i++ {
				c := candidates[i]
				isBest := bestName != "" && c.Name == bestName
				evalCell := ""
				if c.Evaluation != nil && c.Evaluation.EvalID != "" &&
					c.Evaluation.EvalRunID != "" && evalAzdClient != nil {
					if url := buildEvalReportURL(ctx, evalAzdClient, evalEnvResolved,
						c.Evaluation.EvalID, c.Evaluation.EvalRunID); url != "" {
						evalCell = terminalHyperlink(url, "View")
					}
				}
				line := formatCandidateRowWithCost(
					candidateDisplayName(c.Name, isBest), c.Score(), c.CostPerTask(),
					evalCell, c.MutationKeys(), true, showCost, true)
				writeCandidateRow(out, line, isBest)
			}
			printedCandidates = len(candidates)

			// Print or update the in-progress status line. This single line
			// gets overwritten on the next tick.
			if !optimize_api.IsTerminal(status.Status) {
				var statusLine string
				statusLine = fmt.Sprintf("  %s %s", spin, optimizeTerminalText(status.Status))
				if status.ActivityProgress != nil {
					for _, activity := range status.ActivityProgress.Activities {
						if activity.Status == "in_progress" {
							statusLine += " · " + optimizeTerminalText(activity.Title)
						}
					}
				}
				if status.RunDurationMS > 0 {
					statusLine += fmt.Sprintf(" · %s elapsed", time.Duration(status.RunDurationMS)*time.Millisecond)
				}
				fmt.Fprintln(out, statusLine)
				hasStatusLine = true
			}
		},
	}

	finalStatus, err := poller.PollUntilDone(ctx)

	// Clean up the lazily initialized azdClient.
	if evalAzdClient != nil {
		evalAzdClient.Close()
	}

	if err != nil {
		return nil, fmt.Errorf("failed while polling optimization job: %w", err)
	}

	// Clear the last status line so the final results table prints cleanly.
	if hasStatusLine {
		fmt.Fprintf(out, "\033[1A\033[2K")
	}

	// Print total job duration from server timestamps.
	if finalStatus.CreatedAt != 0 && finalStatus.UpdatedAt != 0 && finalStatus.UpdatedAt > finalStatus.CreatedAt {
		duration := time.Duration(finalStatus.UpdatedAt-finalStatus.CreatedAt) * time.Second
		fmt.Fprintf(out, "\n  Total time: %s\n", duration)
	}

	return finalStatus, nil
}

// printOptimizeResults prints the optimization results table and next-step commands.
func printOptimizeResults(ctx context.Context, out io.Writer, status *optimize_api.OptimizeJobStatus, hasProject bool, envName string) {
	printOptimizeResultsForProject(ctx, out, status, hasProject, envName, "")
}

// printOptimizeResultsForProject prints results for a job submitted to projectEndpoint. A non-empty
// projectEndpoint means the job is in another project, so local eval links and apply hints are omitted.
func printOptimizeResultsForProject(
	ctx context.Context,
	out io.Writer,
	status *optimize_api.OptimizeJobStatus,
	hasProject bool,
	envName string,
	projectEndpoint string,
) {
	if status.Error != nil {
		fmt.Fprintf(out, "\n  %s %s\n", color.RedString("Error:"), optimizeTerminalText(status.Error.Message))
	}

	if len(status.Candidates()) == 0 {
		return
	}
	if status.OptimizationConfiguration.Type == optimize_api.SkillOptimizationType {
		for _, candidate := range status.Candidates() {
			printSkillOptimizeCandidate(out, status.ID, candidate)
		}
		return
	}

	bold := color.New(color.Bold)

	_, _ = bold.Fprintln(out, "\nResults:")
	// Resolve eval portal prefix once for building hyperlinks in the table.
	candidates := status.Candidates()
	var evalURLs map[string]string
	if projectEndpoint == "" {
		evalURLs = buildCandidateEvalURLs(ctx, candidates, envName)
	}
	hasEvalLinks := len(evalURLs) > 0

	best := status.BestCandidate()
	bestName := ""
	if best != nil {
		bestName = best.Name
	}

	// Show the Strategy column only when at least one candidate reports the
	// mutated agent attributes. It is placed last so it can grow freely.
	hasStrategy := false
	hasCost := false
	for _, c := range candidates {
		if len(c.MutationKeys()) > 0 {
			hasStrategy = true
		}
		if c.CostPerTask() != nil {
			hasCost = true
		}
	}

	header, sep := candidateTableHeaderWithCost(hasEvalLinks, hasCost, hasStrategy)
	fmt.Fprintln(out, header)
	fmt.Fprintln(out, sep)

	for _, c := range candidates {
		isBest := c.Name == bestName
		evalCell := ""
		if hasEvalLinks {
			if url, ok := evalURLs[c.Name]; ok {
				evalCell = terminalHyperlink(url, "View")
			}
		}
		line := formatCandidateRowWithCost(
			candidateDisplayName(c.Name, isBest), c.Score(), c.CostPerTask(),
			evalCell, c.MutationKeys(), hasEvalLinks, hasCost, hasStrategy)
		writeCandidateRow(out, line, isBest)
	}

	// Print candidate IDs for deploy
	hasIDs := false
	for _, c := range candidates {
		if c.CandidateID != "" {
			if !hasIDs {
				fmt.Fprintf(out, "\n  Candidate IDs:\n")
				hasIDs = true
			}
			marker := "  "
			if c.Name == bestName {
				marker = "★ "
			}
			fmt.Fprintf(out, "    %s%-20s %s\n", marker, c.Name, c.CandidateID)
		}
	}

	// Print next-step commands for best candidate
	if best != nil && best.CandidateID != "" {
		agentName := status.AgentName()
		if projectEndpoint != "" {
			fmt.Fprintf(out, "\n  Deploy the best candidate:\n")
			fmt.Fprintf(out, "    azd ai agent optimize deploy --candidate %s --agent %s --project-endpoint %s\n",
				best.CandidateID, agentName, projectEndpoint)
		} else if hasProject {
			fmt.Fprintf(out, "\n  Apply the best candidate locally, then deploy:\n")
			fmt.Fprintf(out, "    azd ai agent optimize apply --candidate %s\n", best.CandidateID)
			fmt.Fprintf(out, "    azd deploy\n")
		} else {
			fmt.Fprintf(out, "\n  Deploy the best candidate:\n")
			fmt.Fprintf(out, "    azd ai agent optimize deploy --candidate %s --agent %s\n",
				best.CandidateID, agentName)
		}
	}
	fmt.Fprintln(out)
}

// formatOptimizeStatus returns a colorized string for the given job status.
func formatOptimizeStatus(status string) string {
	switch status {
	case optimize_api.StatusSucceeded:
		return color.GreenString(status)
	case optimize_api.StatusFailed:
		return color.RedString(status)
	case optimize_api.StatusCancelled, optimize_api.StatusSkipped:
		return color.YellowString(status)
	case optimize_api.StatusInProgress:
		return color.CyanString(status)
	case optimize_api.StatusQueued:
		return color.BlueString(status)
	default:
		return status
	}
}

// truncateString truncates s to maxLen characters, appending "..." if trimmed.
func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return s[:maxLen]
	}
	return s[:maxLen-3] + "..."
}
