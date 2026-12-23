// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"

	"azure.ai.content-understanding/internal/config"
	"azure.ai.content-understanding/internal/exterrors"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/log"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/output"
	"github.com/fatih/color"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func warningText(format, text string) string {
	if format == "json" || format == "none" || os.Getenv("NO_COLOR") != "" {
		return text
	}
	return output.WithWarningFormat("%s", text)
}

// noticeLabel matches azd's Suggestion label color for routine outcomes.
func noticeLabel(format, label string) string {
	return actionText(format, label)
}

func actionText(format, text string) string {
	if format == "json" || format == "none" || os.Getenv("NO_COLOR") != "" {
		return text
	}
	return output.WithHighLightFormat("%s", text)
}

func guidanceText(format, text string) string {
	parts := strings.Split(text, "`")
	for i := 1; i < len(parts)-1; i += 2 {
		parts[i] = actionText(format, parts[i])
	}
	return strings.Join(parts, "`")
}

func commentText(format, text string) string {
	if format == "json" || format == "none" || os.Getenv("NO_COLOR") != "" {
		return text
	}
	return output.WithGrayFormat("%s", text)
}

func writeWarning(cmd *cobra.Command, format, message string) error {
	writer := cmd.ErrOrStderr()
	label := diagnosticLabel(format, "Warning:", color.FgYellow, writerIsTerminal(writer))
	_, err := fmt.Fprintln(writer, label, message)
	return err
}

func warningMessage(format, message string) string {
	return warningText(format, "Warning:") + " " + message
}

func writeNotice(cmd *cobra.Command, format, label, message string) error {
	writer := cmd.ErrOrStderr()
	label = diagnosticLabel(format, label, color.FgHiBlue, writerIsTerminal(writer))
	_, err := fmt.Fprintln(writer, label, message)
	return err
}

func writerIsTerminal(writer io.Writer) bool {
	file, ok := writer.(*os.File)
	return ok && azdext.IsInteractiveTerminal(file)
}

func diagnosticLabel(format, label string, style color.Attribute, stderrIsTerminal bool) string {
	return diagnosticText(format, label, style, stderrIsTerminal)
}

func diagnosticText(format, text string, style color.Attribute, stderrIsTerminal bool) string {
	if !stderrIsTerminal || format == "json" || format == "none" ||
		os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return text
	}

	formatted := color.New(style)
	formatted.EnableColor()
	return formatted.Sprint(text)
}

// ValidateInvocation prevents Cobra's unknown-command errors from echoing argument values.
func ValidateInvocation(root *cobra.Command, args []string) error {
	if _, _, err := root.Find(args); err != nil {
		return invalidArguments()
	}
	return nil
}

func invalidArguments() error {
	return exterrors.FromError(commandError("invalid_command_arguments",
		"The command arguments or options are invalid.", "Check the command's --help and correct the arguments."))
}

func argumentError(err error) error {
	safe := exterrors.FromError(err)
	if local, ok := errors.AsType[*azdext.LocalError](safe); ok && local.Code == exterrors.CodeUnexpected {
		return invalidArguments()
	}
	return safe
}

// EchoRedirectedError copies a failure to stderr when stdout is redirected. In text mode the azd host
// (AZD_SERVER) prints reported extension errors to stdout, so `> out.md` would hide them from the terminal.
func EchoRedirectedError(cmd *cobra.Command, args []string, err error) error {
	if err == nil || os.Getenv("AZD_SERVER") == "" {
		return err
	}
	stdout, stdoutOK := cmd.OutOrStdout().(*os.File)
	stderr, stderrOK := cmd.ErrOrStderr().(*os.File)
	if !stdoutOK || !stderrOK || azdext.IsInteractiveTerminal(stdout) || hostOutputIsJSON(args) {
		return err
	}
	if stdoutInfo, statErr := stdout.Stat(); statErr == nil {
		if stderrInfo, statErr := stderr.Stat(); statErr == nil && sameOutput(stdoutInfo, stderrInfo) {
			return err
		}
	}
	message := azdext.ErrorMessage(err)
	if message == "" {
		message = err.Error()
	}
	stderrIsTerminal := writerIsTerminal(stderr)
	errorText := diagnosticText("", "ERROR: "+message, color.FgRed, stderrIsTerminal)
	_, _ = fmt.Fprintln(stderr, errorText)
	if suggestion := azdext.ErrorSuggestion(err); suggestion != "" {
		_, _ = fmt.Fprintln(stderr, diagnosticLabel("", "Suggestion:", color.FgHiBlue, writerIsTerminal(stderr)),
			strings.TrimPrefix(suggestion, "Suggestion: "))
	}
	return err
}

