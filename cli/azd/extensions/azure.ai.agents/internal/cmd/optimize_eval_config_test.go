// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"azureaiagent/internal/pkg/agents/optimize_api"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

const gaOptimizationTestConfig = `{
	"display_name":"quality",
	"target_configuration":{"type":"foundry_agent","name":"deployed-agent","version":"4"},
	"optimization_model_configuration":{"model":"optimizer"},
	"optimization_configuration":{
		"type":"agent_optimization",
		"evaluation_configuration":{
			"training_set":{"type":"target_completion","source":{"type":"dataset_reference","name":"golden","version":"2"}},
			"evaluators":[{"name":"builtin.task_adherence","initialization_parameters":{"model":"judge"}}],
			"evaluation_model":{"model":"judge","sampling_params":{"temperature":0.25}},
			"max_concurrent_agent_runs":3
		},
		"candidate_search_configuration":{"max_candidates":7,"candidate_screening_data_sample_size":2},
		"agent_optimization_space":{"target_attributes":["instructions"]},
		"baseline_agent_configuration":{"system_prompt":"Explicit prompt","current_model":"baseline"}
	}
}`

func TestOptimizeGAConfigRoundTripAndAuthority(t *testing.T) {
	root := t.TempDir()
	configPath := writeTestFile(t, root, "optimization.json", gaOptimizationTestConfig)
	svc := optimizeTestDirectService(t, root)
	projectServer := &recordingProjectServer{
		projectPath: root, existing: map[string]*azdext.ServiceConfig{"assistant": svc},
	}
	envServer := &testEnvironmentServiceServer{
		environments: map[string]*azdext.Environment{"dev": {Name: "dev"}},
		values: map[string]map[string]string{
			"dev": {"AGENT_ASSISTANT_NAME": "deployed-agent", "AGENT_ASSISTANT_VERSION": "8"},
		},
	}
	t.Setenv("AZD_SERVER", newProjectRecorderServer(t, projectServer, envServer))
	action := &OptimizeAction{flags: &optimizeFlags{configFile: configPath}, envName: "dev", noPrompt: true}
	cfg, _, project, err := action.resolveConfig(t.Context())
	require.NoError(t, err)
	require.NoError(t, action.applyOverrides(t.Context(), cfg, project))
	request, _, err := cfg.ToRequest()
	require.NoError(t, err)
	data, err := json.Marshal(request)
	require.NoError(t, err)
	// The local agent project's deployed version replaces the authored pin; other settings survive.
	assert.JSONEq(t, strings.Replace(gaOptimizationTestConfig, `"version":"4"`, `"version":"8"`, 1), string(data),
		"authored nested settings must survive")
	require.Empty(t, envServer.setKeys)
}

func TestOptimizeRequestFileResolvesLocalAgent(t *testing.T) {
	for _, tt := range []struct {
		name, requestAgent, agentFlag, helperName, wantService, wantName, wantVersion, wantWarning, wantErr string
	}{
		{name: "matches deployed agent name", requestAgent: "helper-agent",
			wantService: "helper", wantName: "helper-agent", wantVersion: "4"},
		{name: "ambiguous deployed agent name needs a selection", requestAgent: "deployed-agent",
			helperName: "deployed-agent", wantErr: "Use --agent <service>"},
		{name: "version pin follows local deployment", requestAgent: "deployed-agent",
			wantService: "assistant", wantName: "deployed-agent", wantVersion: "8",
			wantWarning: `pins version "4" of agent "deployed-agent"`},
		{name: "agent flag wins", requestAgent: "remote-agent", agentFlag: "assistant",
			wantService: "assistant", wantName: "deployed-agent", wantVersion: "8",
			wantWarning: `--agent selects agent "deployed-agent"; ignoring target_configuration.name "remote-agent"`},
		{name: "unmatched agent needs a selection", requestAgent: "remote-agent",
			wantErr: "Use --agent <service>"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			config := strings.Replace(gaOptimizationTestConfig, `"deployed-agent"`, `"`+tt.requestAgent+`"`, 1)
			configPath := writeTestFile(t, root, "optimization.json", config)
			assistant := optimizeTestDirectService(t, root)
			helper := optimizeTestDirectService(t, root)
			helper.Name = "helper"
			if tt.helperName == "" {
				tt.helperName = "helper-agent"
			}
			projectServer := &recordingProjectServer{
				projectPath: root, existing: map[string]*azdext.ServiceConfig{"assistant": assistant, "helper": helper},
			}
			envServer := &testEnvironmentServiceServer{
				environments: map[string]*azdext.Environment{"dev": {Name: "dev"}},
				values: map[string]map[string]string{"dev": {
					"AGENT_ASSISTANT_NAME": "deployed-agent", "AGENT_ASSISTANT_VERSION": "8",
					"AGENT_HELPER_NAME": tt.helperName, "AGENT_HELPER_VERSION": "4",
				}},
			}
			t.Setenv("AZD_SERVER", newProjectRecorderServer(t, projectServer, envServer))
			var notices bytes.Buffer
			action := &OptimizeAction{
				flags:   &optimizeFlags{configFile: configPath, agent: tt.agentFlag},
				envName: "dev", noPrompt: true, noticeWriter: &notices,
			}

			cfg, _, project, err := action.resolveConfig(t.Context())
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, root, project)
			assert.Equal(t, tt.wantService, action.serviceName)
			assert.Equal(t, tt.wantName, cfg.Agent.Name)
			assert.Equal(t, tt.wantVersion, cfg.Agent.Version)
			if tt.wantWarning == "" {
				assert.Empty(t, notices.String())
			} else {
				assert.Contains(t, notices.String(), tt.wantWarning)
			}
		})
	}
}

