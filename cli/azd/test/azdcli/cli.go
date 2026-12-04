// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// ------------------------------------------------------------
// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.
// ------------------------------------------------------------

// Contains support for automating the use of the azd CLI

package azdcli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/azure/azure-dev/cli/azd/internal/runcontext/agentdetect"
	"github.com/azure/azure-dev/cli/azd/pkg/exec"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/azure/azure-dev/cli/azd/test/ostest"
	"github.com/azure/azure-dev/cli/azd/test/recording"
)

const (
	HeartbeatInterval = 10 * time.Second
)

// sync.Once for one-time build for the process invocation
var buildOnce sync.Once

// sync.Once for one-time build for the process invocation (record mode)
var buildRecordOnce sync.Once

// The result of calling an azd CLI command
type CliResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

// The azd CLI.
//
// Consumers should use the NewCLI constructor to initialize this struct.
type CLI struct {
	T                *testing.T
	WorkingDirectory string
	Env              []string
	// EnableTelemetry opts in when a test needs to inspect telemetry.
	EnableTelemetry bool
	// Path to the azd binary
	AzdPath string
}

// Constructs the CLI.
// On a local developer machine, this also ensures that the azd binary is up-to-date before running.
//
// By default, the path to the default source location is used, see GetSourcePath.
// Environment variable CLI_TEST_AZD_PATH can be used to set the path to the azd binary. This can be done in CI to
// run the tests against a specific azd binary.
//
// When CI is detected, no automatic build is performed. To disable automatic build behavior, CLI_TEST_SKIP_BUILD
// can be set to a truthy value.
func NewCLI(t *testing.T, opts ...Options) *CLI {
	cli := &CLI{T: t}
	opt := option{}
	for _, o := range opts {
		o.Apply(&opt)
	}

	if opt.Session != nil {
		env := append(
			environ(opt.Session),
			"AZD_TEST_HTTPS_PROXY="+opt.Session.ProxyUrl,
			"AZD_DEBUG_PROVISION_PROGRESS_DISABLE=true",
			"PATH="+strings.Join(opt.Session.CmdProxyPaths, string(os.PathListSeparator)))
		cli.Env = append(cli.Env, env...)

		if opt.Session.Playback {
			if subId, has := opt.Session.Variables[recording.SubscriptionIdKey]; has {
				cli.Env = append(cli.Env, fmt.Sprintf("AZD_DEBUG_SYNTHETIC_SUBSCRIPTION=%s", subId))
			}

			// Start test credential server for Playback mode
			credentialServer := StartTestCredentialServer(t)
			t.Cleanup(func() {
				credentialServer.Close()
			})

			cli.Env = append(cli.Env,
				fmt.Sprintf("AZD_AUTH_ENDPOINT=%s", credentialServer.URL),
				"AZD_AUTH_KEY=playback-test-key",
			)
		}
	}

	// Allow a override for custom build
	if os.Getenv("CLI_TEST_AZD_PATH") != "" {
		cli.AzdPath = os.Getenv("CLI_TEST_AZD_PATH")
		return cli
	}

	// Set AzdPath to the appropriate binary path
	sourceDir := GetSourcePath()
	name := "azd"
	if opt.Session != nil {
		name = "azd-record"
	}
	if runtime.GOOS == "windows" {
		name = name + ".exe"
	}
	cli.AzdPath = filepath.Join(sourceDir, name)

	// Manual override for skipping automatic build
	skip, err := strconv.ParseBool(os.Getenv("CLI_TEST_SKIP_BUILD"))
	if err == nil && skip {
		return cli
	}

	// Skip automatic build in CI always
	if os.Getenv("CI") != "" ||
		strings.ToLower(os.Getenv("TF_BUILD")) == "true" ||
		strings.ToLower(os.Getenv("GITHUB_ACTIONS")) == "true" {
		return cli
	}

	if opt.Session != nil {
		buildRecordOnce.Do(func() {
			build(t, sourceDir, "-tags=record", "-o="+name)
		})
	} else {
		buildOnce.Do(func() {
			build(t, sourceDir)
		})
	}

	return cli
}

// RunCommandWithStdIn runs a command with the supplied input. An empty string produces EOF.
func (cli *CLI) RunCommandWithStdIn(ctx context.Context, stdin string, args ...string) (*CliResult, error) {
	return cli.runCommand(ctx, strings.NewReader(stdin), args...)
}

