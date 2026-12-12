// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	osexec "os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/azure/azure-dev/cli/azd/pkg/config"
	"github.com/azure/azure-dev/cli/azd/pkg/exec"
	"github.com/azure/azure-dev/cli/azd/pkg/input"
	"github.com/azure/azure-dev/cli/azd/pkg/osutil"
	"github.com/azure/azure-dev/cli/azd/pkg/tools"
	"github.com/blang/semver/v4"
)

// Version is the minimum version of bicep that we require (and the one we fetch when we fetch bicep on behalf of a
// user).
var Version semver.Version = semver.MustParse("0.49.2")

// Cli is a wrapper around the bicep CLI.
// The CLI automatically ensures bicep is installed before executing commands.
//
// Concurrency notes: The sync.Mutex is per-instance, not global. In normal operation, the IoC
// container registers Cli as a singleton, so one shared instance is used. However, some code paths
// (e.g., service_target_containerapp.go) create new instances inline. If multiple instances race to
// install bicep concurrently, this is safe because downloadBicep uses atomic file operations
// (temp file + rename). The only downside is potentially redundant downloads, which is rare and harmless.
type Cli struct {
	path        string
	runner      exec.CommandRunner
	console     input.Console
	transporter policy.Transporter

	// buildCache stores compiled BuildResult values keyed by content hash to avoid redundant
	// recompilation within the same azd process.
	buildCache sync.Map

	installInit osutil.LazyRetryInit
}

// NewCli creates a new Bicep CLI wrapper.
// The CLI automatically ensures bicep is installed when Build or BuildBicepParam is called.
func NewCli(console input.Console, commandRunner exec.CommandRunner) *Cli {
	return newCliWithTransporter(console, commandRunner, http.DefaultClient)
}

// newCliWithTransporter is like NewCli but allows providing a custom transport for testing.
func newCliWithTransporter(
	console input.Console,
	commandRunner exec.CommandRunner,
	transporter policy.Transporter,
) *Cli {
	return &Cli{
		runner:      commandRunner,
		console:     console,
		transporter: transporter,
	}
}

// ensureInstalledOnce checks if bicep is available and downloads or updates it if needed.
// This is safe to call multiple times; successful installation is cached and failed attempts are retried.
func (cli *Cli) ensureInstalledOnce(ctx context.Context) error {
	return cli.installInit.Do(func() error {
		return cli.ensureInstalled(ctx)
	})
}

func (cli *Cli) ensureInstalled(ctx context.Context) error {
	if override := os.Getenv("AZD_BICEP_TOOL_PATH"); override != "" {
		//nolint:gosec // G706: env var in debug log
		log.Printf("using external bicep tool: %s", override)
		cli.path = override
		return nil
	}

	bicepPath, err := azdBicepPath()
	if err != nil {
		return fmt.Errorf("finding bicep: %w", err)
	}

	if _, err = os.Stat(bicepPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("finding bicep: %w", err)
	}
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(bicepPath), osutil.PermissionDirectory); err != nil {
			return fmt.Errorf("downloading bicep: %w", err)
		}

		if err := runStep(
			ctx, cli.console, "Downloading Bicep", func() error {
				return downloadBicep(ctx, cli.transporter, Version, bicepPath)
			},
		); err != nil {
			return fmt.Errorf("downloading bicep: %w", err)
		}
	}

	cli.path = bicepPath

	ver, err := cli.version(ctx)
	if err != nil {
		return fmt.Errorf("checking bicep version: %w", err)
	}

	log.Printf("bicep version: %s", ver)

	if ver.LT(Version) {
		log.Printf("installed bicep version %s is older than %s; updating.", ver.String(), Version.String())

		if err := runStep(
			ctx, cli.console, "Updating Bicep", func() error {
				return downloadBicep(ctx, cli.transporter, Version, bicepPath)
			},
		); err != nil {
			return fmt.Errorf("updating bicep: %w", err)
		}
	}

	log.Printf("using local bicep: %s", bicepPath)

	return nil
}

// runStep runs a long running operation, using the console to show a spinner for progress and status.
func runStep(ctx context.Context, console input.Console, title string, action func() error) error {
	console.ShowSpinner(ctx, title, input.Step)
	err := action()

	if err != nil {
		console.StopSpinner(ctx, title, input.StepFailed)
		return err
	}

	console.StopSpinner(ctx, title, input.StepDone)
	return nil
}

