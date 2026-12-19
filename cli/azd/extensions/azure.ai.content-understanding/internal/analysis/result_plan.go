// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Plans and validates destinations for saved results, rendered output, and execution reports.

package analysis

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"azure.ai.content-understanding/internal/localio"
)

// ResultOptions describes the saved envelope independently of the presentation destinations.
type ResultOptions struct {
	OutputOptions
	ResultFile, ResultDirectory string
	NoResult, DryRun            bool
	// stat lets package tests simulate aliases and inspection failures in URL index checks.
	stat statFunc
}

type resultTarget struct {
	resultPath *string
	remote     *remoteTarget
	completed  bool
	// sharedOutput marks a JSON output that is also the saved result. The
	// result path may use an indexed spelling of the same directory entry.
	sharedOutput bool
	err          error
}

type remoteTarget struct {
	index            urlIndex
	source           urlSource
	scope, name      string
	directory, exact string
	outputDirectory  string
	generatedOutput  bool
	serialNames      bool
	recoverable      bool
}

// ValidateBatchOutputDirectory rejects URL batches that lack an output directory.
func ValidateBatchOutputDirectory(inputs []Input, directory string) error {
	if len(inputs) > 1 && directory == "" {
		for _, input := range inputs {
			if input.URL != "" {
				return invalid("missing_output_directory", "Multiple inputs containing a URL require --output-dir.")
			}
		}
	}
	return nil
}

