// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"fmt"
	"io"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"azureaiagent/internal/exterrors"
	azcorelog "github.com/Azure/azure-sdk-for-go/sdk/azcore/log"
	"github.com/spf13/pflag"
)

const (
	responseErrorSeparator              = "--------------------------------------------------------------------------------"
	redactedConnectionStringPlaceholder = "[redacted-connection-string]"
)

var safeResponseMetaPrefixes = []string{
	"response ",
	"error code",
	"request id:",
	"x-ms-request-id:",
	"x-ms-correlation-request-id:",
	"x-ms-client-request-id:",
	"x-request-id:",
	"request-id:",
	"apim-request-id:",
	"traceparent:",
}

func sanitizeDebugLogMessage(event azcorelog.Event, msg string) string {
	if event == azcorelog.EventResponseError || hasResponseErrorSeparator(msg) {
		return sanitizeResponseErrorLog(msg)
	}
	return sanitizeGeneralDebugLog(msg)
}

func sanitizeGeneralDebugLog(msg string) string {
	return exterrors.RedactText(msg)
}

func sanitizeStandardLogMessage(msg string) string {
	if hasResponseErrorSeparator(msg) {
		return sanitizeResponseErrorLog(msg)
	}
	return sanitizeGeneralDebugLog(msg)
}

func hasResponseErrorSeparator(msg string) bool {
	for line := range strings.SplitSeq(msg, "\n") {
		if strings.TrimSpace(line) == responseErrorSeparator {
			return true
		}
	}
	return false
}

type sanitizingLogWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (s *sanitizingLogWriter) Write(p []byte) (int, error) {
	msg := string(p)
	hadNewline := strings.HasSuffix(msg, "\n")
	sanitized := sanitizeStandardLogMessage(strings.TrimSuffix(msg, "\n"))
	if hadNewline {
		sanitized += "\n"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := io.WriteString(s.w, sanitized); err != nil {
		return 0, err
	}
	return len(p), nil
}

// sanitizeResponseErrorLog strips raw response bodies from SDK error
// logs and keeps safe request, status, code, and request ID lines.
func sanitizeResponseErrorLog(msg string) string {
	lines := strings.Split(msg, "\n")
	var kept []string
	separators := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == responseErrorSeparator {
			separators++
			if separators >= 2 {
				break
			}
			continue
		}
		if trimmed == "" {
			continue
		}
		if (separators == 0 && (len(kept) == 0 || isHTTPRequestSummaryLine(trimmed))) ||
			isSafeResponseErrorMetadataLine(trimmed) {
			kept = append(kept, trimmed)
		}
	}
	if separators == 0 {
		kept = kept[:0]
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if isSafeResponseErrorMetadataLine(trimmed) {
				kept = append(kept, trimmed)
			}
		}
	}
	if len(kept) == 0 {
		return "[response body omitted]"
	}
	sanitized := sanitizeGeneralDebugLog(strings.Join(kept, " | "))
	return sanitized + " | [response body omitted]"
}

func isHTTPRequestSummaryLine(line string) bool {
	method, rest, ok := strings.Cut(line, " ")
	if !ok {
		return false
	}
	switch method {
	case "GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS":
	default:
		return false
	}
	rest = strings.TrimSpace(rest)
	return len(rest) >= 8 &&
		(strings.EqualFold(rest[:7], "http://") || strings.EqualFold(rest[:8], "https://"))
}

func isSafeResponseErrorMetadataLine(line string) bool {
	lower := strings.ToLower(line)
	for _, prefix := range safeResponseMetaPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// setupDebugLogging configures debug logging for the extension.
// By default Go's standard log package writes to stderr, which causes internal
// messages (e.g. from the command runner and GitHub CLI wrapper) to appear as
// noisy user-facing output. This function silences those logs unless debug mode
// is enabled, and additionally configures the Azure SDK logger when debugging.
// Returns a cleanup function that should be deferred by the caller.
func setupDebugLogging(flags *pflag.FlagSet) func() {
	if !isDebug(flags) {
		log.SetOutput(io.Discard)
		azcorelog.SetListener(nil)
		return func() {}
	}

	currentDate := time.Now().Format("2006-01-02")
	logFileName := fmt.Sprintf("azd-ai-agents-%s.log", currentDate)

	//nolint:gosec // log file name is generated locally from date and not user-controlled
	logFile, err := os.OpenFile(logFileName, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)

	var w io.Writer
	var closeFile func()
	if err != nil {
		w = os.Stderr
		closeFile = func() {}
	} else {
		w = logFile
		closeFile = func() { logFile.Close() } //nolint:gosec // best-effort cleanup of debug log file
	}

	var writeMu sync.Mutex
	log.SetOutput(&sanitizingLogWriter{mu: &writeMu, w: w})
	azcorelog.SetListener(func(event azcorelog.Event, msg string) {
		msg = sanitizeDebugLogMessage(event, msg)
		writeMu.Lock()
		defer writeMu.Unlock()
		fmt.Fprintf(w, "[%s] %s: %s\n", time.Now().Format(time.RFC3339), event, msg)
	})

	return func() {
		log.SetOutput(io.Discard)
		azcorelog.SetListener(nil)
		closeFile()
	}
}

// isDebug checks if debug mode is enabled via --debug flag or AZD_EXT_DEBUG environment variable
func isDebug(flags *pflag.FlagSet) bool {
	if debugFlag, err := flags.GetBool("debug"); err == nil && debugFlag {
		return true
	}

	debug, _ := strconv.ParseBool(os.Getenv("AZD_EXT_DEBUG"))
	return debug
}
