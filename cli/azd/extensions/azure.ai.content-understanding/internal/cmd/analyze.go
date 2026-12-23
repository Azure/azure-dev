// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Defines the analyze command and connects its options to input discovery, execution, and output.

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/config"
	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/exterrors"
	"azure.ai.content-understanding/internal/localio"
	"azure.ai.content-understanding/internal/preview"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/fatih/color"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

type analyzeOptions struct {
	service     config.Options
	input       analysis.InputOptions
	output      analysis.ResultOptions
	pattern     string
	concurrency int
	inline      bool
	usage       bool
	dryRun      bool
	yes         bool
	pretty      bool
	force       bool
	reuse       bool
}

func newAnalyzeCommand(extCtx *azdext.ExtensionContext, open sessionFactory) *cobra.Command {
	options := &analyzeOptions{}
	cmd := &cobra.Command{
		Use: "analyze [INPUTS...]", Short: "Analyze local files, directories, or HTTPS URLs",
		Long: "Analyze local files, directories, or HTTPS URLs using Microsoft Entra authentication.\n\n" +
			"Uses prebuilt-layout when no analyzer is specified or configured.\n" +
			"Results use YAML front matter and Markdown by default. Complete result JSON is saved beside local inputs " +
			"or under ./cu-results/ for URLs unless redirected or opted out.\n" +
			"By default, an existing saved result or requested output fails that input.\n" +
			"Use -u to reuse a saved result, analyzing only when none exists; --on-existing reuse-only never analyzes.\n" +
			"Single-result terminal output is pretty by default, including when redirected.\n" +
			"Use --pretty=false for original content. Do not specify --pretty when saving results.\n" +
			"--llm-input is removed: use --output markdown or json. --output none is no longer supported.\n" +
			"Use --output json for complete JSON; when result JSON is saved, only its path is printed (to stderr).\n" +
			"Use --dry-run to inspect the plan without service calls.",
		Example: `  azd ai cu analyze invoice.pdf -a prebuilt-layout --on-existing error
    Analyze one file with no saved result; creates invoice.pdf.result.json.

  azd ai cu analyze invoice.pdf -a prebuilt-invoice --output json --on-existing error \
    --result-json-file invoice.fields.result.json
    Analyze with a different analyzer and an unused result filename; saves complete JSON without printing it.

  azd ai cu analyze --url "https://example.com/document.pdf" -a prebuilt-layout --on-existing error
    Analyze a URL not yet indexed in this working directory, without downloading it locally.

  azd ai cu analyze --source ./documents --output-dir ./results --result-json-dir ./results --on-existing error
    Analyze immediate files in a directory; start with an unused ./results directory.

  azd ai cu analyze --source ./documents --pattern '*.pdf' --recursive --on-existing error \
    --output-dir ./recursive-results --result-json-dir ./recursive-results
    Analyze matching PDFs recursively; start with an unused ./recursive-results directory.

  azd ai cu analyze invoice.pdf -a prebuilt-layout -u --output markdown --output-file invoice.md
    Render the saved result from the first example to a new Markdown file, without another analysis.

  azd ai cu analyze invoice.pdf -a prebuilt-layout -u --pretty
    Preview the saved result from the first example without another analysis; wide tables use labeled cards.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			err := runAnalyzeCommand(cmd, extCtx, open, options, args)
			if path := analysis.ReportFailurePath(err); path != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "Report destination: %s\n", localio.QuotePath(path))
			}
			return exterrors.FromError(err)
		},
	}
	flags := cmd.Flags()
	flags.StringArrayVar(&options.input.Files, "file", nil, "Local file (repeatable; cannot mix input modes)")
	flags.StringArrayVar(&options.input.Sources, "source", nil, "Directory (repeatable; cannot mix input modes)")
	flags.StringArrayVar(&options.input.URLs, "url", nil, "HTTPS input URL (repeatable; cannot mix input modes)")
	flags.StringVar(&options.pattern, "pattern", "", "Source-relative fnmatch pattern; requires --source")
	flags.BoolVarP(&options.input.Recursive, "recursive", "r", false,
		"Discover files recursively, excluding hidden directories")
	flags.StringVarP(&options.service.DefaultAnalyzer, "analyzer", "a", "",
		"Analyzer ID (default: configured analyzer or prebuilt-layout)")
	flags.StringVar(&options.service.Endpoint, "endpoint", "", "Microsoft Foundry resource endpoint")
	flags.StringVar(&options.service.APIVersion, "api-version", "",
		"CU API version (default: resolved setting or 2025-11-01)")
	flags.BoolVarP(&options.inline, "inline", "i", false, "Use preview inline analysis; never falls back to async")
	flags.BoolVar(&options.usage, "usage", false,
		"Include usage in Markdown front matter, JSON output, and reports")
	flags.BoolVarP(&options.pretty, "pretty", "p", true,
		"Pretty-print terminal output; false keeps original content; do not specify when saving results")
	flags.StringVar(&options.output.File, "output-file", "", "Save one result to this file")
	flags.StringVarP(&options.output.Directory, "output-dir", "d", "", "Save source-relative result files in this directory")
	flags.StringVar(&options.output.Existing, "on-existing", "",
		"Existing results: error, reuse, reuse-only, reanalyze "+
			"(default: CU_ON_EXISTS from process > azd environment > user config > error)")
	flags.StringVar(&options.output.ResultFile, "result-json-file", "",
		"Save or reuse complete result JSON at this exact path")
	flags.StringVar(&options.output.ResultDirectory, "result-json-dir", "", "Directory for complete result JSON")
	flags.BoolVar(&options.output.NoResult, "no-result-json", false, "Do not save or read complete result JSON")
	flags.BoolVarP(&options.reuse, "reuse", "u", false,
		"Reuse a saved result, or analyze if none exists (same as --on-existing reuse)")
	flags.BoolVarP(&options.force, "force", "f", false,
		"Analyze again (same as --on-existing reanalyze; may incur charges; does not control service-side cache reuse)")
	flags.BoolVar(&options.dryRun, "dry-run", false,
		"Plan without analyzing, prompting, creating directories, or writing files")
	flags.BoolVarP(&options.yes, "yes", "y", false, "Confirm batches larger than 50 inputs without prompting")
	flags.StringVar(&options.output.Report, "report-file", "",
		"Save a new cu-cli/analyze-report/v2 report; defaults to a new report for batches; never overwrite")
	flags.IntVarP(&options.concurrency, "concurrency", "j", 4, "Concurrent analyses (1-32)")
	return azdext.RegisterFlagOptions(cmd, azdext.FlagOptions{
		Name: "output", AllowedValues: []string{"default", "markdown", "json"},
		Usage: "Result format: default or markdown (YAML front matter and Markdown), json (complete response; " +
			"by default saved to <input>.result.json, leaving stdout empty; use --no-result-json to print it). " +
			"With json, azd may also report errors as JSON on stderr",
	})
}

func runAnalyzeCommand(
	cmd *cobra.Command, extCtx *azdext.ExtensionContext, open sessionFactory, options *analyzeOptions, args []string,
) error {
	ctx := cmd.Context()
	if err := ctx.Err(); err != nil {
		return err
	}
	switch extCtx.OutputFormat {
	case "default", "markdown":
		options.output.LLMInput = true
	case "json":
		options.output.LLMInput = false
	default:
		return commandError("invalid_output_format", "Unsupported analyze output format: "+extCtx.OutputFormat+".",
			"Use --output default, markdown, or json; none is no longer supported.")
	}
	for _, name := range []string{"output-file", "output-dir"} {
		if cmd.Flags().Changed(name) {
			if cmd.Flags().Changed("pretty") {
				return commandError("conflicting_analyze_options",
					"--pretty is not applicable with --"+name+", even when false.",
					"Remove --pretty to save results, or remove --"+name+" to preview terminal content.")
			}
			options.pretty = false
		}
	}
	if options.dryRun && options.yes {
		return commandError("dry_run_confirmation",
			"--dry-run cannot be combined with --yes.", "Remove --yes when planning.")
	}
	if options.concurrency < 1 || options.concurrency > 32 {
		return commandError("invalid_concurrency", "--concurrency must be between 1 and 32.", "Use -j 1 through -j 32.")
	}
	for _, name := range []string{
		"file", "source", "url", "analyzer",
		"output-file", "output-dir", "report-file", "result-json-file", "result-json-dir",
	} {
		if cmd.Flags().Changed(name) && cmd.Flags().Lookup(name).Value.String() == "" {
			return commandError("empty_analyze_option",
				"Analyze options must not be empty.", "Remove the empty option or supply a value.")
		}
	}
	if options.service.DefaultAnalyzer != "" {
		if err := cuclient.ValidateAnalyzerID(options.service.DefaultAnalyzer); err != nil {
			return err
		}
	}
	options.input.Positional = args
	if cmd.Flags().Changed("pattern") {
		options.input.Pattern = &options.pattern
	}
	inputs, err := analysis.Discover(ctx, options.input)
	if err != nil {
		return err
	}
	options.output.DryRun = options.dryRun
	if err := analysis.ValidateBatchOutputDirectory(inputs, options.output.Directory); err != nil {
		return err
	}
	if err := resolveAnalyzePolicy(cmd, extCtx, options); err != nil {
		return err
	}
	plan, err := analysis.PlanResults(ctx, inputs, options.output)
	if err != nil {
		return err
	}
	if !options.dryRun {
		if err := plan.CheckDestinations(); err != nil {
			return err
		}
	}
	if !options.dryRun && len(plan.Outputs) > 1 {
		if cmd.Flags().Changed("pretty") {
			return commandError("conflicting_analyze_options",
				"--pretty is not applicable when saving batch results, even when false.",
				"Remove --pretty to save batch results, or select one input without a result destination "+
					"to pretty-print terminal content.")
		}
		options.pretty = false
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !options.dryRun && len(inputs) > 50 && !options.yes && extCtx.NoPrompt {
		return commandError("confirmation_required", "Analyzing more than 50 inputs requires cost confirmation.",
			"Pass --yes to confirm the batch in non-interactive mode.")
	}
	session, err := open(cmd, extCtx, options.service)
	if err != nil {
		return err
	}
	defer session.close()
	if session.analyzer == "" {
		return commandError("missing_analyzer",
			"No analyzer was selected.", "Pass --analyzer or configure CU_DEFAULT_ANALYZER.")
	}
	if err := cuclient.ValidateAnalyzerID(session.analyzer); err != nil {
		return err
	}
	mode := cuclient.AnalysisModeAsync
	if options.inline {
		if session.apiVersion == cuclient.DefaultAPIVersion {
			return commandError("inline_requires_preview", "Inline analysis requires a preview API version.",
				"Select a YYYY-MM-DD-preview API version or omit --inline.")
		}
		mode = cuclient.AnalysisModeInline
	}
	if options.dryRun {
		preview, err := plan.PreviewResults(session.analyzer)
		if writeErr := writeAnalyzeJSON(cmd, preview, options.pretty); writeErr != nil {
			return writeErr
		}
		return err
	}
	if len(inputs) > 50 && !options.yes {
		message := fmt.Sprintf("Analyze %d inputs with '%s'? This may incur cost.", len(inputs), session.analyzer)
		confirmed, err := session.confirm(ctx, message)
		if err != nil {
			return err
		}
		if !confirmed {
			return &cuclient.Error{
				Kind: cuclient.ErrorCancelled, Code: "analysis_not_confirmed", Message: "Analysis was not confirmed.",
			}
		}
	}
	progressWriter := cmd.ErrOrStderr()
	if extCtx.Debug {
		progressWriter = nil // SDK debug logs share stderr with progress.
	}
	execution, err := executeAnalysis(ctx, progressWriter, extCtx.OutputFormat,
		func(ctx context.Context, progress func(int, analysis.Input, bool) error) (analysis.Execution, error) {
			return analysis.Execute(ctx, session.client, plan, analysis.RunOptions{
				Analyzer: session.analyzer, APIVersion: session.apiVersion, Mode: mode,
				Concurrency: options.concurrency, Usage: options.usage, Progress: progress,
			})
		})
	if err != nil && len(execution.Records) > 1 && execution.SavedReportPath != "" {
		if _, writeErr := fmt.Fprintf(cmd.ErrOrStderr(), "See the analysis report for per-input outcomes: %s\n",
			localio.QuotePath(execution.SavedReportPath)); writeErr != nil {
			return errors.Join(err, fmt.Errorf("write analysis report location: %w", writeErr))
		}
	}
	for _, record := range execution.Records {
		if record.Warning != "" {
			if writeErr := writeWarning(cmd, extCtx.OutputFormat, record.Warning); writeErr != nil {
				return errors.Join(err, writeErr)
			}
		}
		if record.Reason == "" {
			continue
		}
		var writeErr error
		switch record.Status {
		case "skipped":
			writeErr = writeNotice(cmd, extCtx.OutputFormat, "SKIPPED:", record.Reason)
		case "reused":
			writeErr = writeNotice(cmd, extCtx.OutputFormat, "REUSED:", record.Reason)
		}
		if writeErr != nil {
			return errors.Join(err, fmt.Errorf("write result notice: %w", writeErr))
		}
	}
	if err != nil {
		return err
	}
	if execution.Stream != nil {
		var savedResult *string
		if len(execution.Records) == 1 {
			record := execution.Records[0]
			savedResult = record.ResultPath
			if record.Status == "analyzed" && record.ResultPath != nil {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := writeNotice(cmd, extCtx.OutputFormat, "SAVED:",
					"Result JSON: "+localio.QuotePath(*record.ResultPath)); err != nil {
					return fmt.Errorf("write saved result notice: %w", err)
				}
			}
		}
		if text, ok := execution.Stream.(string); ok && options.output.LLMInput {
			if err := ctx.Err(); err != nil {
				return err
			}
			if options.pretty {
				width, useColor := 80, false
				if file, ok := cmd.OutOrStdout().(*os.File); ok && azdext.IsInteractiveTerminal(file) {
					var err error
					width, _, err = term.GetSize(int(file.Fd())) //nolint:gosec // File descriptor fits in int.
					if err != nil {
						return fmt.Errorf("read preview terminal size: %w", err)
					}
					useColor = !color.NoColor
				}
				return preview.Render(ctx, cmd.OutOrStdout(), text, width, useColor)
			}
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), text); err != nil {
				return fmt.Errorf("write CU result: %w", err)
			}
			return nil
		}
		if savedResult != nil {
			// The saved file is the JSON destination; the notice above or the REUSED notice names it.
			return nil
		}
		return writeAnalyzeJSON(cmd, execution.Stream, options.pretty)
	}
	// Results were written to files; stdout is reserved for results, so outcomes go to stderr and the report.
	return writeSavedNotices(cmd, extCtx.OutputFormat, execution)
}

func writeSavedNotices(cmd *cobra.Command, format string, execution analysis.Execution) error {
	if len(execution.Records) > 1 {
		counts := make(map[string]int)
		for _, record := range execution.Records {
			counts[record.Status]++
		}
		message := fmt.Sprintf("Analyzed %d, reused %d, skipped %d.",
			counts["analyzed"], counts["reused"], counts["skipped"])
		if execution.SavedReportPath != "" {
			message += " Report: " + localio.QuotePath(execution.SavedReportPath)
		}
		return writeNotice(cmd, format, "SUMMARY:", message)
	}
	if len(execution.Records) == 1 {
		record := execution.Records[0]
		if record.Status != "skipped" && record.Output != nil {
			message := localio.QuotePath(*record.Output)
			if record.Status == "analyzed" && record.ResultPath != nil && *record.ResultPath != *record.Output {
				message += "; result JSON: " + localio.QuotePath(*record.ResultPath)
			}
			if err := writeNotice(cmd, format, "SAVED:", message); err != nil {
				return err
			}
		}
	}
	if execution.SavedReportPath != "" {
		return writeNotice(cmd, format, "REPORT:", localio.QuotePath(execution.SavedReportPath))
	}
	return nil
}

func resolveAnalyzePolicy(cmd *cobra.Command, extCtx *azdext.ExtensionContext, options *analyzeOptions) error {
	selected := 0
	for _, flag := range []string{"on-existing", "reuse", "force"} {
		if cmd.Flags().Changed(flag) {
			selected++
		}
	}
	if selected > 1 {
		return commandError("conflicting_analyze_options",
			"--on-existing, -u, and -f/--force cannot be combined.", "Pass only one existing-result policy selector.")
	}
	switch {
	case options.force:
		options.output.Existing = "reanalyze"
	case options.reuse:
		options.output.Existing = "reuse"
	case cmd.Flags().Changed("on-existing"):
	default:
		if value, found := os.LookupEnv("CU_ON_EXISTS"); found {
			options.output.Existing = value
		} else {
			ctx := azdext.WithAccessToken(cmd.Context())
			client, err := openHostClient(ctx)
			if err != nil {
				return err
			}
			defer client.Close()
			value, err := config.LoadExistingPolicy(ctx, client, extCtx.Environment)
			if err != nil {
				return err
			}
			options.output.Existing = value
		}
	}
	return config.ValidateExistingPolicy(options.output.Existing)
}

func writeAnalyzeJSON(cmd *cobra.Command, result any, pretty bool) error {
	if !pretty {
		return writeServiceResult(cmd, "json", result)
	}
	data, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("encode CU result: %w", err)
	}
	useColor := false
	if file, ok := cmd.OutOrStdout().(*os.File); ok {
		useColor = azdext.IsInteractiveTerminal(file) && !color.NoColor
	}
	return preview.RenderJSON(cmd.Context(), cmd.OutOrStdout(), data, useColor)
}