func TestOptimizeGAConfigOmittedOptions(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name          string
		search        *optimize_api.CandidateSearchConfiguration
		maxCandidates int
	}{
		{name: "omitted objects"},
		{name: "empty search", search: &optimize_api.CandidateSearchConfiguration{}},
		{
			name: "screening only",
			search: &optimize_api.CandidateSearchConfiguration{
				CandidateScreeningDataSampleSize: new(2),
			},
		},
		{name: "explicit default value", maxCandidates: 5},
		{
			name: "explicit override",
			search: &optimize_api.CandidateSearchConfiguration{
				MaxCandidates: new(7), CandidateScreeningDataSampleSize: new(2),
			},
			maxCandidates: 3,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var expected optimize_api.OptimizeRequest
			require.NoError(t, json.Unmarshal([]byte(gaOptimizationTestConfig), &expected))
			expected.OptimizationConfiguration.CandidateSearchConfiguration = tt.search
			expected.OptimizationConfiguration.AgentOptimizationSpace = nil
			authored, err := json.Marshal(expected)
			require.NoError(t, err)
			path := writeTestFile(t, t.TempDir(), "optimization.json", string(authored))
			cfg, err := LoadOptimizeConfig(path)
			require.NoError(t, err)
			action := &OptimizeAction{
				flags: &optimizeFlags{maxCandidates: tt.maxCandidates}, noPrompt: true,
			}

			require.NoError(t, action.applyOverrides(t.Context(), cfg, ""))
			request, warnings, err := cfg.ToRequest()
			require.NoError(t, err)
			assert.Empty(t, warnings)
			if tt.maxCandidates != 0 {
				search := optimize_api.CandidateSearchConfiguration{}
				if tt.search != nil {
					search = *tt.search
				}
				search.MaxCandidates = new(tt.maxCandidates)
				expected.OptimizationConfiguration.CandidateSearchConfiguration = &search
			}
			// The service requires both objects for agent_optimization, so empty ones are sent.
			expectedConfig := &expected.OptimizationConfiguration
			if expectedConfig.CandidateSearchConfiguration == nil {
				expectedConfig.CandidateSearchConfiguration = &optimize_api.CandidateSearchConfiguration{}
			}
			expectedConfig.AgentOptimizationSpace = &optimize_api.OptimizationSpace{}
			expectedJSON, err := json.Marshal(expected)
			require.NoError(t, err)
			actual, err := json.Marshal(request)
			require.NoError(t, err)
			assert.JSONEq(t, string(expectedJSON), string(actual))
			original, err := json.Marshal(cfg.Request)
			require.NoError(t, err)
			assert.JSONEq(t, string(authored), string(original), "conversion must not mutate the authored request")
		})
	}
}

