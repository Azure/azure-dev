// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"io"
	"os"
	"sync"
	"testing"

	"azure.ai.content-understanding/internal/exterrors"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/log"
	"github.com/azure/azure-dev/cli/azd/pkg/output"
	"github.com/fatih/color"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiagnosticColorsFollowAzdConventions(t *testing.T) {
	setHelpColor(t, true)
	for _, test := range []struct {
		name, format, noColor string
		colored               bool
	}{
		{"human", "default", "", true},
		{"NO_COLOR", "default", "1", false},
		{"JSON", "json", "", false},
		{"none", "none", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("NO_COLOR", test.noColor)
			const message = "A diagnostic is 50% complete."
			warning, notice := warningText(test.format, message), noticeLabel(test.format, "REUSED:")
			action := actionText(test.format, message)
			comment := commentText(test.format, message)
			if test.colored {
				assert.Equal(t, output.WithWarningFormat("%s", message), warning)
				assert.Contains(t, warning, "\x1b[33m")
				assert.Equal(t, output.WithHighLightFormat("REUSED:"), notice)
				assert.Contains(t, notice, "\x1b[94m")
				assert.Equal(t, output.WithHighLightFormat("%s", message), action)
				assert.Contains(t, action, "\x1b[94m")
				assert.Equal(t, output.WithGrayFormat("%s", message), comment)
				assert.Contains(t, comment, "\x1b[90m")
			} else {
				assert.Equal(t, message, warning)
				assert.Equal(t, "REUSED:", notice)
				assert.Equal(t, message, action)
				assert.Equal(t, message, comment)
			}
		})
	}
	setHelpColor(t, false)
	t.Setenv("NO_COLOR", "")
	assert.Equal(t, "Warning", warningText("default", "Warning"))
	assert.Equal(t, "REUSED:", noticeLabel("default", "REUSED:"))
	assert.Equal(t, "Action", actionText("default", "Action"))
	assert.Equal(t, "Comment", commentText("default", "Comment"))
}

func TestDiagnosticTextUsesStderrTerminal(t *testing.T) {
	setHelpColor(t, true)
	color.NoColor = true
	for _, test := range []struct {
		name, format, noColor, term string
		stderrIsTerminal            bool
		colored                     bool
	}{
		{name: "stderr terminal despite redirected stdout", format: "default", stderrIsTerminal: true, colored: true},
		{name: "stderr redirected", format: "default"},
		{name: "NO_COLOR", format: "default", noColor: "1", stderrIsTerminal: true},
		{name: "dumb terminal", format: "default", term: "dumb", stderrIsTerminal: true},
		{name: "JSON", format: "json", stderrIsTerminal: true},
		{name: "none", format: "none", stderrIsTerminal: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("NO_COLOR", test.noColor)
			t.Setenv("TERM", test.term)
			const message = "ERROR: failure details\nAdditional detail"
			got := diagnosticText(test.format, message, color.FgRed, test.stderrIsTerminal)
			if test.colored {
				assert.Equal(t, "\x1b[31m"+message+"\x1b[0m", got)
			} else {
				assert.Equal(t, message, got)
			}
		})
	}
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "")
	assert.Equal(t, "\x1b[31mERROR: failure details\nAdditional detail\x1b[0m",
		diagnosticText("default", "ERROR: failure details\nAdditional detail", color.FgRed, true))
	assert.Equal(t, "\x1b[33mWarning:\x1b[0m",
		diagnosticLabel("default", "Warning:", color.FgYellow, true))
}

func TestWarningUsesInjectedWriterAndPropagatesFailures(t *testing.T) {
	setHelpColor(t, true)
	t.Setenv("NO_COLOR", "")
	var stdout, stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	require.NoError(t, writeWarning(cmd, "default", "Review the configuration."))
	assert.Empty(t, stdout.String())
	assert.Equal(t, "Warning: Review the configuration.\n", stderr.String())
	stderr.Reset()
	require.NoError(t, writeWarning(cmd, "json", "Review the configuration."))
	assert.Equal(t, "Warning: Review the configuration.\n", stderr.String())
	cmd.SetErr(failingWriter{})
	require.Error(t, writeWarning(cmd, "default", "Review the configuration."))
}

func TestPostprovisionWarningColorsPreserveStructuredResults(t *testing.T) {
	setHelpColor(t, true)
	t.Setenv("NO_COLOR", "")
	for _, format := range []string{"default", "json", "none"} {
		t.Run(format, func(t *testing.T) {
			host := infraCommandFixture(t)
			host.capabilities.fail = "setup"
			stdout, stderr, err := executeInfra(t, host, "infra", "_postprovision-v1", "--output", format)
			require.NoError(t, err)
			if format == "default" {
				assert.Contains(t, stderr, "Warning: Optional model setup failed.")
			} else {
				assert.Contains(t, stderr, "Warning: Optional model setup failed.")
				assert.NotContains(t, stderr, "\x1b")
			}
			assert.NotContains(t, stdout, "\x1b")
			host.capabilities.fail = "endpoint"
			stdout, stderr, err = executeInfra(t, host, "infra", "_postprovision-v1", "--output", format)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "\x1b", "the host owns rendering structured command errors")
			assert.Empty(t, stdout)
		})
	}
}

