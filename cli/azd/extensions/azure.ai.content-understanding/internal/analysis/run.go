// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Coordinates analysis requests and prepares service responses for display or saving.

package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"sync/atomic"

	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/exterrors"
	"azure.ai.content-understanding/internal/localio"
)

type RunOptions struct {
	Analyzer string
	// APIVersion is the selected service version; saved results from another version are not reused.
	APIVersion  string
	Mode        cuclient.AnalysisMode
	Concurrency int
	Usage       bool
	// Progress can be called concurrently; implementations must serialize their output.
	Progress func(index int, input Input, active bool) error
}

type Record struct {
	Input      string          `json:"input"`
	Status     string          `json:"status"`
	Analyzer   string          `json:"analyzerId,omitempty"`
	Output     *string         `json:"output"`
	ResultPath *string         `json:"result_json_path,omitempty"`
	Usage      json.RawMessage `json:"usage,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	Stage      string          `json:"stage,omitempty"`
	Error      string          `json:"error,omitempty"`
	Warning    string          `json:"-"`
}

type Execution struct {
	Records         []Record
	Stream          any
	SavedReportPath string
}

type outcome struct {
	index   int
	payload any
	usage   json.RawMessage
	err     error
}

func Execute(ctx context.Context, client cuclient.Client, plan Plan, options RunOptions) (Execution, error) {
	if err := ctx.Err(); err != nil {
		return Execution{}, err
	}
	if len(plan.Outputs) == 0 {
		return Execution{}, invalid("empty_inputs", "Select at least one analysis input.")
	}
	if err := cuclient.ValidateAnalyzerID(options.Analyzer); err != nil {
		return Execution{}, err
	}
	if options.Concurrency < 1 || options.Concurrency > 32 {
		return Execution{}, invalid("invalid_concurrency", "--concurrency must be between 1 and 32.")
	}
	if options.Mode != cuclient.AnalysisModeAsync && options.Mode != cuclient.AnalysisModeInline {
		return Execution{}, invalid("invalid_analysis_mode", "Select async or inline analysis.")
	}
	if plan.targets == nil {
		return Execution{}, invalid("invalid_analysis_plan", "Analyze inputs must be planned with result destinations.")
	}
	return executeResults(ctx, client, &plan, options)
}

func analyzeInputs(
	ctx context.Context, client cuclient.Client, inputs []Input, jobs []int, llm bool, options RunOptions,
) <-chan outcome {
	completed := make(chan outcome)
	var next atomic.Int64
	var workers sync.WaitGroup
	for range min(options.Concurrency, len(jobs)) {
		workers.Go(func() {
			for ctx.Err() == nil {
				position := int(next.Add(1) - 1)
				if position >= len(jobs) {
					return
				}
				index := jobs[position]
				payload, usage, err := analyzeWithProgress(ctx, client, inputs[index], index, llm, options)
				// Drain all started jobs before closing the service session, including on cancellation.
				completed <- outcome{index: index, payload: payload, usage: usage, err: err}
			}
		})
	}
	go func() {
		workers.Wait()
		close(completed)
	}()
	return completed
}

func analyzeWithProgress(
	ctx context.Context, client cuclient.Client, input Input, index int, llm bool, options RunOptions,
) (any, json.RawMessage, error) {
	if options.Progress != nil {
		if err := options.Progress(index, input, true); err != nil {
			return nil, nil, err
		}
	}
	payload, usage, err := analyzeOne(ctx, client, input, llm, options)
	if options.Progress != nil {
		err = errors.Join(err, options.Progress(index, input, false))
	}
	return payload, usage, err
}

func analyzeOne(
	ctx context.Context, client cuclient.Client, input Input, llm bool, options RunOptions,
) (any, json.RawMessage, error) {
	response, err := requestAnalysis(ctx, client, input, options)
	if err != nil {
		return nil, nil, err
	}
	return presentResponse(response, llm, options.Usage)
}

func requestAnalysis(
	ctx context.Context, client cuclient.Client, input Input, options RunOptions,
) (cuclient.AnalyzeResponse, error) {
	request := cuclient.AnalyzeRequest{
		AnalyzerID: options.Analyzer, Mode: options.Mode, Input: cuclient.Input{URL: input.URL},
	}
	var file *os.File
	if err := ctx.Err(); err != nil {
		return cuclient.AnalyzeResponse{}, err
	}
	if input.Path != "" {
		var err error
		file, err = input.Open()
		if err != nil {
			return cuclient.AnalyzeResponse{}, err
		}
		request.Input.Body, request.Input.ContentType = file, "application/octet-stream"
	}
	var response cuclient.AnalyzeResponse
	err := ctx.Err()
	if err == nil {
		response, err = client.Analyze(ctx, request)
	}
	if file != nil {
		err = errors.Join(err, file.Close())
	}
	return response, err
}

func analysisEnvelope(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope == nil {
		return nil, invalidAnalysisResponse()
	}
	if nested := bytes.TrimSpace(envelope["result"]); len(nested) == 0 || nested[0] != '{' {
		return nil, invalidAnalysisResponse()
	}
	return envelope, nil
}

func presentResponse(response cuclient.AnalyzeResponse, llm, includeUsage bool) (any, json.RawMessage, error) {
	envelope, err := analysisEnvelope(response.JSON)
	if err != nil {
		return nil, nil, err
	}
	return presentEnvelope(response, envelope, llm, includeUsage, false)
}

func presentEnvelope(
	response cuclient.AnalyzeResponse, envelope map[string]json.RawMessage, llm, includeUsage, reused bool,
) (any, json.RawMessage, error) {
	usage := envelope["usage"]
	if len(usage) == 0 {
		var err error
		usage, err = json.Marshal(response.Usage)
		if err != nil {
			return nil, nil, err
		}
	}
	if llm {
		var requestedUsage json.RawMessage
		if includeUsage {
			requestedUsage = usage
		}
		text, err := renderLLM(envelope["result"], requestedUsage, reused)
		return text, usage, err
	}
	return response.JSON, usage, nil
}

func invalidAnalysisResponse() error {
	return &cuclient.Error{
		Kind: cuclient.ErrorService, Code: "invalid_analysis_response",
		Message: "The CU client returned an invalid complete analysis response.",
	}
}

func savePayload(path string, payload any, replace bool) error {
	var body []byte
	if text, ok := payload.(string); ok {
		body = []byte(text)
	} else {
		var err error
		body, err = json.MarshalIndent(payload, "", "  ")
		if err != nil {
			return err
		}
		body = append(body, '\n')
	}
	return localio.Write(path, body, replace)
}

func safeDiagnostic(err error) string {
	if errors.Is(err, context.Canceled) {
		return "Analysis was cancelled."
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "Analysis timed out."
	}
	if domain, ok := errors.AsType[*cuclient.Error](err); ok {
		message := domain.Message
		if domain.Suggestion != "" {
			message += " " + domain.Suggestion
		}
		return exterrors.Redact(message)
	}
	return "Analysis failed; check the input, authentication, and service availability."
}