func TestDefaultOptimizeConfigSendsRequiredObjects(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		max        *int
		settings   map[string]json.RawMessage
		wantSearch string
		wantSpace  string
	}{
		{name: "unspecified"},
		{name: "explicit candidate limit", max: new(5), wantSearch: `{"max_candidates":5}`},
		{
			name:      "explicit attributes",
			settings:  map[string]json.RawMessage{"target_attributes": json.RawMessage(`["tools"]`)},
			wantSpace: `{"target_attributes":["tools"]}`,
		},
		{
			name:      "explicit empty attributes",
			settings:  map[string]json.RawMessage{"target_attributes": json.RawMessage(`[]`)},
			wantSpace: `{"target_attributes":[]}`,
		},
		{
			name:      "models without default attributes",
			settings:  map[string]json.RawMessage{"model_search_space": json.RawMessage(`["alternative"]`)},
			wantSpace: `{"model_search_space":["alternative"]}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := defaultOptimizeConfig("agent")
			assert.Nil(t, cfg.Options.MaxCandidates)
			cfg.Options.MaxCandidates = tt.max
			cfg.Options.OptimizationConfig = tt.settings
			request, _, err := cfg.ToRequest()
			require.NoError(t, err)
			data, err := json.Marshal(request.OptimizationConfiguration)
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &fields))
			for key, expected := range map[string]string{
				"candidate_search_configuration": tt.wantSearch, "agent_optimization_space": tt.wantSpace,
			} {
				if expected == "" {
					expected = "{}"
				}
				require.Contains(t, fields, key)
				assert.JSONEq(t, expected, string(fields[key]))
			}
		})
	}
}

func TestOptimizeConfigDerivesConfirmedTargetAttributes(t *testing.T) {
	t.Parallel()
	skills := json.RawMessage(`[{"name":"help","description":"Help","body":"Be helpful"}]`)
	tools := json.RawMessage(`[{"type":"function","function":{"name":"lookup"}}]`)
	for _, tt := range []struct {
		name        string
		derive      bool
		instruction string
		settings    map[string]json.RawMessage
		want        string
	}{
		{name: "auto when not confirmed", instruction: "Be precise", want: `{}`},
		{name: "instructions only", derive: true, instruction: "Be precise",
			want: `{"target_attributes":["instructions"]}`},
		{name: "blank instructions are not targeted", derive: true, instruction: "  ",
			settings: map[string]json.RawMessage{"skills": skills},
			want:     `{"target_attributes":["skills"]}`},
		{
			name: "all confirmed parts", derive: true, instruction: "Be precise",
			settings: map[string]json.RawMessage{
				"skills": skills, "tools": tools, "model_search_space": json.RawMessage(`["small"]`),
			},
			want: `{"target_attributes":["instructions","skills","tools","model"],"model_search_space":["small"]}`,
		},
		{name: "explicit attributes win", derive: true, instruction: "Be precise",
			settings: map[string]json.RawMessage{"target_attributes": json.RawMessage(`["instructions"]`),
				"tools": tools},
			want: `{"target_attributes":["instructions"]}`},
		{name: "nothing to target stays auto", derive: true, want: `{}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := defaultOptimizeConfig("agent")
			cfg.DeriveTargetAttributes = tt.derive
			cfg.Agent.Instruction.Value = tt.instruction
			cfg.Options.OptimizationConfig = tt.settings
			request, _, err := cfg.ToRequest()
			require.NoError(t, err)
			actual, err := json.Marshal(request.OptimizationConfiguration.AgentOptimizationSpace)
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(actual))
		})
	}
}

func TestOptimizeGAConfigRejectsUnknownFields(t *testing.T) {
	t.Parallel()
	for _, config := range []string{
		strings.Replace(gaOptimizationTestConfig, `"display_name":`, `"unsupported":true,"display_name":`, 1),
		strings.Replace(gaOptimizationTestConfig, `"temperature":0.25`, `"unsupported":true`, 1),
	} {
		path := writeTestFile(t, t.TempDir(), "optimization.json", config)
		_, err := LoadOptimizeConfig(path)
		require.ErrorContains(t, err, "unknown field")
	}
}

func TestOptimizeGAConfigPreservesRawTestCases(t *testing.T) {
	t.Parallel()
	row := `{"query":"question","id":9007199254740993,"candidate_response":"Synthetic answer","metadata":{"extra":true}}`
	config := strings.Replace(gaOptimizationTestConfig, `"type":"dataset_reference","name":"golden","version":"2"`,
		`"type":"inline","test_cases":[`+row+`]`, 1)
	path := writeTestFile(t, t.TempDir(), "optimization.json", config)
	cfg, err := LoadOptimizeConfig(path)
	require.NoError(t, err)
	request, warnings, err := cfg.ToRequest()
	require.NoError(t, err)
	assert.Empty(t, warnings)
	cases := request.OptimizationConfiguration.EvaluationConfiguration.TrainingSet.Source.TestCases
	require.Len(t, cases, 1)
	assert.JSONEq(t, row, string(cases[0]))
	serialized, err := json.Marshal(request)
	require.NoError(t, err)
	assert.JSONEq(t, config, string(serialized))
	assert.Contains(t, string(serialized), `"id":9007199254740993`)
}

func TestOptimizeGAConfigPreservesGenerationJobIDs(t *testing.T) {
	t.Parallel()
	config := strings.NewReplacer(
		`"training_set":{"type":"target_completion","source":{"type":"dataset_reference","name":"golden","version":"2"}}`,
		`"training_set":{"type":"user_conversation_simulation",`+
			`"source":{"type":"dataset_reference","name":"golden","version":"2","data_generation_job_id":"datagen-1"},`+
			`"default_simulation_configuration":{"max_num_turns":4}}`,
		`"initialization_parameters":{"model":"judge"}}`,
		`"initialization_parameters":{"model":"judge"},"evaluator_generation_job_id":"evalgen-1"}`,
	).Replace(gaOptimizationTestConfig)
	path := writeTestFile(t, t.TempDir(), "optimization.json", config)
	cfg, err := LoadOptimizeConfig(path)
	require.NoError(t, err)
	request, _, err := cfg.ToRequest()
	require.NoError(t, err)
	serialized, err := json.Marshal(request)
	require.NoError(t, err)
	assert.JSONEq(t, config, string(serialized))
}