// PlanResults determines all intended destinations without writing results or creating index state.
func PlanResults(ctx context.Context, inputs []Input, options ResultOptions) (Plan, error) {
	if err := ValidateBatchOutputDirectory(inputs, options.Directory); err != nil {
		return Plan{}, err
	}
	if options.File != "" && (len(inputs) != 1 || options.Directory != "") {
		return Plan{}, invalid("invalid_output_file",
			"--output-file requires one input and cannot be combined with --output-dir.")
	}
	if options.ResultFile != "" && (len(inputs) != 1 || options.ResultDirectory != "") {
		return Plan{}, invalid("invalid_result_json_file",
			"--result-json-file requires one input and cannot be combined with --result-json-dir.")
	}
	if options.NoResult && (options.Existing == "reuse-only" || options.ResultFile != "" || options.ResultDirectory != "") {
		return Plan{}, invalid("conflicting_analyze_options",
			"--no-result-json cannot be used with reuse-only or result destinations.")
	}
	wd, err := os.Getwd()
	if err != nil {
		return Plan{}, fmt.Errorf("resolve current working directory: %w", err)
	}
	plan := Plan{
		Existing: options.Existing, LLMInput: options.LLMInput, Report: options.Report,
		targets: make([]resultTarget, len(inputs)), Outputs: make([]Output, len(inputs)),
	}
	if plan.Report == "" && len(inputs) > 1 {
		dir := "."
		if options.Directory != "" {
			dir = options.Directory
		} else if options.ResultDirectory != "" {
			dir = options.ResultDirectory
		}
		plan.Report = filepath.Join(dir, "cu-analyze-report-"+time.Now().UTC().Format("20060102T150405.000000000Z")+".json")
	}
	privateDir, configErr := os.UserConfigDir()
	index := newURLIndex(wd, filepath.Join(privateDir, "azd", "content-understanding"))
	index.stat = options.stat
	plan.index = index
	var (
		state    urlIndexState
		key      []byte
		indexErr error
		loaded   bool
	)
	var claimed []string
	seenURLIdentities := map[string]int{}
	for n, input := range inputs {
		if err := ctx.Err(); err != nil {
			return Plan{}, err
		}
		out, target := &plan.Outputs[n], &plan.targets[n]
		out.Input = input
		relative := input.Relative
		suffix := resultJSONSuffix
		if options.LLMInput {
			suffix = ".result.md"
		}
		switch {
		case options.File != "":
			out.Path = new(filepath.Clean(options.File))
		case options.Directory != "":
			out.Path = new(filepath.Join(options.Directory, relative) + suffix)
		case len(inputs) > 1 && input.Path != "":
			out.Path = new(input.Path + suffix)
		}
		if !filepath.IsLocal(relative) {
			target.err = invalid("invalid_relative_output",
				"Source-relative result paths must stay within the output directory.")
			continue
		}
		if options.NoResult {
			if input.URL != "" && options.Directory != "" &&
				len(filepath.Base(*out.Path)) > 240 {
				target.err = invalid("output_name_too_long",
					"Remote result names must fit in 240 UTF-8 bytes; use --output-file.")
			}
			continue
		}
		var exact, dir string
		switch {
		case options.ResultFile != "":
			exact = options.ResultFile
		case options.ResultDirectory != "":
			dir = options.ResultDirectory
		case !options.LLMInput && options.File != "":
			exact = options.File
			target.sharedOutput = true
		case !options.LLMInput && options.Directory != "":
			dir = options.Directory
			target.sharedOutput = true
		case input.URL == "":
			exact = input.Path + resultJSONSuffix
		default:
			dir = filepath.Join(wd, urlResultDirectory)
		}
		if input.URL == "" {
			if exact == "" {
				exact = filepath.Join(dir, relative) + resultJSONSuffix
			}
			target.resultPath = new(filepath.Clean(exact))
			continue
		}
		if exact != "" {
			// Preserve the explicitly supplied spelling on case-insensitive filesystems.
			exact, err = filepath.Abs(exact)
			if err != nil {
				target.err = err
				continue
			}
			target.resultPath = new(exact)
		} else {
			dir, err = filepath.Abs(dir)
			if err != nil {
				target.err = err
				continue
			}
		}
		source, err := describeURL(input.URL)
		if err != nil {
			target.err = err
			continue
		}
		setPaths := func(entry urlEntry) {
			if entry.Path != "" {
				target.resultPath = new(entry.Path)
				if options.Directory != "" {
					out.Path = new(filepath.Join(options.Directory, entry.Name) + suffix)
				}
			}
		}
		if options.Directory != "" {
			out.Path = nil // Generated paths for generic URLs need an allocated serial.
		}
		setPaths(fixedURLEntry(source, dir, exact))
		if configErr != nil {
			target.err = fmt.Errorf("resolve private CLI storage: %w", configErr)
			continue
		}
		if !loaded {
			if options.DryRun {
				state, key, indexErr = index.load()
			} else if options.Existing == "reuse-only" {
				state, key, indexErr = index.loadForReuseOnly(ctx)
			} else {
				state, key, indexErr = index.loadConsistent(ctx)
			}
			loaded = true
		}
		if indexErr != nil {
			target.err = indexErr
			continue
		}
		scope := "dir:" + pathKey(dir)
		if exact != "" {
			scope = "file:" + pathKey(exact)
		}
		id := urlEntryID(key, source, scope)
		if previous, found := seenURLIdentities[id]; found {
			duplicateErr := fmt.Errorf(
				"inputs %d and %d resolve to the same URL identity and result destination; "+
					"remove the duplicate input or choose a different result destination",
				previous+1, n+1,
			)
			target.err = errors.Join(target.err, duplicateErr)
			plan.targets[previous].err = errors.Join(plan.targets[previous].err, duplicateErr)
			target.resultPath = plan.targets[previous].resultPath
			out.Path = plan.Outputs[previous].Path
			continue
		}
		seenURLIdentities[id] = n
		if options.Existing == "reuse-only" && state.Entries[id].Path == "" {
			target.err = noIndexedURLResult(target.resultPath)
			if path := target.resultPath; path != nil {
				exists, err := localio.Check(*path)
				switch {
				case err != nil:
					target.err = &destinationCheckError{path: *path, stage: "save-result-json", err: err}
				case exists:
					target.err = occupiedURLDestination(*path)
				}
			}
			continue
		}
		entry, err := index.planEntry(ctx, state.Entries, id, source, scope, dir, exact, claimed, options.DryRun)
		setPaths(entry)
		if err != nil {
			target.err = err
			continue
		}
		target.completed = entry.completed()
		target.remote = &remoteTarget{
			index: index, source: source, scope: scope, name: entry.Name, directory: dir, exact: exact,
			outputDirectory: options.Directory,
			generatedOutput: options.Directory != "", serialNames: exact == "" && source.blobPath == "",
			recoverable: entry.Expected != "",
		}
		claimed = append(claimed, entry.Path)
	}
	if options.NoResult {
		if err := resolveNoResultOutputCollisions(&plan); err != nil {
			return Plan{}, err
		}
	}
	if err := validateResultPaths(ctx, &plan, newPathComparer()); err != nil {
		return Plan{}, err
	}
	return plan, nil
}