// sameOutput reports whether stdout and stderr share a destination. Windows reports no
// file identity for pipes or consoles, so os.SameFile treats any two of them as equal.
func sameOutput(stdout, stderr os.FileInfo) bool {
	if runtime.GOOS == "windows" && (!stdout.Mode().IsRegular() || !stderr.Mode().IsRegular()) {
		return false
	}
	return os.SameFile(stdout, stderr)
}

// hostOutputIsJSON mirrors azd's pre-parse of --output; JSON-mode hosts already print errors to stderr.
func hostOutputIsJSON(args []string) bool {
	flags := pflag.NewFlagSet("azd", pflag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.ParseErrorsAllowlist = pflag.ParseErrorsAllowlist{UnknownFlags: true}
	value := flags.StringP("output", "o", "", "")
	_ = flags.Parse(args)
	return strings.EqualFold(strings.TrimSpace(*value), "json")
}

func protectCommandErrors(command *cobra.Command) {
	command.SetFlagErrorFunc(func(cmd *cobra.Command, _ error) error {
		return EchoRedirectedError(cmd, os.Args[1:], invalidArguments())
	})
	if validate := command.Args; validate != nil {
		command.Args = func(cmd *cobra.Command, args []string) error {
			return EchoRedirectedError(cmd, os.Args[1:], argumentError(validate(cmd, args)))
		}
	}
	for _, callback := range []*func(*cobra.Command, []string) error{
		&command.PersistentPreRunE, &command.PreRunE,
	} {
		if run := *callback; run != nil {
			*callback = func(cmd *cobra.Command, args []string) error {
				return EchoRedirectedError(cmd, os.Args[1:], argumentError(run(cmd, args)))
			}
		}
	}
	if run := command.RunE; run != nil {
		command.RunE = func(cmd *cobra.Command, args []string) error {
			return EchoRedirectedError(cmd, os.Args[1:], protectedRun(cmd, args, run))
		}
	}
	for _, child := range command.Commands() {
		protectCommandErrors(child)
	}
}

func protectedRun(cmd *cobra.Command, args []string, run func(*cobra.Command, []string) error) error {
	if cmd.Flags().Lookup("endpoint") != nil && cmd.Flags().Changed("environment") {
		environment, err := cmd.Flags().GetString("environment")
		if err != nil {
			return invalidArguments()
		}
		if environment == "" {
			return exterrors.FromError(commandError("empty_setting", "--environment must not be empty.",
				"Select an existing environment, or omit --environment for projectless use."))
		}
	}
	for flag, setting := range map[string]string{"endpoint": "CU_ENDPOINT", "api-version": "CU_API_VERSION"} {
		if cmd.Flags().Changed(flag) {
			value, err := cmd.Flags().GetString(flag)
			if err != nil {
				return invalidArguments()
			}
			if err := config.ValidateSetting(setting, value); err != nil {
				return exterrors.FromError(err)
			}
		}
	}
	return exterrors.FromError(run(cmd, args))
}

// SDKLogListener retains event categories, not SDK messages containing customer URLs or headers.
// Install it once at process startup, before constructing SDK clients.
func SDKLogListener(root *cobra.Command) func(log.Event, string) {
	var mutex sync.Mutex
	return func(event log.Event, _ string) {
		mutex.Lock()
		defer mutex.Unlock()
		debug, err := root.PersistentFlags().GetBool("debug")
		if err != nil || !debug {
			return
		}
		message := "Azure SDK diagnostic (details suppressed)."
		switch event {
		case log.EventRequest:
			message = "Azure SDK request (details suppressed)."
		case log.EventResponse:
			message = "Azure SDK response (details suppressed)."
		case log.EventResponseError:
			message = "Azure SDK response error (details suppressed)."
		case log.EventRetryPolicy:
			message = "Azure SDK retry (details suppressed)."
		case log.EventLRO:
			message = "Azure SDK polling (details suppressed)."
		}
		logger := azdext.NewLogger("cu", azdext.LoggerOptions{Debug: true, Writer: root.ErrOrStderr()})
		logger.Debug(message)
	}
}