func TestOptimizeReusesEvalFileRefs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	evalsDir := filepath.Join(root, "custom", "evaluations")
	dataDir := filepath.Join(evalsDir, "datasets")
	require.NoError(t, os.MkdirAll(dataDir, 0o700))
	rows := "{\"id\":1,\"description\":\"Test objective\",\"query\":\"first\"," +
		"\"candidate_response\":\"Synthetic answer\"}\n" +
		"{\"id\":2,\"query\":\"second\",\"ground_truth\":\"Verified answer\"}\n"
	dataset := writeTestFile(t, dataDir, "rows.jsonl", rows)
	writeTestFile(t, dataDir, "declaration.yaml", "name: golden\nfile: ./rows.jsonl\nversion: '3'\n")
	path := writeTestFile(t, evalsDir, "nightly.yaml", `
datasets:
  - $ref: ./datasets/declaration.yaml
evaluators:
  - name: quality
    version: "6"
    definition: {type: rubric, dimensions: []}
evals:
  - name: nightly
    dataset: golden
    maxSamples: 1
    evaluationLevel: turn
    target: {type: agent, name: assistant}
    evaluators:
      - evaluator: quality
        initializationParameters: {model: judge, threshold: 0.5}
`)
	cfg, err := readOptimizeEvalConfig(path)
	require.NoError(t, err)
	require.Len(t, cfg.Datasets, 1)
	assert.Equal(t, dataset, cfg.Datasets[0].File)
	choices, err := optimizeEvalChoices(cfg, path, "nightly", "deployed-agent", "assistant")
	require.NoError(t, err)
	require.Len(t, choices, 1)
	resolved, err := optimizeConfigFromEval(choices[0], "deployed-agent", "8", "")
	require.NoError(t, err)
	resolved.Options.OptimizationModel = "optimizer"
	request, warnings, err := resolved.ToRequest()
	require.NoError(t, err)
	assert.Empty(t, warnings)
	evaluation := request.OptimizationConfiguration.EvaluationConfiguration
	// The service requires both objects for agent_optimization; empty objects keep service defaults.
	assert.Equal(t, &optimize_api.CandidateSearchConfiguration{},
		request.OptimizationConfiguration.CandidateSearchConfiguration)
	assert.Equal(t, &optimize_api.OptimizationSpace{}, request.OptimizationConfiguration.AgentOptimizationSpace)
	require.Len(t, evaluation.TrainingSet.Source.TestCases, 1)
	assert.JSONEq(t, strings.Split(rows, "\n")[0], string(evaluation.TrainingSet.Source.TestCases[0]))
	assert.Equal(t, "6", evaluation.Evaluators[0].Version)
	assert.Equal(t, 0.5, evaluation.Evaluators[0].InitializationParameters["threshold"])
	assert.Equal(t, "judge", evaluation.EvaluationModel.Model)
	assert.Equal(t, "8", request.TargetConfiguration.Version)
	serialized, err := json.Marshal(request)
	require.NoError(t, err)
	assert.Contains(t, string(serialized), `"candidate_response":"Synthetic answer"`)
	assert.NotContains(t, string(serialized), "Verified answer", "maxSamples must limit the submitted rows")
	content, err := os.ReadFile(dataset)
	require.NoError(t, err)
	assert.Equal(t, rows, string(content))

	properties, err := structpb.NewStruct(map[string]any{
		"$ref": filepath.Join("custom", "evaluations", "nightly.yaml"),
	})
	require.NoError(t, err)
	project := &azdext.ProjectConfig{Path: root, Services: map[string]*azdext.ServiceConfig{
		"evals": {Host: "azure.ai.eval", AdditionalProperties: properties},
	}}
	projectChoices, err := projectOptimizeEvalChoices(project, "nightly", "deployed-agent", "assistant")
	require.NoError(t, err)
	require.Len(t, projectChoices, 1)
	assert.Equal(t, dataset, projectChoices[0].config.Datasets[0].File)
}

func TestOptimizeEvalUnsupportedInputs(t *testing.T) {
	t.Parallel()
	for _, extra := range []string{
		"source: {}",
		"simulation: {}",
		"evaluationLevel: conversation",
		"evaluation_level: turn",
		"evaluators: [{evaluator: quality, dataMapping: {query: other}}]",
	} {
		t.Run(extra, func(t *testing.T) {
			path := writeTestFile(t, t.TempDir(), "azure.eval.yaml", `
datasets: [{name: golden, version: "2"}]
evals:
  - name: nightly
    dataset: golden
    target: {type: agent, name: assistant}
    `+extra+"\n")
			cfg, err := readOptimizeEvalConfig(path)
			if strings.Contains(extra, "evaluation_level") {
				require.ErrorContains(t, err, "evaluation_level")
				return
			}
			require.NoError(t, err)
			choices, err := optimizeEvalChoices(cfg, path, "", "assistant", "")
			require.NoError(t, err)
			require.Len(t, choices, 1)
			_, err = optimizeConfigFromEval(choices[0], "assistant", "", "judge")
			require.Error(t, err)
		})
	}
}

