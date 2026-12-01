// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"azureaiagent/internal/exterrors"
	azcorelog "github.com/Azure/azure-sdk-for-go/sdk/azcore/log"
	"github.com/spf13/pflag"
)

const (
	responseErrorSeparator              = "--------------------------------------------------------------------------------"
	redactedConnectionStringPlaceholder = "[redacted-connection-string]"
	connectionStringKeyPattern          = `[A-Za-z][A-Za-z0-9_.-]*`
	connectionStringValuePattern        = `(?:\\/|[^\s;"'<>\\])*`
	connectionStringSegmentPattern      = `(?:(?i:SharedAccessSignature)=(?:(?i:SharedAccessSignature)[ \t]+)?` +
		connectionStringValuePattern + `|` +
		connectionStringKeyPattern + `=` + connectionStringValuePattern + `)`
)

var (
	connectionStringJSONRegex = regexp.MustCompile(`("(?i:[\w-]*connection[_-]?string)"\s*:\s*)"(?:\\.|[^"\\])*"`)
	rawConnectionStringRegex  = regexp.MustCompile(
		connectionStringSegmentPattern + `(?:;[ \t]*` + connectionStringSegmentPattern + `)+;?`,
	)
	connectionStringKeyNormalizer = strings.NewReplacer("_", "", "-", "")
	connectionStringSecretKeys    = []string{
		"SharedAccessKey",
		"SharedAccessSignature",
		"AccountKey",
		"AccessKey",
		"Password",
		"Pwd",
		"Secret",
		"ClientSecret",
		"ApiKey",
		"PrimaryKey",
		"SecondaryKey",
		"MasterKey",
	}
	safeResponseMetaPrefixes = []string{
		"response ",
		"error code",
		"x-ms-request-id:",
		"x-ms-correlation-request-id:",
		"x-ms-client-request-id:",
		"x-request-id:",
		"request-id:",
		"apim-request-id:",
		"traceparent:",
	}
)

func sanitizeDebugLogMessage(event azcorelog.Event, msg string) string {
	if event == azcorelog.EventResponseError {
		return sanitizeResponseErrorLog(msg)
	}
	return sanitizeGeneralDebugLog(msg)
}

func sanitizeGeneralDebugLog(msg string) string {
	msg = connectionStringJSONRegex.ReplaceAllString(msg, `${1}"REDACTED"`)
	msg = redactRawConnectionStrings(msg)
	return exterrors.RedactText(msg)
}

// redactRawConnectionStrings redacts bounded semicolon-separated Azure-style
// key=value connection strings that include a known secret key.
func redactRawConnectionStrings(msg string) string {
	return rawConnectionStringRegex.ReplaceAllStringFunc(msg, func(match string) string {
		trimmed := strings.TrimRight(match, ".,)]}")
		suffix := match[len(trimmed):]
		if !hasConnectionStringSecretKey(trimmed) {
			return match
		}
		return redactedConnectionStringPlaceholder + suffix
	})
}

func hasConnectionStringSecretKey(span string) bool {
	pairs := 0
	hasSecret := false
	for part := range strings.SplitSeq(span, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		key, val, ok := strings.Cut(part, "=")
		if !ok || key == "" {
			return false
		}
		pairs++
		if val != "" && isConnectionStringSecretKey(key) {
			hasSecret = true
		}
	}
	return pairs >= 2 && hasSecret
}

func isConnectionStringSecretKey(key string) bool {
	normalized := connectionStringKeyNormalizer.Replace(key)
	for _, secretKey := range connectionStringSecretKeys {
		if strings.EqualFold(normalized, secretKey) {
			return true
		}
	}
	return false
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
		if (separators == 0 && len(kept) == 0) ||
			isSafeResponseErrorMetadataLine(trimmed) {
			kept = append(kept, sanitizeGeneralDebugLog(trimmed))
		}
	}
	if separators == 0 {
		kept = kept[:0]
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if isSafeResponseErrorMetadataLine(trimmed) {
				kept = append(kept, sanitizeGeneralDebugLog(trimmed))
			}
		}
	}
	kept = append(kept, "[response body omitted]")
	return strings.Join(kept, " | ")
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

	log.SetOutput(w)
	azcorelog.SetListener(func(event azcorelog.Event, msg string) {
		msg = sanitizeDebugLogMessage(event, msg)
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