// azdBicepPath returns the path where we store our local copy of bicep ($AZD_CONFIG_DIR/bin).
func azdBicepPath() (string, error) {
	configDir, err := config.GetUserConfigDir()
	if err != nil {
		return "", err
	}

	if runtime.GOOS == "windows" {
		return filepath.Join(configDir, "bin", "bicep.exe"), nil
	}

	return filepath.Join(configDir, "bin", "bicep"), nil
}

// downloadBicep downloads a given version of bicep from the release site, writing the output to name.
func downloadBicep(ctx context.Context, transporter policy.Transporter, bicepVersion semver.Version, name string) error {
	var arch string
	switch runtime.GOARCH {
	case "amd64":
		arch = "x64"
	case "arm64":
		arch = "arm64"
	default:
		return fmt.Errorf("unsupported architecture: %s", runtime.GOARCH)
	}

	var releaseName string
	switch runtime.GOOS {
	case "windows":
		releaseName = fmt.Sprintf("bicep-win-%s.exe", arch)
	case "darwin":
		releaseName = fmt.Sprintf("bicep-osx-%s", arch)
	case "linux":
		if preferMuslBicep(os.Stat) {
			if runtime.GOARCH != "arm64" {
				return fmt.Errorf("unsupported architecture: %s", runtime.GOARCH)
			}

			releaseName = "bicep-linux-musl-x64"
		} else {
			releaseName = fmt.Sprintf("bicep-linux-%s", arch)
		}
	default:
		return fmt.Errorf("unsupported platform: %s", runtime.GOOS)
	}

	bicepReleaseUrl := fmt.Sprintf("https://downloads.bicep.azure.com/v%s/%s", bicepVersion, releaseName)

	log.Printf("downloading bicep release %s -> %s", bicepReleaseUrl, name)

	req, err := http.NewRequestWithContext(ctx, "GET", bicepReleaseUrl, nil)
	if err != nil {
		return err
	}

	resp, err := transporter.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("http error %d", resp.StatusCode)
	}

	f, err := os.CreateTemp(filepath.Dir(name), fmt.Sprintf("%s.tmp*", filepath.Base(name)))
	if err != nil {
		return err
	}
	defer func() {
		_ = f.Close()
		_ = os.Remove(f.Name()) //nolint:gosec // G703: temp file cleanup
	}()

	if _, err := io.Copy(f, resp.Body); err != nil {
		return err
	}

	if err := f.Chmod(osutil.PermissionExecutableFile); err != nil {
		return err
	}

	if err := f.Close(); err != nil {
		return err
	}

	if err := osutil.Rename(ctx, f.Name(), name); err != nil {
		return err
	}

	return nil
}

type stater func(name string) (os.FileInfo, error)

// preferMuslBicep determines if we should install the version of bicep that used musl instead of glibc. We prefer
// musl bicep on linux systems that have musl installed and do not have glibc installed. If both musl and glibc are
// installed, we prefer the glibc based version.  This behavior matches the `az` CLI (see: Azure/azure-cli#23040)
func preferMuslBicep(stat stater) bool {
	if _, err := stat("/lib/ld-musl-x86_64.so.1"); err == nil {
		if _, err := stat("/lib/x86_64-linux-gnu/libc.so.6"); err == nil {
			return false
		}

		return true
	}

	return false
}

func (cli *Cli) version(ctx context.Context) (semver.Version, error) {
	bicepRes, err := cli.runCommand(ctx, nil, "--version")
	if err != nil {
		return semver.Version{}, err
	}

	bicepSemver, err := tools.ExtractVersion(bicepRes.Stdout)
	if err != nil {
		return semver.Version{}, err
	}

	return bicepSemver, nil

}

var unsafeBicepSourceIdentifier = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func safeBicepSourceIdentifier(path string) string {
	if path == "" {
		return ""
	}
	base := filepath.Base(path)
	if base == "." || base == string(filepath.Separator) {
		return ""
	}
	return unsafeBicepSourceIdentifier.ReplaceAllString(base, "_")
}