func TestOptimizeEvalDatasetAndJudgeResolution(t *testing.T) {
	t.Parallel()
	path := writeTestFile(t, t.TempDir(), "azure.eval.yaml", `
datasets: [{name: golden, version: "2"}]
evals:
  - name: nightly
    dataset: golden
    target: {type: agent, name: assistant}
    evaluators:
      - evaluator: builtin.coherence
        initializationParameters: {model: first}
      - evaluator: builtin.relevance
        version: "3"
        initializationParameters: {model: second, deployment_name: second}
`)
	cfg, err := readOptimizeEvalConfig(path)
	require.NoError(t, err)
	choices, err := optimizeEvalChoices(cfg, path, "", "assistant", "")
	require.NoError(t, err)
	require.Len(t, choices, 1)
	_, err = optimizeConfigFromEval(choices[0], "assistant", "", "")
	require.ErrorContains(t, err, "multiple judge models")
	resolved, err := optimizeConfigFromEval(choices[0], "assistant", "", "override")
	require.NoError(t, err)
	assert.Equal(t, "override", resolved.Evaluators[1].InitializationParameters["deployment_name"])
	assert.Equal(t, "second", choices[0].eval.Evaluators[1].InitializationParameters["model"],
		"do not mutate authored config")
	request, _, err := resolved.ToRequest()
	require.NoError(t, err)
	assert.Equal(t, "2", request.OptimizationConfiguration.EvaluationConfiguration.TrainingSet.Source.Version)
	assert.Equal(t, "3", request.OptimizationConfiguration.EvaluationConfiguration.Evaluators[1].Version)
	resolved.MaxSamples = 1
	_, _, err = resolved.ToRequest()
	require.ErrorContains(t, err, "maxSamples requires a local dataset")
}

func TestOptimizeEvalJudgeModelAliases(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		parameters []string
		override   string
		wantError  string
	}{
		{name: "model", parameters: []string{"{model: judge}"}},
		{name: "deployment name", parameters: []string{"{deployment_name: judge}"}},
		{name: "matching aliases", parameters: []string{"{model: judge, deployment_name: judge}"}},
		{name: "mixed aliases", parameters: []string{"{model: judge}", "{deployment_name: judge}"}},
		{
			name: "conflicting evaluators", parameters: []string{"{model: first}", "{deployment_name: second}"},
			wantError: "multiple judge models",
		},
		{
			name: "conflicting aliases", parameters: []string{"{model: first, deployment_name: second}"},
			wantError: "multiple judge models",
		},
		{
			name: "override conflicts", parameters: []string{"{model: first}", "{deployment_name: second}"},
			override: "override",
		},
		{
			name: "override both aliases", parameters: []string{"{model: first, deployment_name: second}"},
			override: "override",
		},
		{
			name: "empty deployment", parameters: []string{"{deployment_name: ''}"},
			wantError: "initializationParameters.deployment_name must be non-empty",
		},
		{
			name: "invalid deployment type", parameters: []string{"{deployment_name: 42}"},
			wantError: "initializationParameters.deployment_name must be non-empty",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var config strings.Builder
			config.WriteString("datasets: [{name: golden, version: '2'}]\n" +
				"evals:\n  - name: nightly\n    dataset: golden\n" +
				"    target: {type: agent, name: assistant}\n    evaluators:\n")
			for _, parameters := range tt.parameters {
				config.WriteString("      - evaluator: builtin.coherence\n        initializationParameters: " +
					parameters + "\n")
			}
			path := writeTestFile(t, t.TempDir(), "azure.eval.yaml", config.String())
			declared, err := readOptimizeEvalConfig(path)
			require.NoError(t, err)
			choices, err := optimizeEvalChoices(declared, path, "", "assistant", "")
			require.NoError(t, err)
			require.Len(t, choices, 1)
			original, err := json.Marshal(choices[0].eval)
			require.NoError(t, err)

			cfg, err := optimizeConfigFromEval(choices[0], "assistant", "", tt.override)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
			model := "judge"
			if tt.override != "" {
				model = tt.override
			}
			assert.Equal(t, model, cfg.Options.EvalModel)
			cfg.Options.OptimizationModel = "optimizer"
			require.NoError(t, cfg.Validate())
			request, _, err := cfg.ToRequest()
			require.NoError(t, err)
			evaluation := request.OptimizationConfiguration.EvaluationConfiguration
			assert.Equal(t, model, evaluation.EvaluationModel.Model)
			for _, evaluator := range evaluation.Evaluators {
				for _, key := range []string{"model", "deployment_name"} {
					if value, exists := evaluator.InitializationParameters[key]; exists {
						assert.Equal(t, model, value)
					}
				}
			}
			unchanged, err := json.Marshal(choices[0].eval)
			require.NoError(t, err)
			assert.JSONEq(t, string(original), string(unchanged), "model overrides must not mutate authored config")
		})
	}
}