func resolveNoResultOutputCollisions(plan *Plan) error {
	destinations := make(map[string][]int)
	reserved := make(map[string][]string)
	remoteDestinations := make(map[string]bool)
	resolvedPaths := make([]string, len(plan.Outputs))
	compare := newPathComparer()
	aliases := func(a, b string) bool {
		// An uninspectable pair is not renamed here; validateResultPaths stages it.
		conflict, err := compare(a, false, b, false)
		return conflict && err == nil
	}
	for index, output := range plan.Outputs {
		if output.Path == nil {
			continue
		}
		resolved, err := localio.ResolveDestination(*output.Path)
		if err != nil {
			continue // validateResultPaths reports the resolution failure.
		}
		resolvedPaths[index] = resolved
		key := foldedName(resolved)
		destinations[key] = append(destinations[key], index)
		reserved[key] = append(reserved[key], resolved)
		if output.Input.URL != "" {
			remoteDestinations[key] = true
		}
	}

	var collisions []int
	for key, indexes := range destinations {
		if len(indexes) < 2 || remoteDestinations[key] {
			continue
		}
		for _, index := range indexes {
			for _, other := range indexes {
				if other != index && aliases(resolvedPaths[index], resolvedPaths[other]) {
					collisions = append(collisions, index)
					break
				}
			}
		}
	}
	slices.SortFunc(collisions, func(left, right int) int {
		return strings.Compare(plan.Outputs[left].Input.Reference, plan.Outputs[right].Input.Reference)
	})

	suffix := resultJSONSuffix
	if plan.LLMInput {
		suffix = ".result.md"
	}
	for _, index := range collisions {
		output := &plan.Outputs[index]
		digest := sha256.Sum256([]byte(output.Input.Reference))
		hash := hex.EncodeToString(digest[:])
		original := *output.Path
		resolved := false
		for length := 8; length <= len(hash); length += 8 {
			tail := "." + hash[:length] + suffix
			name := strings.TrimSuffix(filepath.Base(original), suffix)
			if len(name) > 240-len(tail) {
				name = name[:240-len(tail)]
				for !utf8.ValidString(name) {
					name = name[:len(name)-1]
				}
			}
			candidate := filepath.Join(filepath.Dir(original), name+tail)
			absolute, err := localio.ResolveDestination(candidate)
			if err != nil {
				return filesystemDestinationError("write-output", candidate, "resolve", err)
			}
			key := foldedName(absolute)
			if !remoteDestinations[key] && !slices.ContainsFunc(reserved[key], func(path string) bool {
				return aliases(absolute, path)
			}) {
				reserved[key] = append(reserved[key], absolute)
				output.Path = new(candidate)
				resolved = true
				break
			}
		}
		if !resolved {
			return invalid("output_collision", "Result filename collisions could not be resolved.")
		}
	}
	return nil
}

// validateResultPaths rejects overlapping destinations. A confirmed conflict
// fails every owner, while an inspection failure stages only the input whose
// path could not be inspected: it proves neither overlap nor separation, and
// it must not implicate peers or become a report collision.
func validateResultPaths(ctx context.Context, plan *Plan, conflicts pathComparer) error {
	type owner struct {
		n      int
		path   string // comparison only; keep path as selected in diagnostics and reports
		chosen string
		stage  string
		remote bool
	}
	var paths []owner
	inputs := make([]Input, len(plan.Outputs))
	for n, out := range plan.Outputs {
		inputs[n] = out.Input
	}
	fail := func(n int, err error) {
		if plan.targets[n].err == nil {
			plan.targets[n].err = err
		}
	}
	for n, out := range plan.Outputs {
		target := &plan.targets[n]
		remote := out.Input.URL != ""
		for _, path := range []*string{target.resultPath, out.Path} {
			if err := ctx.Err(); err != nil {
				return err
			}
			if path == nil || (path == out.Path && sharedResult(out, *target, plan)) {
				continue
			}
			stage := "save-result-json"
			if path == out.Path {
				stage = "write-output"
			}
			resolved, err := localio.ResolveDestination(*path)
			if err != nil {
				fail(n, &destinationCheckError{path: *path, stage: stage, err: err})
				continue
			}
			aliased, err := aliasesIndex(resolved, plan.index, conflicts)
			if err != nil {
				fail(n, indexInspectionFailure(err, stage, *path))
				continue
			}
			if aliased || aliasesInput(resolved, inputs) {
				fail(n, fmt.Errorf("destination %s aliases an input or reserved state", localio.QuotePath(*path)))
			}
			inspected := true
			for _, other := range paths {
				conflict, err := conflicts(resolved, remote, other.path, other.remote)
				if err != nil {
					if inspectionFailedSide(err, 0) {
						fail(n, inspectionFailure(err, 0, stage, *path))
						inspected = false
					}
					if inspectionFailedSide(err, 1) {
						fail(other.n, inspectionFailure(err, 1, other.stage, other.chosen))
					}
					continue
				}
				if conflict {
					conflict := fmt.Errorf("destinations %s and %s conflict",
						localio.QuotePath(*path), localio.QuotePath(other.chosen))
					fail(n, conflict)
					fail(other.n, conflict)
				}
			}
			if inspected {
				paths = append(paths, owner{n: n, path: resolved, chosen: *path, stage: stage, remote: remote})
			}
		}
	}
	if plan.Report == "" {
		return nil
	}
	report, err := localio.ResolveDestination(plan.Report)
	if err != nil {
		plan.reportErr = fmt.Errorf("resolve report destination: %w", err)
		return nil
	}
	aliased, err := aliasesIndex(report, plan.index, conflicts)
	if err != nil {
		if inspectionFailedSide(err, 0) {
			plan.reportErr = fmt.Errorf("cannot inspect report destination: %w", fsDiagnostic(err))
		} else {
			plan.reportErr = fmt.Errorf("cannot inspect private CLI URL index state to prove the report "+
				"destination is separate from it: %w", fsDiagnostic(err))
		}
		return nil
	}
	if aliased || aliasesInput(report, inputs) {
		plan.reportErr = fmt.Errorf("report path aliases an input or reserved state")
		return nil
	}
	for n, out := range plan.Outputs {
		if err := ctx.Err(); err != nil {
			return err
		}
		target := &plan.targets[n]
		for _, path := range []*string{target.resultPath, out.Path} {
			if path == nil {
				continue
			}
			stage := "save-result-json"
			if path == out.Path {
				stage = "write-output"
			}
			conflict, err := reportPathConflict(report, out.Input.URL != "", *path, conflicts)
			switch {
			case err == nil && conflict:
				plan.reportErr = fmt.Errorf("report path conflicts with %s", localio.QuotePath(*path))
				return nil
			case err == nil:
			case inspectionFailedSide(err, 0):
				// The report location itself cannot be inspected.
				plan.reportErr = fmt.Errorf("cannot inspect report destination for conflicts with %s: %w",
					localio.QuotePath(*path), fsDiagnostic(err))
				return nil
			default:
				// Only this input's path is uninspectable: stage it and keep the report.
				fail(n, inspectionFailure(err, 1, stage, *path))
			}
		}
	}
	return nil
}