// BicepCommandError reports a failed Bicep invocation without retaining compiler output,
// which can contain values resolved from the process environment. ExitCode preserves the
// command's status for callers that need to distinguish failure types.
type BicepCommandError struct {
	Executable     string
	Command        string
	SourceFile     string
	sourceFilePath string
	ExitCode       int
	HasExitCode    bool
	Diagnostics    []string
	Cause          error
}

func (e *BicepCommandError) Error() string {
	message := fmt.Sprintf("failed running bicep %s", e.Command)
	if e.HasExitCode {
		message += fmt.Sprintf(" (exit code %d)", e.ExitCode)
	}
	if len(e.Diagnostics) > 0 {
		message += ": " + strings.Join(e.Diagnostics, "; ")
	}
	if e.SourceFile != "" {
		message += fmt.Sprintf(" (source: %s)", e.SourceFile)
	}
	if e.Cause != nil {
		var exitErr *exec.ExitError
		if !errors.As(e.Cause, &exitErr) {
			message += ": " + e.Cause.Error()
		}
	}
	switch e.Command {
	case "build", "build-params":
		command := shellCommand(e.Executable, e.Command, e.sourceFilePath, "--stdout", "--diagnostics-format", "sarif")
		message += fmt.Sprintf(
			". Retry locally with %s and the same azd environment values; do not expose secret values in logs.",
			command,
		)
	case "snapshot":
		message += fmt.Sprintf(
			". Retry locally with %s snapshot on a private copy of the input file and the original options/environment; "+
				"this keeps the existing baseline intact.",
			shellCommand(e.Executable),
		)
	}
	return message
}

// shellCommand formats an executable and arguments for the user's interactive shell.
// PowerShell requires the call operator for quoted executable paths.
func shellCommand(executable string, args ...string) string {
	quote := func(value string) string {
		if runtime.GOOS == "windows" {
			return "'" + strings.ReplaceAll(value, "'", "''") + "'"
		}
		return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
	}
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, quote(executable))
	for _, arg := range args {
		parts = append(parts, quote(arg))
	}
	prefix := ""
	if runtime.GOOS == "windows" {
		prefix = "& "
	}
	return prefix + strings.Join(parts, " ")
}

func (e *BicepCommandError) Unwrap() error { return e.Cause }

func newBicepCommandError(
	executable, command, sourceFile string, result exec.RunResult, runErr error, parseSARIF bool,
) error {
	// Preserve process classification and launch failures, but never retain the
	// command runner's captured compiler output in the returned error chain.
	var cause error
	if exitErr, ok := errors.AsType[*exec.ExitError](runErr); ok {
		cause = exitErr.WithoutOutput()
	} else if launchErr, ok := errors.AsType[*osexec.Error](runErr); ok {
		cause = launchErr
	} else if errors.Is(runErr, context.Canceled) {
		cause = context.Canceled
	} else if errors.Is(runErr, context.DeadlineExceeded) {
		cause = context.DeadlineExceeded
	}
	sourceIdentifier := ""
	if sourceFile != "" {
		sourceIdentifier = safeBicepSourceIdentifier(sourceFile)
	}
	var diagnostics []string
	if parseSARIF {
		diagnostics = safeBicepDiagnosticSummaries(extractBicepSARIF(result.Stderr))
	}
	return &BicepCommandError{
		Executable:     executable,
		Command:        command,
		SourceFile:     sourceIdentifier,
		sourceFilePath: sourceFile,
		ExitCode:       result.ExitCode,
		HasExitCode:    result.ExitCode >= 0 && result.ExitCode != 0,
		Diagnostics:    diagnostics,
		Cause:          cause,
	}
}

type BuildResult struct {
	// The compiled ARM template
	Compiled string

	// Safe, human-readable lint rule and source-position summaries, if any.
	LintErr string
}

// modulePattern matches Bicep module declarations that reference local files.
// It captures the relative path from: module <name> '<path>' ...
// The ^\s* anchor prevents matching commented-out module declarations
// (e.g. "// module old 'path'").
var modulePattern = regexp.MustCompile(`(?m)^\s*module\s+\w+\s+'([^']+)'`)

