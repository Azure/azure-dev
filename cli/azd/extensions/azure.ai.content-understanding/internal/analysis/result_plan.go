// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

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
	NoResult, ExplicitPolicy    bool
	DryRun                      bool
}

type resultTarget struct {
	resultPath *string
	remote     *remoteTarget
	completed  bool
	err        error
}

type remoteTarget struct {
	index           urlIndex
	source          urlSource
	scope, name     string
	outputDirectory string
	generatedOutput bool
	serialNames     bool
	recoverable     bool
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
	if options.NoResult && (options.Existing == "reuse" || options.ResultFile != "" || options.ResultDirectory != "") {
		return Plan{}, invalid("conflicting_analyze_options",
			"--no-result-json cannot be used with reuse or result destinations.")
	}
	wd, err := os.Getwd()
	if err != nil {
		return Plan{}, fmt.Errorf("resolve current working directory: %w", err)
	}
	plan := Plan{
		Existing: options.Existing, LLMInput: options.LLMInput, Report: options.Report,
		workingDir: wd, targets: make([]resultTarget, len(inputs)), Outputs: make([]Output, len(inputs)),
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
	var (
		state    urlIndexState
		key      []byte
		indexErr error
		loaded   bool
	)
	claimed := map[string]bool{}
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
		case !options.LLMInput && options.Directory != "":
			dir = options.Directory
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
		if options.Existing == "reuse" && !options.ExplicitPolicy {
			target.err = invalid("configured_url_reuse", "Configuration cannot reuse a URL result; pass -u explicitly.")
			continue
		}
		if configErr != nil {
			target.err = fmt.Errorf("resolve private CLI storage: %w", configErr)
			continue
		}
		source, err := describeURL(input.URL)
		if err != nil {
			target.err = err
			continue
		}
		if !loaded {
			if options.DryRun {
				state, key, indexErr = index.load()
			} else {
				state, key, indexErr = index.loadConsistent(ctx)
			}
			loaded = true
		}
		if indexErr != nil {
			target.err = indexErr
			continue
		}
		dir, err = filepath.Abs(dir)
		if err != nil {
			target.err = err
			continue
		}
		scope := "dir:" + pathKey(dir, wd)
		if exact != "" {
			// Preserve the explicitly supplied spelling of the path on case-insensitive filesystems.
			exact, err = filepath.Abs(exact)
			if err != nil {
				target.err = err
				continue
			}
			scope = "file:" + pathKey(exact, wd)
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
		if options.Existing == "reuse" && state.Entries[id].Path == "" {
			target.err = fmt.Errorf("no indexed URL result; use -f/--force to analyze again if needed")
			continue
		}
		entry, err := index.planEntry(ctx, state.Entries, id, source, scope, dir, exact, claimed, options.DryRun)
		if entry.Path != "" {
			target.resultPath = new(entry.Path)
			if options.Directory != "" {
				out.Path = new(filepath.Join(options.Directory, entry.Name) + suffix)
			}
		}
		if err != nil {
			target.err = err
			continue
		}
		target.completed = entry.Digest != ""
		target.remote = &remoteTarget{
			index: index, source: source, scope: scope, name: entry.Name, outputDirectory: options.Directory,
			generatedOutput: options.Directory != "", serialNames: exact == "" && source.blobPath == "",
			recoverable: entry.Expected != "",
		}
		claimed[urlPathKey(entry.Path, wd)] = true
	}
	if options.NoResult {
		if err := resolveNoResultOutputCollisions(&plan); err != nil {
			return Plan{}, err
		}
	}
	validateResultPaths(&plan, inputs, index)
	return plan, nil
}

func resolveNoResultOutputCollisions(plan *Plan) error {
	destinations := make(map[string][]int)
	reserved := make(map[string]bool)
	remoteDestinations := make(map[string]bool)
	for index, output := range plan.Outputs {
		if output.Path == nil {
			continue
		}
		key := pathKey(*output.Path, plan.workingDir)
		destinations[key] = append(destinations[key], index)
		reserved[key] = true
		if output.Input.URL != "" {
			remoteDestinations[urlPathKey(*output.Path, plan.workingDir)] = true
		}
	}

	var collisions []int
	for _, indexes := range destinations {
		if len(indexes) < 2 {
			continue
		}
		hasRemote := false
		for _, index := range indexes {
			if plan.Outputs[index].Input.URL != "" {
				hasRemote = true
				break
			}
		}
		if hasRemote || remoteDestinations[urlPathKey(*plan.Outputs[indexes[0]].Path, plan.workingDir)] {
			continue
		}
		collisions = append(collisions, indexes...)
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
			key := pathKey(candidate, plan.workingDir)
			if !reserved[key] {
				reserved[key] = true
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

func validateResultPaths(plan *Plan, inputs []Input, index urlIndex) {
	type owner struct {
		n      int
		path   string
		remote bool
	}
	var paths []owner
	for n, out := range plan.Outputs {
		target := &plan.targets[n]
		remote := out.Input.URL != ""
		for _, path := range []*string{target.resultPath, out.Path} {
			if path == nil || (path == out.Path && sharedResult(out, *target, plan)) {
				continue
			}
			if aliasesIndex(*path, plan.workingDir, index) ||
				AliasesInput(*path, inputs, plan.workingDir) {
				target.err = fmt.Errorf("destination %q aliases an input or reserved state", *path)
				continue
			}
			for _, other := range paths {
				if pathsConflict(*path, remote, other.path, other.remote, plan.workingDir) {
					conflict := fmt.Errorf("destinations %q and %q conflict", *path, other.path)
					target.err = errors.Join(target.err, conflict)
					plan.targets[other.n].err = errors.Join(plan.targets[other.n].err, conflict)
				}
			}
			paths = append(paths, owner{n: n, path: *path, remote: remote})
		}
	}
	if plan.Report == "" {
		return
	}
	if AliasesInput(plan.Report, inputs, plan.workingDir) || aliasesIndex(plan.Report, plan.workingDir, index) {
		plan.reportErr = fmt.Errorf("report path aliases an input or reserved state")
		return
	}
	for _, path := range paths {
		if pathsConflict(plan.Report, false, path.path, path.remote, plan.workingDir) {
			plan.reportErr = fmt.Errorf("report path conflicts with %q", path.path)
			return
		}
	}
	exists, err := localio.Check(plan.Report)
	if exists {
		err = errors.New("report file already exists")
	}
	plan.reportErr = err
}

func validateRuntimeResultPaths(plan *Plan, current int, out Output, target resultTarget) error {
	inputs := make([]Input, len(plan.Outputs))
	for n := range plan.Outputs {
		inputs[n] = plan.Outputs[n].Input
	}
	var index urlIndex
	if target.remote != nil {
		index = target.remote.index
	}
	remote := out.Input.URL != ""
	shared := sharedResult(out, target, plan)
	for _, path := range []*string{target.resultPath, out.Path} {
		if path == nil || (path == out.Path && shared) {
			continue
		}
		if aliasesIndex(*path, plan.workingDir, index) || AliasesInput(*path, inputs, plan.workingDir) {
			return fmt.Errorf("destination %q aliases an input or reserved state", *path)
		}
		for n := range plan.Outputs {
			if n == current {
				continue
			}
			otherTarget := plan.targets[n]
			if otherTarget.remote != nil && otherTarget.remote.serialNames {
				continue
			}
			otherOut := plan.Outputs[n]
			for _, otherPath := range []*string{otherTarget.resultPath, otherOut.Path} {
				if otherPath == nil || (otherPath == otherOut.Path &&
					sharedResult(otherOut, otherTarget, plan)) {
					continue
				}
				if pathsConflict(
					*path, remote, *otherPath, otherOut.Input.URL != "", plan.workingDir,
				) {
					return fmt.Errorf("destinations %q and %q conflict", *path, *otherPath)
				}
			}
		}
		if plan.Report != "" && pathsConflict(plan.Report, false, *path, remote, plan.workingDir) {
			return fmt.Errorf("report path conflicts with %q", *path)
		}
	}
	return nil
}

func pathsConflict(first string, firstRemote bool, second string, secondRemote bool, workingDir string) bool {
	firstKey, secondKey := pathKey(first, workingDir), pathKey(second, workingDir)
	if firstRemote || secondRemote {
		firstKey, secondKey = urlPathKey(first, workingDir), urlPathKey(second, workingDir)
	}
	return pathsOverlap(firstKey, secondKey) || sameExistingFile(first, second)
}

func aliasesIndex(path, wd string, index urlIndex) bool {
	key := pathKey(path, wd)
	for _, state := range []string{
		index.path, index.keyPath, index.path + ".lock", filepath.Join(filepath.Dir(index.path), ".cu-url-locks"),
	} {
		if pathsOverlap(key, pathKey(state, wd)) || sameExistingFile(path, state) {
			return true
		}
	}
	return false
}

func sharedResult(out Output, target resultTarget, plan *Plan) bool {
	return !plan.LLMInput && out.Path != nil && target.resultPath != nil &&
		pathKey(*out.Path, plan.workingDir) == pathKey(*target.resultPath, plan.workingDir)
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

func pathsOverlap(a, b string) bool {
	sep := string(filepath.Separator)
	return a == b || strings.HasPrefix(a, b+sep) || strings.HasPrefix(b, a+sep)
}

func sameExistingFile(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	return err == nil && os.SameFile(first, second)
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
			case "skip":
				reason := "requested output already exists"
				if target.remote != nil {
					reason = fmt.Sprintf("requested output already exists at %q; planned result JSON path: %q",
						*out.Path, *target.resultPath)
				}
				return "skipped", reason, true, nil
			case "reuse":
				return "failed", "", true, fmt.Errorf(
					"requested output already exists: %q; choose another output", *out.Path)
			case "error":
				return "failed", "", true, fmt.Errorf(
					"requested output already exists: %q; choose another output or use -f", *out.Path)
			}
		}
	}
	resultExists, err := check(target.resultPath, "save-result-json")
	if err != nil {
		return "failed", "", false, err
	}
	if shared {
		outputExists = resultExists
	}
	switch plan.Existing {
	case "skip":
		if resultExists && target.remote != nil {
			reason := fmt.Sprintf("result JSON already exists at %q", *target.resultPath)
			if target.remote.recoverable {
				reason += "; use -u or --on-existing reuse to finish index recovery if the saved bytes match"
			} else if target.completed {
				reason += "; use -u or --on-existing reuse to reuse it"
			}
			return "skipped", reason, false, nil
		}
		if resultExists {
			if shared {
				return "skipped", "requested JSON result already exists", true, nil
			}
			return "reused", "", false, nil
		}
	case "error":
		if resultExists {
			reason := fmt.Sprintf("result JSON already exists at %q", *target.resultPath)
			if target.remote == nil {
				reason += "; use -u or --on-existing reuse, -f/--force or --on-existing reanalyze, " +
					"or set CU_ON_EXISTS=reuse"
			} else {
				if target.remote.recoverable {
					reason += "; use -u or --on-existing reuse to finish index recovery if the saved bytes match"
				} else if target.completed {
					reason += "; use -u or --on-existing reuse"
				}
				reason += "; use -f/--force or --on-existing reanalyze"
			}
			return "skipped", reason, outputExists, nil
		}
	case "reuse":
		if !resultExists {
			return "failed", "", false, errors.New("no saved result JSON; use -f to analyze again if needed")
		}
		return "reused", "", outputExists, nil
	case "reanalyze":
		if outputExists && !shared && target.remote != nil && target.remote.generatedOutput && !target.completed {
			return "failed", "", true, fmt.Errorf(
				"generated output %q already exists; move it or choose an exact --output-file", *out.Path)
		}
	}
	return "analyzed", "", outputExists, nil
}

type destinationCheckError struct {
	path, stage string
	err         error
}

func (e *destinationCheckError) Error() string {
	return filesystemDestinationError(e.stage, e.path, "inspect", e.err).Error()
}

func (e *destinationCheckError) Unwrap() error { return e.err }
