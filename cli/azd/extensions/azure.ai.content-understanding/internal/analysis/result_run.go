// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Applies existing-result policies, publishes analysis results, and writes execution reports.

package analysis

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/localio"
)

func executeResults(ctx context.Context, client cuclient.Client, plan *Plan, options RunOptions) (Execution, error) {
	if err := plan.checkReport(true); err != nil {
		return Execution{}, err
	}
	prepared := make([]*preparedResult, len(plan.Outputs))
	defer func() {
		for _, input := range prepared {
			if input != nil {
				input.close()
			}
		}
	}()
	if err := prepareResults(ctx, plan, prepared); err != nil {
		return Execution{}, err
	}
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
				input := prepared[n]
				if input == nil {
					input = lockResult(ctx, plan, n)
					input.resolveURL(ctx, plan)
				}
				record, stream := executeResult(ctx, client, plan, options, n, input)
				result.Records[n] = record
				if len(plan.Outputs) == 1 && stream != nil {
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
		result.SavedReportPath = plan.Report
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

// prepareResults resolves mutable serials before any worker can bill.
// Take the per-entry locks in the same order in every batch, and hand them to
// the workers through publication. No index-wide lock is held during service work.
func prepareResults(ctx context.Context, plan *Plan, prepared []*preparedResult) error {
	var serials []int
	for n, target := range plan.targets {
		if target.err == nil && target.remote != nil && target.remote.serialNames {
			serials = append(serials, n)
		}
	}
	if len(serials) == 0 {
		return ctx.Err()
	}
	slices.SortFunc(serials, func(a, b int) int {
		first, second := plan.targets[a].remote, plan.targets[b].remote
		return cmp.Or(cmp.Compare(first.scope, second.scope), cmp.Compare(first.source.identity, second.source.identity))
	})
	for _, n := range serials {
		if err := ctx.Err(); err != nil {
			return err
		}
		prepared[n] = lockResult(ctx, plan, n)
	}
	// Reserve in input order, as in planning, regardless of lock order. Validate
	// the combined snapshot: a reallocated URL can invalidate a peer's destination.
	plan.Outputs, plan.targets = slices.Clone(plan.Outputs), slices.Clone(plan.targets)
	for n := range prepared {
		if input := prepared[n]; input != nil {
			input.resolveURL(ctx, plan)
			plan.Outputs[n], plan.targets[n] = input.out, input.target
		}
	}
	if err := validateResultPaths(ctx, plan, newPathComparer()); err != nil {
		return err
	}
	for n, input := range prepared {
		if input != nil {
			input.target = plan.targets[n]
		}
	}
	return ctx.Err()
}

type preparedResult struct {
	out         Output
	target      resultTarget
	reservation *urlReservation
	// lookedUp marks a reservation read for reuse verification, not yet claimed for analysis.
	lookedUp bool
	lock     *os.File
}

func (p *preparedResult) close() {
	if p.lock != nil {
		_ = p.lock.Close()
		p.lock = nil
	}
}

func (p *preparedResult) reserve(ctx context.Context, plan *Plan, allocateSerial bool) error {
	r, err := p.target.remote.reserve(ctx, *p.target.resultPath, allocateSerial)
	if r.entry.Path != "" && (err == nil || allocateSerial) {
		applyURLReservation(r, &p.out, &p.target, plan)
	}
	if err == nil {
		p.reservation, p.lookedUp = &r, false
	}
	return err
}

func lockResult(ctx context.Context, plan *Plan, n int) *preparedResult {
	p := &preparedResult{out: plan.Outputs[n], target: plan.targets[n]}
	target := &p.target
	if target.err != nil || target.remote == nil || ctx.Err() != nil {
		return p
	}
	remote := target.remote
	target.err = func() error {
		key, err := remote.index.entryKey(ctx, plan.Existing != "reuse-only")
		if err != nil {
			return err
		}
		if key == nil {
			return noIndexedURLResult(target.resultPath)
		}
		p.lock, err = remote.index.lockEntry(ctx, key, remote.source, remote.scope)
		return err
	}()
	return p
}

func (p *preparedResult) resolveURL(ctx context.Context, plan *Plan) {
	if p.lock == nil {
		return
	}
	target := &p.target
	remote := target.remote
	target.err = func() error {
		r, found, err := remote.lookupEntry(ctx)
		if err != nil {
			return err
		}
		if found {
			applyURLReservation(r, &p.out, target, plan)
			if plan.Existing == "reuse" || plan.Existing == "reuse-only" {
				// Reuse verifies the saved bytes against this indexed entry.
				p.reservation, p.lookedUp = &r, true
			}
		} else if plan.Existing == "reuse-only" {
			return noIndexedURLResult(target.resultPath)
		} else if remote.serialNames {
			return p.reserve(ctx, plan, true)
		}
		return nil
	}()
}

func lockResultDestination(ctx context.Context, path string) (*os.File, string, error) {
	absolute, err := localio.ResolveDestination(path)
	if err != nil {
		return nil, "", err
	}
	expanded, err := localio.ExpandShortDestination(absolute)
	if err != nil {
		return nil, "", err
	}
	if leaf := filepath.Base(expanded); leaf != filepath.Base(absolute) {
		// Keep using the long name after waiting: atomic replacement can remove
		// the short alias. Retain the requested parent for guarded publication.
		path = filepath.Join(filepath.Dir(path), leaf)
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		return nil, "", err
	}
	// Resolve existing parent spellings (including Windows short names), even
	// when the final directory has not been created yet.
	parent, tail := filepath.Dir(expanded), filepath.Base(expanded)
	for {
		resolved, err := filepath.EvalSymlinks(parent)
		if err == nil {
			absolute = filepath.Join(resolved, tail)
			break
		}
		next := filepath.Dir(parent)
		if !errors.Is(err, fs.ErrNotExist) || next == parent {
			return nil, "", err
		}
		tail = filepath.Join(filepath.Base(parent), tail)
		parent = next
	}
	// Fold conservatively so case and Unicode aliases cannot take separate locks.
	id := resultDigest([]byte(foldedName(absolute)))
	lock, err := localio.Lock(ctx, filepath.Join(configDir, "azd", "content-understanding", "local-result-locks", id))
	return lock, path, err
}

func executeResult(
	ctx context.Context, client cuclient.Client, plan *Plan, options RunOptions, n int, p *preparedResult,
) (Record, any) {
	defer p.close()
	out, target := p.out, p.target
	record := Record{
		Input: inputLabel(out.Input), Output: out.Path, ResultPath: target.resultPath, Analyzer: options.Analyzer,
	}
	fail := func(stage string, err error) (Record, any) {
		if stage == "" {
			if check, ok := errors.AsType[*destinationCheckError](err); ok {
				stage = check.stage
			}
		}
		record.Output, record.ResultPath = out.Path, target.resultPath
		record.Status, record.Stage, record.Error = "failed", stage, err.Error()
		return record, nil
	}
	if err := ctx.Err(); err != nil {
		return fail("", err)
	}
	status, reason, _, err := outcomeFor(plan, out, target)
	if err != nil {
		return fail("", err)
	}
	if status == "analyzed" && target.resultPath != nil && (target.remote == nil || target.remote.exact != "") {
		// Exact URL results take the destination lock after the URL entry lock,
		// before claiming the path or sending a request. Local runs use the same lock.
		lock, destination, lockErr := lockResultDestination(ctx, *target.resultPath)
		if lockErr != nil {
			return fail("save-result-json",
				filesystemDestinationError("save-result-json", *target.resultPath, "lock", lockErr))
		}
		defer lock.Close()
		if target.remote == nil && destination != *target.resultPath {
			if sharedResult(out, target, plan) {
				out.Path = new(destination)
			}
			target.resultPath = new(destination)
		}
		// Another process may have published while we waited.
		status, reason, _, err = outcomeFor(plan, out, target)
		if err != nil {
			return fail("", err)
		}
	}
	if target.remote != nil && status == "reused" && p.reservation == nil {
		// Only a matching index entry can supply a URL result; never adopt a file not in the index.
		return fail("", occupiedURLDestination(*target.resultPath))
	}
	if target.remote != nil && status == "analyzed" && (p.reservation == nil || p.lookedUp) {
		// Workers can claim or recheck capacity only at the pre-dispatch path.
		if err := p.reserve(ctx, plan, false); err != nil {
			return fail("", err)
		}
		out, target = p.out, p.target
		status, reason, _, err = outcomeFor(plan, out, target)
		if err != nil {
			return fail("", err)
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
	var payload any
	var usage json.RawMessage
	switch status {
	case "reused":
		payload, usage, err = reuseSavedResult(
			ctx, *target.resultPath, out.Input, options.Analyzer, options.APIVersion, p.reservation, plan.LLMInput,
			options.Usage,
		)
		if err != nil {
			return fail("", errors.New(safeDiagnostic(err)))
		}
		record.Reason = fmt.Sprintf("Reused saved result %s.", localio.QuotePath(*target.resultPath))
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
		response, err := requestAnalysis(ctx, client, out.Input, options)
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
			// Indent preserves the response's keys and number literals without re-marshaling.
			var formatted bytes.Buffer
			if err := json.Indent(&formatted, bytes.TrimRight(response.JSON, " \t\r\n"), "", "  "); err != nil {
				return fail("", invalidAnalysisResponse())
			}
			data := append(formatted.Bytes(), '\n')
			if p.reservation != nil {
				record.Warning, err = p.reservation.publishResult(ctx, data, replace)
			} else {
				err = localio.Write(*target.resultPath, data, replace)
			}
			if err != nil {
				return fail("save-result-json",
					filesystemDestinationError("save-result-json", *target.resultPath, "save", err))
			}
		}
		payload, usage, err = presentResponse(response, plan.LLMInput, options.Usage)
		if err != nil {
			return fail("", errors.New(safeDiagnostic(err)))
		}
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
	target.completed = reservation.entry.completed()
	target.remote = new(*target.remote)
	name := reservation.entry.Name
	if target.remote.exact != "" {
		name = target.remote.source.basename
	}
	target.remote.name = name
	target.remote.recoverable = reservation.entry.Expected != ""
	if target.remote.generatedOutput && out.Path != nil {
		suffix := resultJSONSuffix
		if plan.LLMInput {
			suffix = ".result.md"
		}
		out.Path = new(filepath.Join(target.remote.outputDirectory, name) + suffix)
	}
}

// runtimeReportConflict rechecks the report against the destinations actually
// used. A confirmed overlap or an uninspectable report is fatal. A record path
// that can no longer be inspected proves nothing either way; the report write
// never replaces an existing file, so it cannot overwrite that destination.
func runtimeReportConflict(plan *Plan, records []Record) error {
	if plan.Report == "" {
		return nil
	}
	report, err := localio.ResolveDestination(plan.Report)
	if err != nil {
		return fmt.Errorf("resolve report destination: %w", err)
	}
	compare := newPathComparer()
	for n, record := range records {
		remote := plan.Outputs[n].Input.URL != ""
		for _, path := range []*string{record.ResultPath, record.Output} {
			if path == nil {
				continue
			}
			conflict, err := reportPathConflict(report, remote, *path, compare)
			switch {
			case err == nil && conflict:
				return fmt.Errorf("report path conflicts with %s", localio.QuotePath(*path))
			case err != nil && inspectionFailedSide(err, 0):
				return fmt.Errorf("cannot inspect report destination for conflicts with %s: %w",
					localio.QuotePath(*path), fsDiagnostic(err))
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
	if found {
		if _, err := entryForDestination(r.source, r.directory, r.exact, entry); err != nil {
			return urlReservation{}, false, err
		}
		conflict, err := urlReservationConflictsWithStat(ctx, state.Entries, id, entry.Path, cachedStat(r.index.statFunc()))
		if err != nil {
			return urlReservation{}, false, err
		}
		if conflict {
			return urlReservation{}, false, urlReservationConflict(entry.Path)
		}
	}
	return urlReservation{r.index, id, entry}, found, nil
}

func (r remoteTarget) reserve(ctx context.Context, path string, allocateSerial bool) (urlReservation, error) {
	reservation, err := r.index.claim(ctx, r.source, r.scope, urlEntry{Path: path, Name: r.name}, allocateSerial)
	if err != nil {
		return reservation, err
	}
	if _, err := entryForDestination(r.source, r.directory, r.exact, reservation.entry); err != nil {
		return urlReservation{}, err
	}
	return reservation, nil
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

func filesystemDestinationError(stage, path, action string, err error) error {
	return filesystemDestinationErrorDetail(stage, path, action, err, "")
}

// filesystemDestinationErrorDetail adds detail, such as which compared path
// was checked, between the diagnostic and the remediation hint.
func filesystemDestinationErrorDetail(stage, path, action string, err error, detail string) error {
	hint := ""
	switch stage {
	case "save-result-json":
		hint = "choose another destination with --result-json-dir or --result-json-file (one input), " +
			"or use --no-result-json to opt out of persistence"
	case "write-output":
		hint = "choose another destination with --output-dir, or --output-file for one input"
	}
	message := fmt.Sprintf("cannot %s destination %s (stage %s): %v",
		action, localio.QuotePath(path), stage, fsDiagnostic(err))
	if detail != "" {
		message += "; " + detail
	}
	if hint != "" {
		message += "; " + hint
	}
	return errors.New(message)
}

func fsDiagnostic(err error) error {
	//nolint:errorlint // Inspect one layer at a time so wrapping context is preserved during recursion.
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
		var exists bool
		exists, err = localio.Check(p.Report)
		if err == nil && exists {
			err = errors.New("report file already exists")
		}
	}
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
		if status == "reused" {
			reason = "Saved result found but not yet validated; reuse is a prediction."
		}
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
