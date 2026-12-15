// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/localio"
)

func executeResults(ctx context.Context, client cuclient.Client, plan *Plan, options RunOptions) (Execution, error) {
	if err := plan.checkReport(false); err != nil {
		return Execution{}, err
	}
	result := Execution{Records: make([]Record, len(plan.Outputs))}
	var next atomic.Int64
	var workers sync.WaitGroup
	for range min(options.Concurrency, len(plan.Outputs)) {
		workers.Go(func() {
			for {
				n := int(next.Add(1) - 1)
				if n >= len(plan.Outputs) {
					return
				}
				record, stream := executeResult(ctx, client, plan, options, n)
				result.Records[n] = record
				if stream != nil {
					result.Stream = stream
				}
			}
		})
	}
	workers.Wait()
	if err := runtimeReportConflict(plan, result.Records); err != nil {
		return result, reportPathError(plan.Report, err)
	}
	summary := newResultReport(plan, options.Analyzer, result.Records)
	if plan.Report != "" {
		if err := savePayload(plan.Report, summary, false); err != nil {
			return result, reportPathError(plan.Report, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if failed := summary.Counts["failed"]; failed > 0 {
		var details strings.Builder
		fmt.Fprintf(&details, "%d analysis input(s) failed (analyzer: %s).", failed, options.Analyzer)
		for i, record := range result.Records {
			if record.Status == "failed" {
				fmt.Fprintf(&details, "\nInput %d: %s", i+1, record.Error)
				if details.Len() > 1400 {
					break
				}
			}
		}
		return result, &cuclient.Error{Kind: cuclient.ErrorService, Code: "analysis_failed", Message: details.String()}
	}
	return result, nil
}

func executeResult(
	ctx context.Context, client cuclient.Client, plan *Plan, options RunOptions, n int,
) (Record, any) {
	out, target := plan.Outputs[n], plan.targets[n]
	record := Record{
		Input: inputLabel(out.Input), Output: out.Path, ResultPath: target.resultPath, Analyzer: options.Analyzer,
	}
	fail := func(stage string, err error) (Record, any) {
		record.Output, record.ResultPath = out.Path, target.resultPath
		record.Status, record.Stage, record.Error = "failed", stage, err.Error()
		return record, nil
	}
	if err := ctx.Err(); err != nil {
		return fail("", err)
	}
	var reservation *urlReservation
	found := false
	if target.err == nil && target.remote != nil {
		remote := target.remote
		if plan.Existing == "reuse" {
			_, key, loadErr := remote.index.loadConsistent(ctx)
			if loadErr != nil {
				return fail("", loadErr)
			}
			if key == nil {
				return fail("", errors.New("no indexed URL result; use -f/--force to analyze again if needed"))
			}
		} else if err := remote.index.initialize(ctx); err != nil {
			return fail("", err)
		}
		lock, lockErr := remote.index.lockEntry(ctx, remote.source, remote.scope)
		if lockErr != nil {
			return fail("", lockErr)
		}
		defer func() { _ = lock.Close() }()
		r, entryFound, lookupErr := remote.lookupEntry(ctx)
		if lookupErr != nil {
			return fail("", lookupErr)
		}
		found = entryFound
		if found {
			applyURLReservation(r, &out, &target, plan)
			target.remote.recoverable = r.entry.Expected != ""
			if plan.Existing == "reuse" {
				reservation = &r
			}
		} else if plan.Existing == "reuse" {
			return fail("", fmt.Errorf("no indexed URL result at %q; use -f/--force to analyze again if needed",
				*target.resultPath))
		}
	}
	if target.err == nil && target.remote != nil && !found && target.remote.serialNames {
		r, reserveErr := target.remote.reserve(ctx, *target.resultPath)
		if reserveErr != nil {
			return fail("", reserveErr)
		}
		reservation = &r
		applyURLReservation(r, &out, &target, plan)
	}
	if target.err == nil && target.remote != nil {
		if err := validateRuntimeResultPaths(plan, n, out, target); err != nil {
			return fail("validate-result-path", err)
		}
	}
	status, reason, _, err := outcomeFor(plan, out, target)
	if err != nil {
		stage, diagnostic := destinationCheckFailure(err)
		return fail(stage, diagnostic)
	}
	if target.remote != nil && status == "analyzed" {
		if reservation == nil {
			r, reserveErr := target.remote.reserve(ctx, *target.resultPath)
			if reserveErr != nil {
				return fail("", reserveErr)
			}
			reservation = &r
			applyURLReservation(r, &out, &target, plan)
		}
		if err := validateRuntimeResultPaths(plan, n, out, target); err != nil {
			return fail("validate-result-path", err)
		}
		status, reason, _, err = outcomeFor(plan, out, target)
		if err != nil {
			stage, diagnostic := destinationCheckFailure(err)
			return fail(stage, diagnostic)
		}
	}
	record.Output, record.ResultPath = out.Path, target.resultPath
	record.Status, record.Reason = status, reason
	if status == "skipped" {
		return record, nil
	}
	shared := sharedResult(out, target, plan)
	if out.Path != nil && !shared {
		if err := localio.CheckWritable(*out.Path, false); err != nil {
			return fail("write-output", filesystemDestinationError("write-output", *out.Path, "write", err))
		}
	}
	var response cuclient.AnalyzeResponse
	switch status {
	case "reused":
		saved, err := readSavedResult(ctx, *target.resultPath, out.Input, options.Analyzer, reservation)
		if err != nil {
			return fail("", errors.New(safeDiagnostic(err)))
		}
		response.JSON = saved.raw
		record.Reason = fmt.Sprintf("Reused saved result %q.", *target.resultPath)
		if target.remote != nil {
			record.Reason += " URL source freshness was not checked."
		}
	case "analyzed":
		if target.resultPath != nil {
			if err := localio.CheckWritable(*target.resultPath, false); err != nil {
				return fail("save-result-json",
					filesystemDestinationError("save-result-json", *target.resultPath, "write", err))
			}
		}
		replace := plan.Existing == "reanalyze"
		if options.Progress != nil {
			if err := options.Progress(n, out.Input, true); err != nil {
				return fail("", err)
			}
		}
		response, err = requestAnalysis(ctx, client, out.Input, options)
		if options.Progress != nil {
			err = errors.Join(err, options.Progress(n, out.Input, false))
		}
		if err != nil {
			return fail("", errors.New(safeDiagnostic(err)))
		}
		if err := ctx.Err(); err != nil {
			return fail("", err)
		}
		if target.resultPath != nil {
			if reservation != nil {
				record.Warning, err = reservation.publishResult(ctx, response.JSON, replace)
			} else {
				err = localio.Write(*target.resultPath, response.JSON, replace)
			}
			if err != nil {
				return fail("save-result-json",
					filesystemDestinationError("save-result-json", *target.resultPath, "save", err))
			}
		}
	}
	payload, usage, err := presentResponse(response, plan.LLMInput, options.Usage)
	if err != nil {
		return fail("", errors.New(safeDiagnostic(err)))
	}
	if options.Usage {
		trimmed := bytes.TrimSpace(usage)
		if len(trimmed) != 0 && !bytes.Equal(trimmed, []byte("null")) {
			record.Usage = usage
		}
	}
	if out.Path == nil {
		if options.Usage && !plan.LLMInput {
			payload = struct {
				Result any             `json:"result"`
				Usage  json.RawMessage `json:"usage"`
			}{payload, usage}
		}
		return record, payload
	}
	if !shared {
		replace := status == "analyzed" && plan.Existing == "reanalyze" &&
			(target.remote == nil || !target.remote.generatedOutput || target.completed)
		if raw, ok := payload.(json.RawMessage); ok {
			err = localio.Write(*out.Path, raw, replace)
		} else {
			err = savePayload(*out.Path, payload, replace)
		}
		if err != nil {
			return fail("write-output", filesystemDestinationError("write-output", *out.Path, "write", err))
		}
	}
	return record, nil
}

func applyURLReservation(reservation urlReservation, out *Output, target *resultTarget, plan *Plan) {
	target.resultPath = new(reservation.entry.Path)
	target.completed = reservation.entry.Digest != ""
	if target.remote.generatedOutput && out.Path != nil {
		suffix := resultJSONSuffix
		if plan.LLMInput {
			suffix = ".result.md"
		}
		out.Path = new(filepath.Join(target.remote.outputDirectory, reservation.entry.Name) + suffix)
	}
}

func runtimeReportConflict(plan *Plan, records []Record) error {
	if plan.Report == "" {
		return nil
	}
	for n, record := range records {
		remote := plan.Outputs[n].Input.URL != ""
		for _, path := range []*string{record.ResultPath, record.Output} {
			if path != nil && pathsConflict(plan.Report, false, *path, remote, plan.workingDir) {
				return fmt.Errorf("report path conflicts with %q", *path)
			}
		}
	}
	return nil
}

func (r remoteTarget) lookupEntry(ctx context.Context) (urlReservation, bool, error) {
	state, key, err := r.index.loadConsistent(ctx)
	if err != nil {
		return urlReservation{}, false, err
	}
	if key == nil {
		return urlReservation{}, false, nil
	}
	id := urlEntryID(key, r.source, r.scope)
	entry, found := state.Entries[id]
	return urlReservation{r.index, id, entry}, found, nil
}

func (r remoteTarget) reserve(ctx context.Context, path string) (urlReservation, error) {
	return r.index.claim(ctx, r.source, r.scope, urlEntry{Path: path, Name: r.name}, r.serialNames)
}

func inputLabel(input Input) string {
	if input.URL == "" {
		return input.Reference
	}
	source, err := describeURL(input.URL)
	if err != nil {
		return "[invalid URL]"
	}
	return source.label
}

func destinationCheckFailure(err error) (stage string, diagnostic error) {
	check, ok := errors.AsType[*destinationCheckError](err)
	if !ok {
		return "", err
	}
	return check.stage, err
}

func filesystemDestinationError(stage, path, action string, err error) error {
	hint := ""
	switch stage {
	case "save-result-json":
		hint = "choose another destination with --result-json-dir, or --result-json-file for one input"
	case "write-output":
		hint = "choose another destination with --output-dir, or --output-file for one input"
	}
	message := fmt.Sprintf("cannot %s destination %q (stage %s): %v", action, path, stage, fsDiagnostic(err))
	if hint != "" {
		message += "; " + hint
	}
	return errors.New(message)
}

func fsDiagnostic(err error) error {
	switch typed := err.(type) {
	case *fs.PathError:
		return fmt.Errorf("%s: %w", typed.Op, fsDiagnostic(typed.Err))
	case *os.LinkError:
		return fmt.Errorf("%s: %w", typed.Op, fsDiagnostic(typed.Err))
	}
	if group, ok := err.(interface{ Unwrap() []error }); ok {
		var sanitized []error
		for _, cause := range group.Unwrap() {
			sanitized = append(sanitized, fsDiagnostic(cause))
		}
		return errors.Join(sanitized...)
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		cause := wrapped.Unwrap()
		if cause == nil {
			return err
		}
		safeCause := fsDiagnostic(cause)
		causeMessage := cause.Error()
		if causeMessage == "" || !strings.Contains(err.Error(), causeMessage) {
			return safeCause
		}
		return errors.New(strings.ReplaceAll(err.Error(), causeMessage, safeCause.Error()))
	}
	return err
}

func (p *Plan) checkReport(preview bool) error {
	if p.Report == "" {
		return nil
	}
	err := p.reportErr
	if err == nil {
		err = localio.CheckWritable(p.Report, preview)
	}
	if err != nil {
		return reportPathError(p.Report, err)
	}
	return nil
}

func reportPathError(path string, err error) error {
	return &reportError{path: path, domain: &cuclient.Error{
		Kind: cuclient.ErrorService, Code: "report_write_failed",
		Message: fmt.Sprintf("Cannot save the analysis report: %s.", fsDiagnostic(err)),
		Cause:   err,
	}}
}

type reportError struct {
	path   string
	domain *cuclient.Error
}

func (e *reportError) Error() string { return e.domain.Error() }
func (e *reportError) Unwrap() error { return e.domain }

// ReportFailurePath returns the locally selected report destination, not a path from service diagnostics.
func ReportFailurePath(err error) string {
	if report, ok := errors.AsType[*reportError](err); ok {
		return report.path
	}
	return ""
}

type resultReportRecord struct {
	Input      string          `json:"input"`
	Status     string          `json:"status"`
	Analyzer   string          `json:"analyzer,omitempty"`
	Output     *string         `json:"output"`
	ResultPath *string         `json:"result_json_path"`
	Usage      json.RawMessage `json:"usage,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	Stage      string          `json:"stage,omitempty"`
	Error      string          `json:"error,omitempty"`
}

func newResultReport(plan *Plan, analyzer string, records []Record) resultReport {
	out := resultReport{
		Schema: "cu-cli/analyze-report/v2", Analyzer: analyzer, View: "full",
		Counts:  map[string]int{"analyzed": 0, "reused": 0, "skipped": 0, "failed": 0, "total": len(records)},
		Results: make([]resultReportRecord, len(records)),
	}
	if plan.LLMInput {
		out.View = "llm-input"
	}
	for i, record := range records {
		out.Counts[record.Status]++
		out.Results[i] = resultReportRecord{
			Input: record.Input, Status: record.Status, Analyzer: record.Analyzer, Output: record.Output,
			ResultPath: record.ResultPath, Usage: record.Usage, Reason: record.Reason, Stage: record.Stage,
			Error: record.Error,
		}
	}
	return out
}

type resultReport struct {
	Schema   string               `json:"schema"`
	Analyzer string               `json:"analyzer"`
	View     string               `json:"result_view"`
	Counts   map[string]int       `json:"counts"`
	Results  []resultReportRecord `json:"results"`
}

// PreviewResults reports planned outcomes without reading saved payloads or writing index or output files.
func (p Plan) PreviewResults(analyzer string) (DryRun, error) {
	preview := DryRun{DryRun: true, Analyzer: analyzer, Outputs: make([]DryRunOutput, len(p.Outputs))}
	for n, out := range p.Outputs {
		target := p.targets[n]
		status, reason, exists, err := outcomeFor(&p, out, target)
		preview.Outputs[n] = DryRunOutput{
			Input: inputLabel(out.Input), Output: out.Path, ResultJSONPath: target.resultPath,
			Status: status, Exists: exists, Skipped: status == "skipped", Reason: reason,
		}
		if err != nil {
			preview.Outputs[n].Error = err.Error()
		}
	}
	return preview, p.checkReport(true)
}