// reportPathConflict compares the resolved report with one destination. A
// destination that cannot be resolved is reported as the second side.
func reportPathConflict(report string, remote bool, path string, conflicts pathComparer) (bool, error) {
	resolved, err := localio.ResolveDestination(path)
	if err != nil {
		return false, inspectionError(1, path, err)
	}
	return conflicts(report, false, resolved, remote)
}

// indexInspectionFailure stages an aliasesIndex inspection failure for the
// destination's owner. When only the private state failed, the destination is
// named and the detail says the uninspectable path is private index state.
func indexInspectionFailure(err error, stage, path string) error {
	if inspectionFailedSide(err, 0) {
		return inspectionFailure(err, 0, stage, path)
	}
	return &destinationCheckError{
		path: path, stage: stage, err: err,
		detail: "the uninspectable path is private CLI URL index state, so this destination " +
			"could not be proven separate from it",
	}
}

// aliasesIndex reports whether path overlaps private URL index state. In a
// returned inspection error, path is side 0 and the private state is side 1.
func aliasesIndex(path string, index urlIndex, conflicts pathComparer) (bool, error) {
	for _, state := range []string{
		index.path, index.keyPath, index.path + ".lock", filepath.Join(filepath.Dir(index.path), ".cu-url-locks"),
	} {
		resolved, err := localio.ResolveDestination(state)
		if err != nil {
			return true, nil // Fail closed when private state cannot be located.
		}
		conflict, err := conflicts(path, false, resolved, false)
		if err != nil {
			return false, err // Neither separation nor overlap is proven; callers fail closed.
		}
		if conflict {
			return true, nil
		}
	}
	return false, nil
}

// sharedResult reports whether the JSON output and saved result are one destination.
func sharedResult(out Output, target resultTarget, plan *Plan) bool {
	if plan.LLMInput || out.Path == nil || target.resultPath == nil {
		return false
	}
	if target.sharedOutput {
		return true
	}
	output, outputErr := localio.ResolveDestination(*out.Path)
	result, resultErr := localio.ResolveDestination(*target.resultPath)
	return outputErr == nil && resultErr == nil && output == result
}