func (cli *CLI) runCommand(ctx context.Context, stdin io.Reader, args ...string) (*CliResult, error) {
	description := "azd " + strings.Join(args, " ") + " in " + cli.WorkingDirectory

	/* #nosec G204 - Subprocess launched with a potential tainted input or cmd arguments false positive */
	cmd := osexec.CommandContext(ctx, cli.AzdPath, args...)
	if cli.WorkingDirectory != "" {
		cmd.Dir = cli.WorkingDirectory
	}

	cmd.Stdin = stdin
	cmd.Env = cli.Env

	// Disable agent detection in the child azd process so that the test's parent process tree
	// (which may include an AI agent like Copilot CLI) does not auto-enable --no-prompt mode.
	// This ensures functional tests that pipe stdin for interactive prompts work correctly.
	// When cmd.Env is nil, the child inherits the parent's environment. We must preserve that
	// by explicitly copying os.Environ() before appending.
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, agentdetect.DisableAgentDetectEnvVar+"=1")

	// Override inherited or recording-session opt-ins.
	telemetry := "no"
	if cli.EnableTelemetry {
		telemetry = "yes"
	}
	cmd.Env = append(cmd.Env, "AZURE_DEV_COLLECT_TELEMETRY="+telemetry)

	// Also opt out of CI-based auto no-prompt detection. The functional test suite itself often
	// runs inside a CI environment (GITHUB_ACTIONS/TF_BUILD/CI/...), which would otherwise make
	// the child azd process auto-enable --no-prompt mode and stop reading the stdin answers that
	// stdin-driven tests provide. AZD_NON_INTERACTIVE=false keeps the global no-prompt setting off
	// so the asker keeps reading piped stdin. (It does not override command-specific
	// resource.IsRunningOnCI() gates, but those don't affect the stdin-driven prompts under test.)
	// We only set it when the test hasn't already chosen a value, so tests can still opt into
	// no-prompt.
	if !slices.ContainsFunc(cmd.Env, func(e string) bool {
		return strings.HasPrefix(e, "AZD_NON_INTERACTIVE=")
	}) {
		cmd.Env = append(cmd.Env, "AZD_NON_INTERACTIVE=false")
	}

	// Collect all PATH variables, appending in the order it was added, to form a single PATH variable
	pathString := ostest.CombinedPaths(cmd.Env)

	if len(pathString) > 0 {
		cmd.Env = append(cmd.Env, pathString)
	}

	// we run a background goroutine to report a heartbeat in the logs while the command
	// is still running. This makes it easy to see what's still in progress if we hit a timeout.
	done := make(chan struct{})
	go func() {
		cli.heartbeat(description, done)
	}()
	defer func() {
		done <- struct{}{}
	}()

	now := time.Now()
	stdOutLogger := &logWriter{t: cli.T, prefix: "[stdout] ", initialTime: now}
	stdErrLogger := &logWriter{t: cli.T, prefix: "[stderr] ", initialTime: now}

	var stderr, stdout bytes.Buffer
	cmd.Stderr = io.MultiWriter(&stderr, stdErrLogger)
	cmd.Stdout = io.MultiWriter(&stdout, stdOutLogger)
	err := cmd.Start()
	if err != nil {
		return nil, fmt.Errorf("failed to start command '%s': %w", description, err)
	}

	err = cmd.Wait()
	result := &CliResult{
		ExitCode: cmd.ProcessState.ExitCode(),
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
	}

	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return result, fmt.Errorf("command '%s' timed out: %w", description, err)
	}

	if errors.Is(ctx.Err(), context.Canceled) {
		// bubble up errors due to cancellation with their output, and let the caller
		// decide how to handle it.
		return result, ctx.Err()
	}

	if err != nil {
		return result, fmt.Errorf("command '%s' had non-zero exit code: %w", description, err)
	}

	return result, nil
}

func (cli *CLI) RunCommand(ctx context.Context, args ...string) (*CliResult, error) {
	return cli.runCommand(ctx, os.Stdin, args...)
}

func (cli *CLI) heartbeat(description string, done <-chan struct{}) {
	start := time.Now()
	for {
		select {
		case <-time.After(HeartbeatInterval):
			cli.T.Logf("[heartbeat] command %s is still running after %s",
				description, time.Since(start).Truncate(time.Second))
		case <-done:
			return
		}
	}
}

type logWriter struct {
	t           *testing.T
	sb          strings.Builder
	prefix      string
	initialTime time.Time
}

func (l *logWriter) Write(bytes []byte) (n int, err error) {
	for i, b := range bytes {
		err = l.sb.WriteByte(b)
		if err != nil {
			return i, err
		}

		output := exec.RedactSensitiveData(l.sb.String())

		if b == '\n' {
			l.t.Logf("%s %s%s", time.Since(l.initialTime).Round(1*time.Millisecond), l.prefix, output)
			l.sb.Reset()
		}
	}

	return len(bytes), nil
}

func GetSourcePath() string {
	_, b, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(b), "..", "..")
}

func build(t *testing.T, pkgPath string, args ...string) {
	startTime := time.Now()
	cmd := osexec.Command("go", "build")
	cmd.Dir = pkgPath
	cmd.Args = append(cmd.Args, args...)

	// Build with coverage if GOCOVERDIR is specified.
	if os.Getenv("GOCOVERDIR") != "" {
		cmd.Args = append(cmd.Args, "-cover")
	}

	output, err := cmd.CombinedOutput()
	if err != nil {
		panic(fmt.Errorf(
			"failed to build azd (ran %s in %s): %w:\n%s",
			strings.Join(cmd.Args, " "),
			cmd.Dir,
			err,
			output))
	}

	t.Logf("built azd in %s (%s)", time.Since(startTime), strings.Join(cmd.Args, " "))
}