func TestOptimizeEvalRelativeFileUsesDeclaringDirectory(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	require.NoError(t, os.Mkdir(filepath.Join(root, "evals"), 0o700))
	dataset := writeTestFile(t, filepath.Join(root, "evals"), "data.jsonl", "{\"query\":\"hi\"}\n")
	writeTestFile(t, filepath.Join(root, "evals"), "azure.eval.yaml",
		"datasets: [{name: golden, file: ./data.jsonl}]\n")
	cfg, err := readOptimizeEvalConfig(filepath.Join("evals", "azure.eval.yaml"))
	require.NoError(t, err)
	require.Len(t, cfg.Datasets, 1)
	assert.Equal(t, dataset, cfg.Datasets[0].File)
}

func TestOptimizeRejectsInvalidExplicitFlagsBeforeResolution(t *testing.T) {
	t.Setenv("AZD_SERVER", "")
	promptPath := writeTestFile(t, t.TempDir(), "prompt.json", `{
		"target_configuration":{"type":"foundry_agent","name":"a"},
		"optimization_model_configuration":{"model":"optimizer"},
		"optimization_configuration":{"type":"prompt_optimization",
			"context":[{"type":"steering_prompt","prompt":"Be concise"}]}
	}`)
	tests := [][]string{
		{"--config="}, {"--eval-config="}, {"--eval="}, {"--agent="}, {"--dataset="}, {"--evaluator="},
		{"--max-candidates=0"}, {"--poll-interval=0"},
		{"--config", promptPath, "--eval", "nightly"}, {"a", "--agent", "b"},
		{"--config", promptPath, "--dataset", "golden:2"},
	}
	for _, args := range tests {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cmd := newOptimizeCommand(&azdext.ExtensionContext{NoPrompt: true})
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(&output)
			cmd.SetArgs(args)
			err := cmd.Execute()
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "credential")
			assert.Contains(t, err.Error(), "--")
			assert.NotContains(t, output.String(), "Optimizing agent")
		})
	}
	cfg, err := LoadOptimizeConfig(promptPath)
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	request, _, err := cfg.ToRequest()
	require.NoError(t, err)
	assert.Nil(t, request.OptimizationConfiguration.EvaluationConfiguration)
	require.NotNil(t, request.OptimizationConfiguration.Context[0].Prompt)
	assert.Equal(t, "Be concise", *request.OptimizationConfiguration.Context[0].Prompt)
}

func TestOptimizePromptConfigDefersRequestValidationToServer(t *testing.T) {
	t.Parallel()
	request := &optimize_api.OptimizeRequest{
		TargetConfiguration:            &optimize_api.AgentIdentifier{Type: "foundry_agent", Name: "agent"},
		OptimizationModelConfiguration: optimize_api.ModelConfiguration{Model: "optimizer"},
		OptimizationConfiguration: optimize_api.OptimizationConfiguration{
			Type:                    "prompt_optimization",
			EvaluationConfiguration: &optimize_api.EvaluationConfiguration{},
			Context:                 []optimize_api.OptimizationContext{},
		},
	}
	cfg := optimizeConfigFromRequest(request)

	require.NoError(t, cfg.Validate())
	actual, _, err := cfg.ToRequest()
	require.NoError(t, err)
	assert.Equal(t, request.OptimizationConfiguration, actual.OptimizationConfiguration)
}

func TestOptimizeEvalDoesNotDiscoverLegacyConfig(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "eval.yaml", "invalid: [")
	svc := optimizeTestDirectService(t, root)
	server := &recordingProjectServer{projectPath: root, existing: map[string]*azdext.ServiceConfig{"assistant": svc}}
	env := &testEnvironmentServiceServer{
		environments: map[string]*azdext.Environment{"dev": {Name: "dev"}},
		values: map[string]map[string]string{
			"dev": {"AGENT_ASSISTANT_NAME": "deployed-agent", "AGENT_ASSISTANT_VERSION": "2"},
		},
	}
	t.Setenv("AZD_SERVER", newProjectRecorderServer(t, server, env))
	action := &OptimizeAction{flags: &optimizeFlags{}, noPrompt: true, envName: "dev"}
	cfg, source, _, err := action.resolveConfig(t.Context())
	require.NoError(t, err)
	assert.Empty(t, source)
	assert.Equal(t, "deployed-agent", cfg.Agent.Name)
	assert.Nil(t, cfg.Dataset)
	assert.Nil(t, cfg.TrainingSet)
}