// CheckDestinations rejects unsafe single-input paths or unusable report destinations before opening a session.
func (p Plan) CheckDestinations() error {
	if err := p.checkReport(true); err != nil {
		return err
	}
	if len(p.targets) != 1 || p.Report != "" {
		return nil
	}
	out, target := p.Outputs[0], p.targets[0]
	if target.err != nil {
		return invalid("invalid_result_destination", target.err.Error())
	}
	shared := sharedResult(out, target, &p)
	if out.Path != nil && !shared {
		exists, err := localio.Check(*out.Path)
		if err != nil {
			return invalid("invalid_result_destination", filesystemDestinationError(
				"write-output", *out.Path, "inspect", err,
			).Error())
		}
		if exists && p.Existing != "reanalyze" {
			return nil
		}
	}
	for _, path := range []*string{target.resultPath, out.Path} {
		if !shared && path == out.Path {
			continue
		}
		if path != nil {
			if _, err := localio.Check(*path); err != nil {
				return invalid("invalid_result_destination", filesystemDestinationError(
					"save-result-json", *path, "inspect", err,
				).Error())
			}
		}
	}
	return nil
}

func outcomeFor(plan *Plan, out Output, target resultTarget) (status, reason string, outputExists bool, err error) {
	if target.err != nil {
		return "failed", "", false, target.err
	}
	check := func(path *string, stage string) (bool, error) {
		if path == nil {
			return false, nil
		}
		exists, err := localio.Check(*path)
		if err != nil {
			return false, &destinationCheckError{path: *path, stage: stage, err: err}
		}
		return exists, nil
	}
	shared := sharedResult(out, target, plan)
	if !shared {
		outputExists, err = check(out.Path, "write-output")
		if err != nil {
			return "failed", "", false, err
		}
		if outputExists {
			switch plan.Existing {
			case "reuse":
				reason := "requested output already exists"
				if target.resultPath != nil {
					reason = fmt.Sprintf("requested output already exists at %s; "+
						"no result JSON was written (planned result JSON path: %s). "+
						"To create a missing result, choose a different output destination.",
						localio.QuotePath(*out.Path), localio.QuotePath(*target.resultPath))
				}
				return "skipped", reason, true, nil
			case "reuse-only":
				return "failed", "", true, fmt.Errorf(
					"requested output already exists: %s; choose another output", localio.QuotePath(*out.Path))
			}
		}
	}
	resultExists, err := check(target.resultPath, "save-result-json")
	if plan.Existing == "error" && !shared && outputExists {
		message := "requested output already exists: " + localio.QuotePath(*out.Path)
		if resultExists {
			message += "; result JSON already exists: " + localio.QuotePath(*target.resultPath)
		}
		return "failed", "", true, errors.New(message + "; choose another output or use -f/--force")
	}
	if err != nil {
		return "failed", "", false, err
	}
	if shared {
		outputExists = resultExists
	}
	switch plan.Existing {
	case "reuse":
		if resultExists {
			// A shared URL result is still verified so a pending index entry can be recovered.
			if shared && target.remote == nil {
				return "skipped", "requested JSON result already exists at " + localio.QuotePath(*target.resultPath) +
					"; it was not validated for this request", true, nil
			}
			return "reused", "", false, nil
		}
	case "error":
		if resultExists {
			reason := "result JSON already exists at " + localio.QuotePath(*target.resultPath) +
				"; it was not validated for this request, so its analyzer may differ"
			switch {
			case target.remote == nil || target.completed:
				reason += "; use -u to reuse it or -f to analyze again"
			case target.remote.recoverable:
				reason += "; use -u to finish index recovery if the saved bytes match, or -f to analyze again"
			default:
				reason += "; use -f to analyze again"
			}
			reason += "; to change the default, set CU_ON_EXISTS (see: azd ai cu config set --help)"
			return "skipped", reason, outputExists, nil
		}
	case "reuse-only":
		if !resultExists {
			if target.remote != nil {
				return "failed", "", false, fmt.Errorf(
					"no saved result JSON at %s; use -u if you want to analyze this URL",
					localio.QuotePath(*target.resultPath))
			}
			return "failed", "", false, fmt.Errorf(
				"no saved result JSON at %s; use -f/--force to analyze again if needed",
				localio.QuotePath(*target.resultPath))
		}
		return "reused", "", outputExists, nil
	case "reanalyze":
		if outputExists && !shared && target.remote != nil && target.remote.generatedOutput && !target.completed {
			return "failed", "", true, fmt.Errorf(
				"generated output %s already exists; move it or choose an exact --output-file", localio.QuotePath(*out.Path))
		}
	}
	return "analyzed", "", outputExists, nil
}

type destinationCheckError struct {
	path, stage string
	err         error
	// detail optionally explains whose path was checked when the path that
	// failed inspection is not simply this input's destination.
	detail string
}

func (e *destinationCheckError) Error() string {
	return filesystemDestinationErrorDetail(e.stage, e.path, "inspect", e.err, e.detail).Error()
}

func (e *destinationCheckError) Unwrap() error { return e.err }