// buildCacheKey computes a SHA-256 digest over the Bicep file's content, its matching
// .bicepparam file (when present), and all recursively referenced local module files.
// Registry modules (br: and ts: prefixes) are ignored since they are externally versioned.
// Returns a non-nil error when any referenced module file cannot be read; the caller
// (Build) treats any such error as a cache miss and falls through to a live build.
func (cli *Cli) buildCacheKey(file string) (string, error) {
	h := sha256.New()
	visited := make(map[string]bool)

	if err := hashBicepFileTree(file, h, visited, 0); err != nil {
		return "", err
	}

	// Also incorporate the companion .bicepparam file when it exists so that
	// parameter-only changes correctly invalidate the cache.
	paramFile := strings.TrimSuffix(file, filepath.Ext(file)) + ".bicepparam"
	if paramContent, err := os.ReadFile(paramFile); err == nil {
		h.Write(paramContent)
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// hashBicepFileTree reads a Bicep file, writes its content to the hash, and recursively
// processes any local module imports found in the file. visited tracks already-processed
// absolute paths to avoid cycles. depth limits recursion to prevent stack overflow from
// deeply nested or pathological module references. Returns a non-nil error if the file
// (or any referenced module) cannot be read — the caller should treat this as a cache miss.
func hashBicepFileTree(file string, h io.Writer, visited map[string]bool, depth int) error {
	if depth > 100 {
		return fmt.Errorf("hashBicepFileTree: recursion depth exceeded 100 at %s", file)
	}

	absPath, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	if visited[absPath] {
		return nil
	}
	visited[absPath] = true

	// absPath originates from developer-controlled inputs: the initial Bicep
	// template path configured in the azd project, plus module paths embedded
	// in those Bicep files. This function is read-only and only feeds the
	// content into a SHA-256 hash used as an in-memory build-cache key. There
	// is no untrusted-user input in this flow, so path traversal via taint is
	// not a real risk here.
	//nolint:gosec // G304/G703: developer-controlled bicep paths, read-only cache hashing.
	content, err := os.ReadFile(absPath)
	if err != nil {
		return err
	}
	if _, err := h.Write(content); err != nil {
		return err
	}

	// Scan for module declarations referencing local files.
	dir := filepath.Dir(absPath)
	for _, match := range modulePattern.FindAllSubmatch(content, -1) {
		modulePath := string(match[1])

		// Skip registry modules (br: for Bicep Registry, br/alias: for registry
		// aliases like br/public:, ts: for Template Specs).
		if strings.HasPrefix(modulePath, "br:") ||
			strings.HasPrefix(modulePath, "br/") ||
			strings.HasPrefix(modulePath, "ts:") {
			continue
		}

		// Reject absolute paths (including UNC paths like \\server\share\...) before joining.
		if filepath.IsAbs(modulePath) {
			log.Printf(
				"warning: absolute bicep module path %q, skipping",
				modulePath)
			continue
		}

		resolved := filepath.Join(dir, modulePath)

		// Validate that the resolved module path stays within the project
		// directory tree (the directory containing the root Bicep file).
		// When Rel returns an error (e.g. cross-volume paths on Windows),
		// treat it as an escape and skip.
		rel, relErr := filepath.Rel(dir, resolved)
		if relErr != nil || strings.HasPrefix(rel, "..") {
			log.Printf(
				"warning: bicep module path %q resolves outside project directory, skipping",
				modulePath)
			continue
		}

		if err := hashBicepFileTree(resolved, h, visited, depth+1); err != nil {
			// Module file unresolvable — force cache miss.
			return err
		}
	}

	return nil
}

func (cli *Cli) Build(ctx context.Context, file string) (BuildResult, error) {
	// Check in-memory cache.
	if key, err := cli.buildCacheKey(file); err == nil {
		if cached, ok := cli.buildCache.Load(key); ok {
			log.Printf("bicep build cache hit for %s", file)
			return cached.(BuildResult), nil
		}
	}

	if err := cli.ensureInstalledOnce(ctx); err != nil {
		return BuildResult{}, fmt.Errorf("ensuring bicep is installed: %w", err)
	}

	args := []string{"build", file, "--stdout", "--diagnostics-format", "sarif"}
	buildRes, err := cli.runCommand(ctx, nil, args...)

	if err != nil {
		return BuildResult{}, newBicepCommandError(cli.path, "build", file, buildRes, err, true)
	}

	diagnostics := extractBicepSARIF(buildRes.Stderr)
	logSafeBicepWarnings(diagnostics)
	result := BuildResult{
		Compiled: buildRes.Stdout,
		LintErr:  strings.Join(safeBicepDiagnosticSummaries(diagnostics), "\n"),
	}

	// Store in cache for subsequent calls within the same process.
	if key, err := cli.buildCacheKey(file); err == nil {
		cli.buildCache.Store(key, result)
		log.Printf("bicep build cache store for %s", file)
	}

	return result, nil
}

func (cli *Cli) BuildBicepParam(ctx context.Context, file string, env []string) (BuildResult, error) {
	if err := cli.ensureInstalledOnce(ctx); err != nil {
		return BuildResult{}, fmt.Errorf("ensuring bicep is installed: %w", err)
	}

	args := []string{"build-params", file, "--stdout", "--diagnostics-format", "sarif"}
	buildRes, err := cli.runCommand(ctx, env, args...)

	if err != nil {
		return BuildResult{}, newBicepCommandError(cli.path, "build-params", file, buildRes, err, true)
	}

	diagnostics := extractBicepSARIF(buildRes.Stderr)
	logSafeBicepWarnings(diagnostics)
	return BuildResult{
		Compiled: buildRes.Stdout,
		LintErr:  strings.Join(safeBicepDiagnosticSummaries(diagnostics), "\n"),
	}, nil
}

// SnapshotOptions configures optional flags for the `bicep snapshot` command.
// Use the With* methods to set values using the builder pattern:
//
//	opts := NewSnapshotOptions().
//	    WithMode("validate").
//	    WithSubscriptionID("sub-123").
//	    WithLocation("eastus2")
type SnapshotOptions struct {
	// Mode sets the snapshot mode: "overwrite" (generate new) or "validate" (compare against existing).
	Mode string
	// TenantID is the tenant ID to use for the deployment.
	TenantID string
	// SubscriptionID is the subscription ID to use for the deployment.
	SubscriptionID string
	// ResourceGroup is the resource group name to use for the deployment.
	ResourceGroup string
	// Location is the location to use for the deployment.
	Location string
	// DeploymentName is the deployment name to use.
	DeploymentName string
	// Env specifies additional environment variables (in KEY=VALUE form) to pass to `bicep snapshot`.
	Env []string
}

// NewSnapshotOptions returns a zero-valued SnapshotOptions ready for building.
func NewSnapshotOptions() SnapshotOptions {
	return SnapshotOptions{}
}

// WithMode sets the snapshot mode ("overwrite" or "validate").
func (o SnapshotOptions) WithMode(mode string) SnapshotOptions {
	o.Mode = mode
	return o
}

// WithTenantID sets the tenant ID for the deployment.
func (o SnapshotOptions) WithTenantID(tenantID string) SnapshotOptions {
	o.TenantID = tenantID
	return o
}

// WithSubscriptionID sets the subscription ID for the deployment.
func (o SnapshotOptions) WithSubscriptionID(subscriptionID string) SnapshotOptions {
	o.SubscriptionID = subscriptionID
	return o
}

// WithResourceGroup sets the resource group name for the deployment.
func (o SnapshotOptions) WithResourceGroup(resourceGroup string) SnapshotOptions {
	o.ResourceGroup = resourceGroup
	return o
}

// WithLocation sets the location for the deployment.
func (o SnapshotOptions) WithLocation(location string) SnapshotOptions {
	o.Location = location
	return o
}

// WithDeploymentName sets the deployment name.
func (o SnapshotOptions) WithDeploymentName(deploymentName string) SnapshotOptions {
	o.DeploymentName = deploymentName
	return o
}

// WithEnv sets additional environment variables (in KEY=VALUE form) for the `bicep snapshot` process.
func (o SnapshotOptions) WithEnv(env []string) SnapshotOptions {
	o.Env = slices.Clone(env)
	return o
}

// Snapshot runs `bicep snapshot <file>` and reads the resulting snapshot file.
// The bicep CLI produces a `<basename>.snapshot.json` file next to the input .bicepparam file.
// This method reads the snapshot content into a byte slice and removes the generated file.
// If the snapshot file is not produced, it returns an error.
func (cli *Cli) Snapshot(ctx context.Context, file string, opts SnapshotOptions) ([]byte, error) {
	if err := cli.ensureInstalledOnce(ctx); err != nil {
		return nil, fmt.Errorf("ensuring bicep is installed: %w", err)
	}

	args := []string{"snapshot", file}
	if opts.Mode != "" {
		args = append(args, "--mode", opts.Mode)
	}
	if opts.TenantID != "" {
		args = append(args, "--tenant-id", opts.TenantID)
	}
	if opts.SubscriptionID != "" {
		args = append(args, "--subscription-id", opts.SubscriptionID)
	}
	if opts.ResourceGroup != "" {
		args = append(args, "--resource-group", opts.ResourceGroup)
	}
	if opts.Location != "" {
		args = append(args, "--location", opts.Location)
	}
	if opts.DeploymentName != "" {
		args = append(args, "--deployment-name", opts.DeploymentName)
	}

	// Stage the input and generated snapshot in a dedicated owner-only directory.
	// This avoids trusting or reopening paths beneath a mutable project workspace.
	privateDir, err := osutil.CreateOwnerOnlyTempDir("azd-bicep-snapshot-")
	if err != nil {
		return nil, fmt.Errorf("creating private Bicep snapshot directory: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(privateDir); err != nil {
			log.Printf("warning: failed to remove private Bicep snapshot directory: %v", err)
		}
	}()
	inputExt := filepath.Ext(file)
	content, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("reading bicepparam file: %w", err)
	}
	content, err = rewriteBicepParamUsingPath(content, file, privateDir)
	if err != nil {
		return nil, fmt.Errorf("preparing private bicepparam file: %w", err)
	}
	snapshotInput := filepath.Join(privateDir, "input"+inputExt)
	tmp, err := osutil.CreateOwnerOnly(snapshotInput)
	if err != nil {
		return nil, fmt.Errorf("creating temporary bicepparam file: %w", err)
	}
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return nil, fmt.Errorf("writing temporary bicepparam file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return nil, fmt.Errorf("syncing temporary bicepparam file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("closing temporary bicepparam writer: %w", err)
	}

	snapshotFile := strings.TrimSuffix(snapshotInput, filepath.Ext(snapshotInput)) + ".snapshot.json"
	if opts.Mode != "validate" {
		if err := os.WriteFile(snapshotFile, nil, osutil.PermissionFileOwnerOnly); err != nil {
			return nil, fmt.Errorf("creating private snapshot file: %w", err)
		}
	} else {
		originalSnapshot := strings.TrimSuffix(file, filepath.Ext(file)) + ".snapshot.json"
		baseline, readErr := os.ReadFile(originalSnapshot)
		if readErr == nil {
			if err := os.WriteFile(snapshotFile, baseline, osutil.PermissionFileOwnerOnly); err != nil {
				return nil, fmt.Errorf("copying snapshot baseline for validate mode: %w", err)
			}
		} else if !errors.Is(readErr, os.ErrNotExist) {
			return nil, fmt.Errorf("reading snapshot baseline for validate mode: %w", readErr)
		}
	}
	args[1] = snapshotInput
	if result, err := cli.runCommand(ctx, opts.Env, args...); err != nil {
		return nil, newBicepCommandError(cli.path, "snapshot", file, result, err, false)
	}

	data, err := os.ReadFile(snapshotFile)
	if err != nil {
		return nil, fmt.Errorf("reading snapshot file %s: %w", snapshotFile, err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("reading snapshot file %s: snapshot command did not produce output", snapshotFile)
	}

	return data, nil
}

// stripBicepComments replaces comments with spaces while preserving strings and line boundaries.
func stripBicepComments(source string) string {
	const (
		normal = iota
		singleQuoted
		doubleQuoted
		lineComment
		blockComment
	)
	state := normal
	var out strings.Builder
	out.Grow(len(source))
	for i := 0; i < len(source); i++ {
		ch := source[i]
		next := byte(0)
		if i+1 < len(source) {
			next = source[i+1]
		}
		switch state {
		case normal:
			switch {
			case ch == '\'':
				state = singleQuoted
				out.WriteByte(ch)
			case ch == '"':
				state = doubleQuoted
				out.WriteByte(ch)
			case ch == '/' && next == '/':
				state = lineComment
				i++
				out.WriteString("  ")
			case ch == '/' && next == '*':
				state = blockComment
				i++
				out.WriteString("  ")
			default:
				out.WriteByte(ch)
			}
		case singleQuoted, doubleQuoted:
			out.WriteByte(ch)
			if ch == '\\' && i+1 < len(source) {
				i++
				out.WriteByte(source[i])
			} else if (state == singleQuoted && ch == '\'') || (state == doubleQuoted && ch == '"') {
				state = normal
			}
		case lineComment:
			if ch == '\n' {
				out.WriteByte(ch)
				state = normal
			} else {
				out.WriteByte(' ')
			}
		case blockComment:
			if ch == '*' && next == '/' {
				out.WriteString("  ")
				i++
				state = normal
			} else if ch == '\n' {
				out.WriteByte(ch)
			} else {
				out.WriteByte(' ')
			}
		}
	}
	return out.String()
}

// escapeBicepStringLiteral escapes path characters that have special meaning in Bicep strings.
func escapeBicepStringLiteral(value string) string {
	return strings.NewReplacer(
		"\\", "\\\\",
		"'", "\\'",
		"\n", "\\n",
		"\r", "\\r",
		"\t", "\\t",
		"${", "\\${",
	).Replace(value)
}

// rewriteBicepParamUsingPath makes the template reference independent of the
// private staging directory while preserving all other parameter-file content.
func rewriteBicepParamUsingPath(content []byte, sourceFile, stagingDir string) ([]byte, error) {
	absolute, err := filepath.Abs(sourceFile)
	if err != nil {
		return nil, err
	}
	lines := strings.SplitAfter(string(content), "\n")
	commentFreeLines := strings.SplitAfter(stripBicepComments(string(content)), "\n")
	for i, line := range commentFreeLines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "using ") {
			continue
		}
		declaration := strings.TrimSpace(strings.TrimPrefix(trimmed, "using "))
		if declaration == "none" {
			return nil, fmt.Errorf("parameter file does not declare a Bicep template")
		}
		if len(declaration) < 2 || (declaration[0] != '\'' && declaration[0] != '"') {
			return nil, fmt.Errorf("invalid using declaration")
		}
		quote := declaration[0]
		end := strings.IndexByte(declaration[1:], quote)
		if end < 0 {
			return nil, fmt.Errorf("invalid using declaration")
		}
		relative := declaration[1 : end+1]
		template := relative
		if !filepath.IsAbs(template) {
			template = filepath.Join(filepath.Dir(absolute), template)
		}
		template, err = filepath.Abs(template)
		if err != nil {
			return nil, err
		}
		template, err = filepath.Rel(stagingDir, template)
		if err != nil {
			return nil, fmt.Errorf("making Bicep template path relative to private staging: %w", err)
		}
		template = filepath.ToSlash(template)
		newline := ""
		if strings.HasSuffix(line, "\n") {
			newline = "\n"
		}
		indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		lines[i] = indent + "using '" + escapeBicepStringLiteral(template) + "'" + newline
		return []byte(strings.Join(lines, "")), nil
	}
	return content, nil
}

