// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/spf13/cobra"

	"azure.ai.models/internal/client"
	"azure.ai.models/internal/preflight"
)

// Canary builds can override this version at link time.
var validationAPIVersion = "2025-11-15-preview"

type validationFlags struct {
	target, weightType, baseModel, source, output, savePayload string
	projectEndpoint                                            string
}

type validationAPI interface {
	PrepareModelValidation(context.Context, preflight.PrepareRequest) (preflight.PrepareResponse, error)
	AssessModelValidation(context.Context, preflight.Payload) (preflight.AssessResponse, error)
}

func newValidateCommand() *cobra.Command {
	var flags validationFlags
	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Check a local FullWeight model package for managed compute compatibility",
		Long: `Check a local model package against its claimed registry base for Foundry managed compute.
Only metadata (including selected tokenizer files and SafeTensors headers) is sent.
No model weights are uploaded and no model is created or deployed.
Registration validates the package again after upload.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := flags.validate(cmd); err != nil {
				return err
			}
			if validationAPIVersion == "" {
				return errors.New("model validation API version is not configured in this build")
			}
			ctx := azdext.WithAccessToken(cmd.Context())
			pkg, err := preflight.OpenPackage(ctx, flags.source)
			if err != nil {
				return err
			}
			defer pkg.Close()
			destination, err := pkg.PayloadDestination(flags.savePayload)
			if err != nil {
				return err
			}
			project := &customFlags{projectEndpoint: flags.projectEndpoint}
			hostNoPrompt, _ := strconv.ParseBool(os.Getenv("AZD_NO_PROMPT"))
			allowPrompt := !rootFlags.NoPrompt && !hostNoPrompt
			if err := resolveProjectEndpointWithOptions(ctx, project, allowPrompt, cmd.ErrOrStderr()); err != nil {
				return err
			}
			if project.projectEndpoint == "" {
				return errors.New("no project endpoint was selected; supply --project-endpoint")
			}
			credential, err := azidentity.NewAzureDeveloperCLICredential(&azidentity.AzureDeveloperCLICredentialOptions{
				AdditionallyAllowedTenants: []string{"*"},
			})
			if err != nil {
				return fmt.Errorf("create Azure credential: %w", err)
			}
			foundry, err := client.NewValidationClient(project.projectEndpoint, validationAPIVersion, credential)
			if err != nil {
				return err
			}
			return runValidation(ctx, cmd.OutOrStdout(), cmd.ErrOrStderr(), foundry, pkg, flags, destination)
		},
	}
	cmd.Flags().StringVar(&flags.target, "target", "", "Validation target (managed-compute only)")
	cmd.Flags().StringVar(&flags.weightType, "weight-type", "", "Model weight type (FullWeight only)")
	cmd.Flags().StringVar(&flags.baseModel, "base-model", "", "Full azureml:// registry model ID with a version or label")
	cmd.Flags().StringVar(&flags.source, "source", "", "Local folder containing the model package")
	cmd.Flags().StringVar(&flags.projectEndpoint, "project-endpoint", "", "Azure AI Foundry project endpoint URL")
	cmd.Flags().StringVarP(&flags.output, "output", "o", "text", "Result format (text or json)")
	cmd.Flags().StringVar(&flags.savePayload, "save-payload", "", "Save the sensitive Assess body to a new file outside --source")
	for _, name := range []string{"target", "weight-type", "base-model", "source"} {
		_ = cmd.MarkFlagRequired(name)
	}
	return cmd
}

func (f validationFlags) validate(cmd *cobra.Command) error {
	if f.target != preflight.Target {
		return errors.New("--target must be managed-compute")
	}
	if f.weightType != preflight.WeightType {
		return errors.New("--weight-type must be FullWeight")
	}
	if !preflight.IsRegistryModelID(f.baseModel, false) {
		return errors.New("--base-model must be azureml://registries/<registry>/models/<model>/versions/<version> or /labels/<label>")
	}
	if strings.TrimSpace(f.source) == "" || strings.Contains(f.source, "://") {
		return errors.New("--source must be a local model folder, not a URL")
	}
	if f.output != "text" && f.output != "json" {
		return errors.New("--output must be text or json")
	}
	for _, name := range []string{"project-endpoint", "save-payload"} {
		if cmd.Flags().Changed(name) && strings.TrimSpace(cmd.Flags().Lookup(name).Value.String()) == "" {
			return fmt.Errorf("--%s cannot be empty", name)
		}
	}
	return nil
}

type validationSource struct {
	Path              string `json:"path"`
	FileCount         int    `json:"fileCount"`
	TotalBytes        int64  `json:"totalBytes"`
	MetadataBytesSent int    `json:"metadataBytesSent"`
}

type validationOutput struct {
	Assessed        bool                       `json:"assessed"`
	ExitCode        int                        `json:"exitCode"`
	Source          validationSource           `json:"source"`
	RequestedBase   string                     `json:"requestedBase"`
	Reason          string                     `json:"reason,omitempty"`
	Result          json.RawMessage            `json:"result,omitempty"`
	ArtifactProfile *preflight.ArtifactProfile `json:"artifactProfile,omitempty"`
}

type assessmentSummary struct {
	ResolvedBase string              `json:"resolvedBase"`
	Status       string              `json:"status"`
	Ruleset      string              `json:"ruleset"`
	Checks       map[string]string   `json:"checks"`
	Findings     []validationFinding `json:"findings"`
}

type validationFinding struct {
	Kind        string `json:"kind"`
	Code        string `json:"code"`
	Subject     string `json:"subject"`
	Message     string `json:"message"`
	Remediation string `json:"remediation"`
}

func runValidation(
	ctx context.Context, out, progress io.Writer, api validationAPI, pkg *preflight.Package, flags validationFlags, destination string,
) error {
	if flags.output == "json" {
		progress = io.Discard
	}
	source := validationSource{Path: flags.source, FileCount: pkg.FileCount(), TotalBytes: pkg.TotalBytes()}
	fmt.Fprintf(progress, "Extracting metadata from %s\n  Files in package:     %d (%s)\n",
		terminalText(source.Path), source.FileCount, formatValidationSize(source.TotalBytes))
	prepared, err := api.PrepareModelValidation(ctx, preflight.PrepareRequest{
		Target: flags.target, WeightType: flags.weightType, BaseModel: flags.baseModel,
		AvailableTokenizerFiles: pkg.AvailableTokenizerFiles(),
	})
	if err != nil {
		return err
	}
	if prepared.Ready == nil {
		return errors.New("Prepare response did not specify whether validation is ready")
	}
	result := validationOutput{Source: source, RequestedBase: flags.baseModel}
	if !*prepared.Ready {
		return writeNotAssessed(out, flags.output, result, prepared.Reason)
	}
	if !preflight.IsRegistryModelID(prepared.ResolvedBase, true) {
		return errors.New("Prepare did not return a concrete registry model version")
	}
	payload, err := pkg.BuildPayload(ctx, prepared)
	if err != nil {
		return err
	}
	if destination != "" {
		if err := pkg.SavePayload(destination, payload.Body); err != nil {
			return err
		}
	}
	fmt.Fprintf(progress, "  SafeTensors headers:  %d\n  Metadata to send:     %s (no weight data)\n",
		payload.ShardCount, formatValidationSize(int64(len(payload.Body))))
	fmt.Fprintln(progress, "Validating against the resolved base model...")
	assessed, err := api.AssessModelValidation(ctx, payload)
	if err != nil {
		return err
	}
	result.Source.MetadataBytesSent = len(payload.Body)
	if assessed.Assessed == nil {
		return errors.New("Assess response did not specify whether validation ran")
	}
	if !*assessed.Assessed {
		return writeNotAssessed(out, flags.output, result, assessed.Reason)
	}
	var summary assessmentSummary
	if err := json.Unmarshal(assessed.Result, &summary); err != nil || summary.Status == "" {
		return errors.New("Assess response is missing a valid compatibility result")
	}
	result.ExitCode = summary.exitCode()
	if summary.ResolvedBase != prepared.ResolvedBase &&
		(summary.ResolvedBase != "" || result.ExitCode == 0 || result.ExitCode == 2) {
		return errors.New("Assess response did not match the base version pinned by Prepare")
	}
	result.Assessed = true
	result.Result = assessed.Result
	if summary.ResolvedBase == "" {
		summary.ResolvedBase = prepared.ResolvedBase
		if flags.output == "json" {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(assessed.Result, &fields); err != nil {
				return fmt.Errorf("decode compatibility result fields: %w", err)
			}
			base, err := json.Marshal(summary.ResolvedBase)
			if err != nil {
				return fmt.Errorf("encode resolved base: %w", err)
			}
			fields["resolvedBase"] = base
			result.Result, err = json.Marshal(fields)
			if err != nil {
				return fmt.Errorf("encode compatibility result: %w", err)
			}
		}
	}
	result.ArtifactProfile = assessed.ArtifactProfile
	return writeValidationResult(out, flags.output, result, summary)
}

func (s assessmentSummary) exitCode() int {
	switch s.Status {
	case "mismatch":
		return 3
	case "validated", "validated_with_warnings":
		for _, name := range []string{"package", "configuration", "weightStructure", "tokenizer"} {
			if _, ok := s.Checks[name]; !ok {
				return 4
			}
		}
		for _, check := range s.Checks {
			switch check {
			case "pass", "not_applicable":
			case "warning":
				if s.Status == "validated" {
					return 4
				}
			default:
				return 4
			}
		}
		if s.Status == "validated_with_warnings" {
			return 2
		}
		return 0
	default:
		return 4
	}
}

func writeNotAssessed(out io.Writer, format string, result validationOutput, reason string) error {
	if reason == "" {
		return errors.New("validation response did not explain why assessment could not run")
	}
	result.ExitCode, result.Reason = 4, reason
	return writeValidationResult(out, format, result, assessmentSummary{})
}

func writeValidationResult(out io.Writer, format string, result validationOutput, summary assessmentSummary) error {
	if format == "json" {
		if err := json.NewEncoder(out).Encode(result); err != nil {
			return fmt.Errorf("write validation result: %w", err)
		}
	} else if _, err := io.WriteString(out, formatValidationReport(result, summary)); err != nil {
		return fmt.Errorf("write validation result: %w", err)
	}
	if result.ExitCode != 0 {
		return validationExit{result.ExitCode}
	}
	return nil
}

func formatValidationReport(result validationOutput, summary assessmentSummary) string {
	var text strings.Builder
	if !result.Assessed {
		fmt.Fprintf(&text, "\nResult: NOT ASSESSED\nReason: %s\n", terminalText(result.Reason))
	} else {
		status := "UNVERIFIED"
		switch result.ExitCode {
		case 0:
			status = "VALIDATED"
		case 2:
			status = "VALIDATED WITH WARNINGS"
		case 3:
			status = "MISMATCH"
		}
		fmt.Fprintf(&text, "\nResult: %s", status)
		if summary.Ruleset != "" {
			fmt.Fprintf(&text, " (ruleset %s)", terminalText(summary.Ruleset))
		}
		fmt.Fprintln(&text)
	}
	if result.RequestedBase != summary.ResolvedBase {
		fmt.Fprintf(&text, "Requested base: %s\n", terminalText(result.RequestedBase))
	}
	if summary.ResolvedBase != "" {
		fmt.Fprintf(&text, "Resolved base:  %s\n", terminalText(summary.ResolvedBase))
	}
	if result.Assessed {
		if profile := result.ArtifactProfile; profile != nil {
			fmt.Fprintf(&text, "Artifact classification: %s\n", terminalText(profile.Category))
			if len(profile.Signals) > 0 {
				fmt.Fprintln(&text, "Signals:")
				for _, signal := range profile.Signals {
					fmt.Fprintf(&text, "  %s\n", terminalText(signal))
				}
			}
		}
		table := tabwriter.NewWriter(&text, 0, 0, 2, ' ', 0)
		fmt.Fprintln(table, "\n  Check\tResult")
		for _, name := range []string{"package", "configuration", "weightStructure", "tokenizer"} {
			check := summary.Checks[name]
			if check == "" {
				check = "not reported"
			}
			fmt.Fprintf(table, "  %s\t%s\n", name, terminalText(check))
		}
		_ = table.Flush()
		if result.ExitCode == 4 && summary.Status != "unverified" {
			switch summary.Status {
			case "validated", "validated_with_warnings":
				fmt.Fprintln(&text, "\nThe CLI could not confirm a pass from the returned check results.")
			default:
				fmt.Fprintf(&text, "\nUnrecognized server status: %s\n", terminalText(summary.Status))
			}
		}
		writeValidationFindings(&text, summary.Findings)
	}
	fmt.Fprintln(&text, "\nThis is a pre-check. Registration validates the package again after upload.")
	if result.ExitCode == 0 || result.ExitCode == 2 {
		fmt.Fprintln(&text, "Next: use the same project and source folder with the resolved base version above.")
		fmt.Fprintln(&text, `  azd ai models create --project-endpoint "<project-url>" --name "<model-name>"`+
			` --weight-type FullWeight --base-model "<resolved-base-id>" --source "<same-folder>"`)
	}
	return text.String()
}

func writeValidationFindings(text *strings.Builder, findings []validationFinding) {
	if len(findings) == 0 {
		fmt.Fprintln(text, "\nNo findings reported.")
		return
	}
	groups := map[string][]validationFinding{}
	for _, finding := range findings {
		kind := finding.Kind
		switch kind {
		case "failure", "warning", "incomplete":
		default:
			kind = "other"
		}
		groups[kind] = append(groups[kind], finding)
	}
	for _, group := range []struct{ kind, heading string }{
		{"failure", "Failures"}, {"warning", "Warnings"}, {"incomplete", "Could not verify"}, {"other", "Other findings"},
	} {
		items := groups[group.kind]
		if len(items) == 0 {
			continue
		}
		fmt.Fprintf(text, "\n%s (%d)\n", group.heading, len(items))
		for _, finding := range items {
			fmt.Fprintf(text, "  [%s] %s\n    %s\n", terminalText(finding.Code),
				terminalText(finding.Subject), terminalText(finding.Message))
			if finding.Remediation != "" {
				fmt.Fprintf(text, "    Next step: %s\n", terminalText(finding.Remediation))
			}
		}
	}
}

func formatValidationSize(size int64) string {
	const kiB = 1024
	switch {
	case size >= kiB*kiB*kiB:
		return fmt.Sprintf("%.1f GiB", float64(size)/(kiB*kiB*kiB))
	case size >= kiB*kiB:
		return fmt.Sprintf("%.1f MiB", float64(size)/(kiB*kiB))
	case size >= kiB:
		return fmt.Sprintf("%.1f KiB", float64(size)/kiB)
	default:
		return fmt.Sprintf("%d B", size)
	}
}

func terminalText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

type validationExit struct{ code int }

func (e validationExit) Error() string {
	return fmt.Sprintf("model validation returned exit code %d", e.code)
}

// ValidationExitCode distinguishes reported assessment outcomes from command failures.
func ValidationExitCode(err error) (int, bool) {
	exit, ok := errors.AsType[validationExit](err)
	return exit.code, ok
}