func TestSDKDiagnosticsContainOnlySafeEventCategories(t *testing.T) {
	root := NewRootCommand()
	var stderr bytes.Buffer
	root.SetErr(&stderr)
	listener := SDKLogListener(root)
	listener(log.EventRequest, "Authorization: Custom private-token")
	assert.Empty(t, stderr.String())
	require.NoError(t, root.PersistentFlags().Set("debug", "true"))
	var workers sync.WaitGroup
	for _, event := range []log.Event{
		log.EventRequest, log.EventResponse, log.EventResponseError, log.EventRetryPolicy, log.EventLRO, "private-event",
	} {
		workers.Go(func() {
			listener(event, "private-header https://private-host/private-path?sig=private-token private-content")
		})
	}
	workers.Wait()
	assert.Contains(t, stderr.String(), "Azure SDK")
	assert.Contains(t, stderr.String(), "details suppressed")
	assert.NotContains(t, stderr.String(), "private")
}

func TestArgumentAndPreRunErrorsDoNotEchoCustomerValues(t *testing.T) {
	for _, args := range [][]string{
		{"analyze", "--concurrency", "private-token"},
		{"version", "private-doc.pdf"},
		{"analyzer", "list", "--private-option"},
		{"version", "--cwd", "/private-missing-directory"},
	} {
		root := NewRootCommand()
		var stdout, stderr bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		root.SetArgs(args)
		err := root.ExecuteContext(t.Context())
		require.Error(t, err)
		assert.NotContains(t, err.Error()+stderr.String()+stdout.String(), "private")
	}
	root := NewRootCommand()
	err := ValidateInvocation(root, []string{"private-unknown-command"})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "private")
	require.NoError(t, ValidateInvocation(root, []string{"analyze", "--help"}))
}

func TestEchoRedirectedErrorWritesToSeparateStderr(t *testing.T) {
	t.Setenv("AZD_SERVER", "localhost:0")
	openFile := func() *os.File {
		file, err := os.CreateTemp(t.TempDir(), "stream-*")
		require.NoError(t, err)
		t.Cleanup(func() { _ = file.Close() })
		return file
	}
	contents := func(file *os.File) string {
		_, err := file.Seek(0, io.SeekStart)
		require.NoError(t, err)
		written, err := io.ReadAll(file)
		require.NoError(t, err)
		return string(written)
	}
	failure := exterrors.FromError(commandError("analyzer_mismatch", "The saved result used another analyzer.",
		"Use `--force` to analyze again."))

	tests := []struct {
		name       string
		args       []string
		sameFile   bool
		standalone bool
		want       string
	}{
		{name: "redirected stdout", args: []string{"analyze", "a.pdf"},
			want: "ERROR: The saved result used another analyzer.\nSuggestion: Use `--force` to analyze again.\n"},
		{name: "stdout and stderr share a file", args: []string{"analyze", "a.pdf"}, sameFile: true},
		{name: "host JSON mode already uses stderr", args: []string{"analyze", "a.pdf", "-o", "json"}},
		{name: "host JSON mode long flag", args: []string{"analyze", "--output=JSON", "a.pdf"}},
		{name: "standalone run already prints to stderr", args: []string{"analyze", "a.pdf"}, standalone: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.standalone {
				t.Setenv("AZD_SERVER", "")
			}
			stdout := openFile()
			stderr := stdout
			if !tt.sameFile {
				stderr = openFile()
			}
			command := &cobra.Command{}
			command.SetOut(stdout)
			command.SetErr(stderr)

			require.Same(t, failure, EchoRedirectedError(command, tt.args, failure))

			assert.Equal(t, tt.want, contents(stderr))
			if !tt.sameFile {
				assert.Empty(t, contents(stdout))
			}
		})
	}
	assert.NoError(t, EchoRedirectedError(&cobra.Command{}, nil, nil))
}

// PowerShell connects stdout and stderr through separate pipes; Windows reports no identity for them.
func TestEchoRedirectedErrorWritesToSeparateStderrPipe(t *testing.T) {
	t.Setenv("AZD_SERVER", "localhost:0")
	newPipe := func() (*os.File, *os.File) {
		reader, writer, err := os.Pipe()
		require.NoError(t, err)
		t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
		return reader, writer
	}
	stdoutReader, stdoutWriter := newPipe()
	stderrReader, stderrWriter := newPipe()
	command := &cobra.Command{}
	command.SetOut(stdoutWriter)
	command.SetErr(stderrWriter)
	failure := exterrors.FromError(commandError("result_exists", "Result JSON already exists.", ""))

	require.Same(t, failure, EchoRedirectedError(command, []string{"analyze", "a.pdf"}, failure))

	require.NoError(t, stdoutWriter.Close())
	require.NoError(t, stderrWriter.Close())
	stderr, err := io.ReadAll(stderrReader)
	require.NoError(t, err)
	stdout, err := io.ReadAll(stdoutReader)
	require.NoError(t, err)
	assert.Equal(t, "ERROR: Result JSON already exists.\n", string(stderr))
	assert.Empty(t, stdout)
}