type bicepSARIFLog struct {
	Version string `json:"version"`
	Runs    []struct {
		Results []struct {
			RuleID    string `json:"ruleId"`
			Level     string `json:"level"`
			Locations []struct {
				PhysicalLocation struct {
					ArtifactLocation struct {
						URI string `json:"uri"`
					} `json:"artifactLocation"`
					Region struct {
						StartLine  int `json:"startLine"`
						CharOffset int `json:"charOffset"`
					} `json:"region"`
				} `json:"physicalLocation"`
			} `json:"locations"`
			Message struct {
				Text string `json:"text"`
			} `json:"message"`
		} `json:"results"`
	} `json:"runs"`
}

// extractBicepSARIF finds the SARIF JSON document in stderr, allowing Bicep to emit
// informational text (such as experimental-feature notices) before the report. It returns
// only reports containing diagnostics; an empty SARIF report is not a lint warning.
func extractBicepSARIF(stderr string) string {
	for offset := 0; offset < len(stderr); {
		relative := strings.IndexByte(stderr[offset:], '{')
		if relative < 0 {
			return ""
		}
		start := offset + relative
		decoder := json.NewDecoder(strings.NewReader(stderr[start:]))
		var report bicepSARIFLog
		if err := decoder.Decode(&report); err == nil && report.Version != "" && report.Runs != nil {
			hasDiagnostics := false
			for _, run := range report.Runs {
				if len(run.Results) > 0 {
					hasDiagnostics = true
					break
				}
			}
			if !hasDiagnostics {
				return ""
			}
			end := start + int(decoder.InputOffset())
			return strings.TrimSpace(stderr[start:end])
		}
		offset = start + 1
	}
	return ""
}