func TestOptimizeMultipleEvalServicesRespectTargetAndSelector(t *testing.T) {
	root := t.TempDir()
	agent := optimizeTestDirectService(t, root)
	makeEvalService := func(target string, names ...string) *azdext.ServiceConfig {
		t.Helper()
		evals := make([]any, 0, len(names))
		for _, name := range names {
			evals = append(evals, map[string]any{
				"name": name, "dataset": "golden",
				"target": map[string]any{"type": "agent", "name": target},
				"evaluators": []any{map[string]any{
					"evaluator":                "builtin.task_adherence",
					"initializationParameters": map[string]any{"model": "judge"},
				}},
			})
		}
		properties, err := structpb.NewStruct(map[string]any{
			"datasets": []any{map[string]any{"name": "golden", "version": "2"}},
			"evals":    evals,
		})
		require.NoError(t, err)
		return &azdext.ServiceConfig{Host: "azure.ai.eval", AdditionalProperties: properties}
	}
	services := map[string]*azdext.ServiceConfig{
		"assistant":        agent,
		"a-other-evals":    makeEvalService("unrelated-agent", "quality"),
		"z-matching-evals": makeEvalService("assistant", "quality", "smoke"),
	}
	server := &recordingProjectServer{projectPath: root, existing: services}
	env := &testEnvironmentServiceServer{
		environments: map[string]*azdext.Environment{"dev": {Name: "dev"}},
		values: map[string]map[string]string{
			"dev": {"AGENT_ASSISTANT_NAME": "deployed-agent", "AGENT_ASSISTANT_VERSION": "2"},
		},
	}
	t.Setenv("AZD_SERVER", newProjectRecorderServer(t, server, env))
	action := &OptimizeAction{flags: &optimizeFlags{}, noPrompt: true, envName: "dev"}
	_, _, _, err := action.resolveConfig(t.Context())
	require.ErrorContains(t, err, "multiple evaluations match")
	action.flags.evalName = "quality"
	cfg, source, _, err := action.resolveConfig(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "z-matching-evals/quality", source)
	assert.Equal(t, "quality", cfg.Name)
	assert.Equal(t, "deployed-agent", cfg.Agent.Name)
}

func TestOptimizeRequestFileConfirmsAgentRetarget(t *testing.T) {
	for _, tt := range []struct {
		name, requestAgent, agentFlag string
		noPrompt, answer              bool
		confirmErr                    error
		wantPrompt                    bool
		wantErr                       string
	}{
		{name: "confirmed", requestAgent: "remote-agent", answer: true, wantPrompt: true},
		{name: "declined", requestAgent: "remote-agent", wantPrompt: true, wantErr: "optimization cancelled"},
		{name: "prompt failure", requestAgent: "remote-agent", wantPrompt: true,
			confirmErr: errors.New("boom"), wantErr: "failed to confirm the optimization target"},
		{name: "no prompt keeps warning only", requestAgent: "remote-agent", noPrompt: true},
		{name: "agent flag is explicit", requestAgent: "remote-agent", agentFlag: "assistant"},
		{name: "matching agent", requestAgent: "deployed-agent"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			config := strings.Replace(gaOptimizationTestConfig, `"deployed-agent"`, `"`+tt.requestAgent+`"`, 1)
			configPath := writeTestFile(t, root, "optimization.json", config)
			projectServer := &recordingProjectServer{projectPath: root,
				existing: map[string]*azdext.ServiceConfig{"assistant": optimizeTestDirectService(t, root)}}
			envServer := &testEnvironmentServiceServer{
				environments: map[string]*azdext.Environment{"dev": {Name: "dev"}},
				values: map[string]map[string]string{"dev": {
					"AGENT_ASSISTANT_NAME": "deployed-agent", "AGENT_ASSISTANT_VERSION": "8",
				}},
			}
			t.Setenv("AZD_SERVER", newProjectRecorderServer(t, projectServer, envServer))
			prompted := false
			action := &OptimizeAction{
				flags:   &optimizeFlags{configFile: configPath, agent: tt.agentFlag},
				envName: "dev", noPrompt: tt.noPrompt, noticeWriter: &bytes.Buffer{},
				confirm: func(_ context.Context, message string) (bool, error) {
					prompted = true
					assert.Contains(t, message, `"deployed-agent" instead of "remote-agent"`)
					return tt.answer, tt.confirmErr
				},
			}

			cfg, _, _, err := action.resolveConfig(t.Context())
			assert.Equal(t, tt.wantPrompt, prompted)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "deployed-agent", cfg.Agent.Name)
		})
	}
}