// Recording variables that are mapped to environment variables.
var recordingVarToEnvVar = map[string]string{
	// Fixed time for the CLI. See deps_record.go
	recording.TimeKey: "AZD_TEST_FIXED_CLOCK_UNIX_TIME",
	// Set the default subscription used in the test
	recording.SubscriptionIdKey: "AZURE_SUBSCRIPTION_ID",
}

func environ(session *recording.Session) []string {
	if session == nil {
		return nil
	}

	env := []string{}
	for recordKey, envKey := range recordingVarToEnvVar {
		if _, ok := session.Variables[recordKey]; ok {
			env = append(env, fmt.Sprintf("%s=%s", envKey, session.Variables[recordKey]))
		}
	}
	return env
}

// TestCredential Used to used the auth strategy already used to create the Cli instance
type TestCredential struct {
	cli *CLI
}

// NewTestCredential Creates a new TestCredential
func NewTestCredential(azCli *CLI) *TestCredential {
	return &TestCredential{
		cli: azCli,
	}
}

// GetToken Gets the token from the CLI instance
func (cred *TestCredential) GetToken(ctx context.Context, options policy.TokenRequestOptions) (azcore.AccessToken, error) {
	result, err := cred.cli.RunCommand(ctx, "auth", "token", "-o", "json")
	if err != nil {
		return azcore.AccessToken{}, err
	}

	var accessToken azcore.AccessToken
	if err := json.Unmarshal([]byte(result.Stdout), &accessToken); err != nil {
		return azcore.AccessToken{}, err
	}

	return accessToken, nil
}

type tokenRequestBody struct {
	Scopes   []string `json:"scopes"`
	TenantId string   `json:"tenantId,omitempty"`
}

// StartTestCredentialServer serves synthetic tokens using the remote credential protocol for local CLI
// and playback tests. The caller must close the server.
func StartTestCredentialServer(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Check method and path
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		if r.URL.Path != "/token" {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "Failed to read request body", http.StatusBadRequest)
			return
		}

		var reqBody tokenRequestBody
		err = json.Unmarshal(body, &reqBody)
		if err != nil {
			http.Error(w, "Failed to parse request body", http.StatusBadRequest)
			return
		}

		// Return a mock successful token response with a proper JWT token
		expiresOn := time.Now().Add(1 * time.Hour)

		// Create a mock JWT token with proper claims
		mockJWT, err := createMockJWTToken(reqBody, expiresOn)
		if err != nil {
			http.Error(w, "Failed to create mock token", http.StatusInternalServerError)
			return
		}

		tokenResponse := struct {
			Status    string `json:"status"`
			Token     string `json:"token"`
			ExpiresOn string `json:"expiresOn"`
		}{
			Status: "success",
			Token:  mockJWT,
			// Use explicit UTC Z-suffix format (not time.RFC3339 which may emit +00:00 offset).
			// The extension parser only accepts the Z-terminated form.
			ExpiresOn: expiresOn.UTC().Format("2006-01-02T15:04:05Z"),
		}

		w.Header().Set("Content-Type", "application/json")
		if encodeErr := json.NewEncoder(w).Encode(tokenResponse); encodeErr != nil {
			t.Logf("Failed to write test credential response: %v", encodeErr)
		}
	}))
}

// createMockJWTToken creates a mock JWT token
func createMockJWTToken(reqBody tokenRequestBody, expiryTime time.Time) (string, error) {
	// Create mock JWT header (not validated, but needed for JWT format)
	header := map[string]any{
		"typ": "JWT",
		"alg": "RS256",
		"kid": "test-playback-key-id",
	}
	headerJSON, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	headerB64 := base64.RawURLEncoding.EncodeToString(headerJSON)

	// Create mock JWT payload with required claims
	now := time.Now().Unix()
	payload := map[string]any{
		"aud":                "https://management.azure.com/",
		"iss":                fmt.Sprintf("https://sts.windows.net/%s/", reqBody.TenantId),
		"iat":                now,
		"nbf":                now,
		"exp":                expiryTime.Unix(), // 1 hour from now
		"sub":                "test-subject-id",
		"oid":                "test-object-id",
		"tid":                reqBody.TenantId,
		"preferred_username": "test-user@example.com",
		"name":               "Test User",
		"unique_name":        "test-user@example.com",
		"upn":                "test-user@example.com",
		"email":              "test-user@example.com",
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadJSON)

	// Create mock signature (not validated, but needed for JWT format)
	signature := base64.RawURLEncoding.EncodeToString([]byte("test-mock-signature"))

	// Combine into JWT format: header.payload.signature
	return fmt.Sprintf("%s.%s.%s", headerB64, payloadB64, signature), nil
}