// safeBicepDiagnosticSummaries extracts rule identifiers, source basenames, and source
// positions. Diagnostic message text and directory paths are excluded because they can
// contain values resolved from the environment.
func safeBicepDiagnosticSummaries(sarif string) []string {
	var report bicepSARIFLog
	if sarif == "" || json.Unmarshal([]byte(sarif), &report) != nil {
		return nil
	}
	// Bicep's unused-parameter diagnostic embeds the parameter identifier in
	// a predictable form. Retain only a valid identifier, never arbitrary text.
	parameterPattern := regexp.MustCompile(`(?i)parameter ["']?([A-Za-z_][A-Za-z0-9_]*)["']?`)
	seen := make(map[string]struct{})
	var summaries []string
	for _, run := range report.Runs {
		for _, result := range run.Results {
			if result.RuleID == "" {
				continue
			}
			summary := result.RuleID
			if result.RuleID == "no-unused-params" {
				if match := parameterPattern.FindStringSubmatch(result.Message.Text); len(match) == 2 {
					summary += " for parameter " + match[1]
				}
			}
			if len(result.Locations) > 0 {
				location := result.Locations[0].PhysicalLocation
				region := location.Region
				if uri := safeBicepSourceIdentifier(location.ArtifactLocation.URI); uri != "." && uri != "" {
					summary += " in " + uri
				}
				if region.StartLine > 0 {
					summary += fmt.Sprintf(" at line %d", region.StartLine)
					if region.CharOffset > 0 {
						summary += fmt.Sprintf(", column %d", region.CharOffset)
					}
				}
			}
			if _, ok := seen[summary]; ok {
				continue
			}
			seen[summary] = struct{}{}
			summaries = append(summaries, summary)
		}
	}
	return summaries
}