func TestOptimizeRequestFileCrossProject(t *testing.T) {
	const envEndpoint = "https://local.services.ai.azure.com/api/projects/dev"
	for _, tt := range []struct {
		name, projectEndpoint, agentFlag string
		noConfig                         bool
		wantCross                        bool
		wantVersion, wantErr             string
	}{
		{name: "same project resolves the local agent", projectEndpoint: strings.ToUpper(envEndpoint) + "/",
			wantVersion: "8"},
		{name: "other project keeps the authored request",
			projectEndpoint: "https://other.services.ai.azure.com/api/projects/prod", wantCross: true, wantVersion: "4"},
		//nolint:gosec // G101: fake URL credentials are used only to verify the endpoint is not echoed.
		{name: "other project rejects --agent", agentFlag: "assistant",
			projectEndpoint: "https://user:secret@other.services.ai.azure.com/api/projects/prod?sig=token",
			wantCross:       true, wantErr: "targets a different Foundry project"},
		{name: "other project rejects the local agent flow", noConfig: true,
			projectEndpoint: "https://other.services.ai.azure.com/api/projects/prod", wantCross: true,
			wantErr: "optimizing without --config uses the local agent"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			configPath := writeTestFile(t, root, "optimization.json", gaOptimizationTestConfig)
			projectServer := &recordingProjectServer{projectPath: root,
				existing: map[string]*azdext.ServiceConfig{"assistant": optimizeTestDirectService(t, root)}}
			envServer := &testEnvironmentServiceServer{
				environments: map[string]*azdext.Environment{"dev": {Name: "dev"}},
				values: map[string]map[string]string{"dev": {
					"FOUNDRY_PROJECT_ENDPOINT": envEndpoint,
					"AGENT_ASSISTANT_NAME":     "deployed-agent", "AGENT_ASSISTANT_VERSION": "8",
				}},
			}
			t.Setenv("AZD_SERVER", newProjectRecorderServer(t, projectServer, envServer))
			flags := &optimizeFlags{configFile: configPath, agent: tt.agentFlag}
			if tt.noConfig {
				flags.configFile = ""
			}
			flags.projectEndpoint = tt.projectEndpoint
			action := &OptimizeAction{flags: flags, envName: "dev", noPrompt: true, noticeWriter: &bytes.Buffer{}}

			action.detectCrossProject(t.Context())
			assert.Equal(t, tt.wantCross, action.crossProject)
			cfg, _, project, err := action.resolveConfig(t.Context())
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				for _, secret := range []string{"secret", "sig=", envEndpoint} {
					assert.NotContains(t, err.Error(), secret, "endpoints must not be echoed")
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "deployed-agent", cfg.Agent.Name)
			assert.Equal(t, tt.wantVersion, cfg.Agent.Version)
			if !tt.wantCross {
				assert.Equal(t, root, project)
				return
			}
			assert.Empty(t, project)

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"id":"job-1","status":"queued"}`))
			}))
			defer server.Close()
			action.client = newTestOptimizeClient(server.URL)
			var out bytes.Buffer
			_, _, err = action.submitJob(t.Context(), &out, server.URL, cfg, project)
			require.NoError(t, err)
			assert.Empty(t, envServer.setKeys, "a job in another project must not touch the local environment")
			assert.Contains(t, out.String(), "azd ai agent optimize status job-1 --project-endpoint "+server.URL)
		})
	}
}

func TestOptimizeRequestFileLocalProjectErrors(t *testing.T) {
	configPath := writeTestFile(t, t.TempDir(), "optimization.json", gaOptimizationTestConfig)

	t.Run("malformed project fails", func(t *testing.T) {
		projectServer := &recordingProjectServer{getProjectErr: status.Error(codes.Unknown, "parsing azure.yaml: bad")}
		envServer := &testEnvironmentServiceServer{environments: map[string]*azdext.Environment{"dev": {Name: "dev"}}}
		t.Setenv("AZD_SERVER", newProjectRecorderServer(t, projectServer, envServer))
		action := &OptimizeAction{flags: &optimizeFlags{configFile: configPath}, envName: "dev", noPrompt: true}
		_, _, _, err := action.resolveConfig(t.Context())
		require.ErrorContains(t, err, "parsing azure.yaml: bad")
	})

	t.Run("standalone agent keeps the authored version", func(t *testing.T) {
		t.Setenv("AZD_SERVER", "")
		var notices bytes.Buffer
		action := &OptimizeAction{
			flags: &optimizeFlags{configFile: configPath, agent: "deployed-agent"}, noPrompt: true, noticeWriter: &notices,
		}
		cfg, _, project, err := action.resolveConfig(t.Context())
		require.NoError(t, err)
		assert.Empty(t, project)
		assert.Equal(t, "4", cfg.Agent.Version)
		assert.NotContains(t, notices.String(), "pins version")
		assert.Contains(t, notices.String(), "no local agent project was found")
	})
}

func TestOptimizeRequestEmptyLocalBaselineReplacesAuthored(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cfg, err := LoadOptimizeConfig(writeTestFile(t, root, "optimization.json", gaOptimizationTestConfig))
	require.NoError(t, err)
	cfg.Agent.Instruction.File = writeTestFile(t, root, "instructions.md", "")
	cfg.Options.OptimizationConfig = nil
	cfg.Agent.Model = ""
	cfg.Request.OptimizationConfiguration.BaselineAgentConfiguration.CurrentModel = ""

	request, _, err := cfg.ToRequest()
	require.NoError(t, err)
	assert.Nil(t, request.OptimizationConfiguration.BaselineAgentConfiguration)
}