// logSafeBicepWarnings logs only warning identifiers and source coordinates from Bicep's
// structured SARIF diagnostics. Message text and source paths are deliberately ignored because
// compiler messages can contain values resolved from the environment.
func logSafeBicepWarnings(stderr string) {
	var diagnostics bicepSARIFLog
	if err := json.Unmarshal([]byte(stderr), &diagnostics); err != nil {
		return
	}

	seen := make(map[string]struct{})
	for _, run := range diagnostics.Runs {
		for _, result := range run.Results {
			if result.Level != "warning" || result.RuleID == "" {
				continue
			}

			message := fmt.Sprintf("Bicep warning %s", result.RuleID)
			if len(result.Locations) > 0 {
				region := result.Locations[0].PhysicalLocation.Region
				if region.StartLine > 0 && region.CharOffset > 0 {
					message = fmt.Sprintf(
						"Bicep warning %s at line %d, column %d",
						result.RuleID, region.StartLine, region.CharOffset)
				}
			}
			if _, ok := seen[message]; ok {
				continue
			}
			seen[message] = struct{}{}
			log.Printf("%s", message)
		}
	}
}

func (cli *Cli) runCommand(ctx context.Context, env []string, args ...string) (exec.RunResult, error) {
	runArgs := exec.NewRunArgs(cli.path, args...)
	if env != nil {
		runArgs = runArgs.WithEnv(env)
	}

	// Bicep diagnostics can include literal values resolved from any inherited
	// environment variable (for example, readEnvironmentVariable type errors).
	// There is no reliable way to distinguish secrets in compiler output, so
	// never write Bicep command output to debug logs. RunResult still retains
	// stdout and stderr for normal error handling and diagnostics.
	runArgs = runArgs.WithDebugLogging(false)

	return cli.runner.Run(ctx, runArgs)
}
