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

// SnapshotStagingError reports a local snapshot preparation failure without
// exposing arbitrary filesystem or compiler error text in validation logs.
type SnapshotStagingError struct {
	Stage  string
	Reason string
	Cause  error
}

func (e *SnapshotStagingError) Error() string {
	return fmt.Sprintf("%s: %s", e.Stage, e.Reason)
}

func (e *SnapshotStagingError) Unwrap() error { return e.Cause }

func snapshotStagingError(stage string, cause error) error {
	if stagingErr, ok := errors.AsType[*SnapshotStagingError](cause); ok {
		return stagingErr
	}
	reason := "required filesystem security checks could not be completed"
	switch {
	case errors.Is(cause, os.ErrPermission):
		reason = "permission denied"
	case errors.Is(cause, os.ErrNotExist):
		reason = "required path does not exist"
	}
	return &SnapshotStagingError{Stage: stage, Reason: reason, Cause: cause}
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
	retryArgs      []string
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
		if _, ok := errors.AsType[*exec.ExitError](e.Cause); !ok {
			message += ": " + e.Cause.Error()
		}
	}
	shell := "your shell"
	if runtime.GOOS == "windows" {
		shell = "PowerShell"
	}
	retryArgs := e.retryArgs
	if len(retryArgs) == 0 {
		retryArgs = []string{e.Command, e.sourceFilePath}
	}
	command := shellCommand(e.Executable, retryArgs...)
	switch e.Command {
	case "build":
		message += fmt.Sprintf(
			". Retry locally in %s with %s to see Bicep's readable compiler diagnostics. "+
				"Keep the terminal private because diagnostics may contain environment-derived values.",
			shell, command,
		)
	case "build-params":
		if runtime.GOOS == "windows" {
			command += " | Out-Null"
		} else {
			command += " >/dev/null"
		}
		message += fmt.Sprintf(
			". Retry locally in %s with %s and the same azd environment values. "+
				"JSON stdout is discarded; keep the terminal private because stderr "+
				"diagnostics may still contain resolved values.",
			shell, command,
		)
	case "snapshot":
		message += fmt.Sprintf(
			". Retry locally in %s with %s and the original azd environment values "+
				"on a private copy of the input; this keeps the existing baseline intact. "+
				"Keep the terminal private because diagnostics may contain resolved values.",
			shell, command,
		)
	}
	return message
}

// shellCommand formats an executable and arguments for the user's interactive shell.
// PowerShell requires the call operator for quoted executable paths.
func shellCommand(executable string, args ...string) string {
	return shellCommandForOS(runtime.GOOS, executable, args...)
}

func shellCommandForOS(goos, executable string, args ...string) string {
	quote := func(value string) string {
		if goos == "windows" {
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
	if goos == "windows" {
		prefix = "& "
	}
	return prefix + strings.Join(parts, " ")
}

func (e *BicepCommandError) Unwrap() error { return e.Cause }

func newBicepCommandError(
	executable, command, sourceFile string, result exec.RunResult, runErr error, parseSARIF bool, retryArgs ...string,
) error {
	// Preserve process classification and launch failures, but never retain the
	// command runner's captured compiler output in the returned error chain.
	var cause error
	if exitErr, ok := errors.AsType[*exec.ExitError](runErr); ok {
		cause = exitErr.WithoutOutput()
	} else if launchErr, ok := errors.AsType[*osexec.Error](runErr); ok {
		cause = launchErr
	} else if pathErr, ok := errors.AsType[*os.PathError](runErr); ok {
		cause = pathErr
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
		retryArgs:      slices.Clone(retryArgs),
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
		return BuildResult{}, newBicepCommandError(
			cli.path, "build", file, buildRes, err, true, "build", file, "--stdout",
		)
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
		return BuildResult{}, newBicepCommandError(
			cli.path, "build-params", file, buildRes, err, true, "build-params", file, "--stdout",
		)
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
	// WorkingDir preserves project configuration discovery for staged parameter files.
	WorkingDir string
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

// WithWorkingDir sets the project directory used to resolve Bicep configuration.
func (o SnapshotOptions) WithWorkingDir(dir string) SnapshotOptions {
	o.WorkingDir = dir
	return o
}

func createBicepSnapshotTempDir(content []byte, sourceFile string) (string, error) {
	if runtime.GOOS != "windows" {
		return osutil.CreateOwnerOnlyTempDir("azd-bicep-snapshot-")
	}

	usingPath, usingErr := BicepParamUsingPath(content)
	registryUsing := usingErr == nil && IsBicepRegistryReference(usingPath)
	if usingErr != nil {
		return osutil.CreateOwnerOnlyTempDir("azd-bicep-snapshot-")
	}
	if registryUsing && !bicepParamHasLocalReferences(content) {
		return osutil.CreateOwnerOnlyTempDir("azd-bicep-snapshot-")
	}
	templatePath := usingPath
	if registryUsing {
		// Registry `using` references do not constrain the volume, but local
		// imports/extends/file loads still need staging beside the source drive.
		templatePath = sourceFile
	} else if !filepath.IsAbs(templatePath) {
		templatePath = filepath.Join(filepath.Dir(sourceFile), templatePath)
	}
	templatePath, err := filepath.Abs(templatePath)
	if err != nil {
		return "", fmt.Errorf("resolving Bicep template volume: %w", err)
	}
	templateVolume := filepath.VolumeName(templatePath)

	candidates := []string{
		os.Getenv("AZD_BICEP_SNAPSHOT_TEMP_DIR"),
		os.TempDir(),
	}
	if home, homeErr := os.UserHomeDir(); homeErr == nil {
		candidates = append(candidates, filepath.Join(home, "AppData", "Local", "Temp"), home)
	}
	seen := make(map[string]struct{})
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		absolute, absErr := filepath.Abs(candidate)
		if absErr != nil || !strings.EqualFold(filepath.VolumeName(absolute), templateVolume) {
			continue
		}
		absolute = filepath.Clean(absolute)
		if _, exists := seen[absolute]; exists {
			continue
		}
		seen[absolute] = struct{}{}
		if err := osutil.VerifyOwnerOnlyDirectory(absolute); err != nil {
			continue
		}
		dir, createErr := osutil.CreateOwnerOnlyTempDirIn(absolute, "azd-bicep-snapshot-")
		if createErr == nil {
			return dir, nil
		}
	}
	reason := "no verified temporary directory is available on the template volume; " +
		"set AZD_BICEP_SNAPSHOT_TEMP_DIR to a protected writable directory on that volume"
	return "", &SnapshotStagingError{
		Stage:  "creating private Bicep snapshot directory",
		Reason: reason,
		Cause:  errors.New("no verified same-volume temporary directory"),
	}
}

// bicepParamHasLocalReferences reports local file dependencies in a parameter file
// whose `using` target is registry-backed. These still need same-volume staging on
// Windows because their paths are rebased into the private snapshot directory.
func bicepParamHasLocalReferences(content []byte) bool {
	loads, err := parseBicepFileLoadReferences(content)
	if err == nil && len(loads) > 0 {
		return true
	}
	for _, match := range regexp.MustCompile(`(?m)\b(?:from|extends)\s+[\"']([^\"']+)[\"']`).FindAllSubmatch(content, -1) {
		if len(match) > 1 && !IsBicepRegistryReference(string(match[1])) {
			return true
		}
	}
	return false
}

// Snapshot runs `bicep snapshot` against a private copy of the parameter file and its
// compile-time file dependencies. It preserves the original project working directory
// and bicepconfig.json, copies the existing baseline for validate mode, reads the generated
// snapshot, and removes the private staging directory without changing workspace files.
func (cli *Cli) Snapshot(ctx context.Context, file string, opts SnapshotOptions) ([]byte, error) {
	if err := cli.ensureInstalledOnce(ctx); err != nil {
		return nil, fmt.Errorf("ensuring bicep is installed: %w", err)
	}
	absoluteFile, err := filepath.Abs(file)
	if err != nil {
		return nil, fmt.Errorf("resolving bicepparam file path: %w", err)
	}
	file = absoluteFile

	args := []string{"snapshot", file}
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode != "" {
		args = append(args, "--mode", mode)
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

	inputExt := filepath.Ext(file)
	content, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("reading bicepparam file: %w", err)
	}
	workingDir := opts.WorkingDir
	if workingDir == "" {
		workingDir = filepath.Dir(file)
	}
	workingDir, err = filepath.Abs(workingDir)
	if err != nil {
		return nil, fmt.Errorf("resolving Bicep project directory: %w", err)
	}
	// Preserve the configuration discovered from the original parameter file
	// before considering the project and referenced template directories.
	configDirs := []string{filepath.Dir(file)}
	if usingPath, usingErr := BicepParamUsingPath(content); usingErr == nil &&
		!IsBicepRegistryReference(usingPath) {
		templatePath := usingPath
		if !filepath.IsAbs(templatePath) {
			templatePath = filepath.Join(filepath.Dir(file), templatePath)
		}
		configDirs = append(configDirs, filepath.Dir(templatePath))
	}
	configDirs = append(configDirs, workingDir)

	// Keep transient inputs and outputs outside the workspace. Windows requires
	// the staged parameter file and its original template to share a volume
	// because Bicep only accepts relative using paths.
	privateDir, err := createBicepSnapshotTempDir(content, file)
	if err != nil {
		return nil, snapshotStagingError("creating private Bicep snapshot directory", err)
	}
	defer func() {
		//nolint:gosec // privateDir is created and verified by osutil as owner-only.
		if err := os.RemoveAll(privateDir); err != nil {
			log.Printf("warning: failed to remove private Bicep snapshot directory")
		}
	}()
	configContent := []byte("{}")
	if configFile := findBicepConfigFile(configDirs...); configFile != "" {
		configContent, err = os.ReadFile(configFile)
		if err != nil {
			return nil, snapshotStagingError("reading Bicep configuration for snapshot", err)
		}
		configContent, err = preserveBicepConfigExtends(configContent, configFile)
		if err != nil {
			return nil, snapshotStagingError("preserving Bicep configuration inheritance", err)
		}
	}
	// Always place a config beside the staged parameter file. An empty config
	// prevents Bicep from accidentally discovering unrelated configs in temp ancestors.
	if writeErr := writeOwnerOnlyFile(filepath.Join(privateDir, "bicepconfig.json"), configContent); writeErr != nil {
		return nil, snapshotStagingError("staging Bicep configuration for snapshot", writeErr)
	}
	content, err = stageBicepParamDependencies(content, file, privateDir)
	if err != nil {
		return nil, snapshotStagingError("staging Bicep parameter file dependencies", err)
	}
	content, err = rewriteBicepParamUsingPath(content, file, privateDir)
	if err != nil {
		return nil, fmt.Errorf("preparing private bicepparam file: %w", err)
	}
	content, err = rewriteBicepParamModuleReferences(content, file, privateDir)
	if err != nil {
		return nil, fmt.Errorf("rebasing Bicep parameter imports: %w", err)
	}
	snapshotInput := filepath.Join(privateDir, "input"+inputExt)
	tmp, err := osutil.CreateOwnerOnly(snapshotInput)
	if err != nil {
		return nil, snapshotStagingError("creating temporary bicepparam file", err)
	}
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return nil, snapshotStagingError("writing temporary bicepparam file", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return nil, snapshotStagingError("syncing temporary bicepparam file", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, snapshotStagingError("closing temporary bicepparam writer", err)
	}

	snapshotFile := strings.TrimSuffix(snapshotInput, filepath.Ext(snapshotInput)) + ".snapshot.json"
	if mode != "validate" {
		if err := writeOwnerOnlyFile(snapshotFile, nil); err != nil {
			return nil, snapshotStagingError("creating private snapshot file", err)
		}
	} else {
		originalSnapshot := strings.TrimSuffix(file, filepath.Ext(file)) + ".snapshot.json"
		baseline, readErr := os.ReadFile(originalSnapshot)
		if readErr == nil {
			if err := writeOwnerOnlyFile(snapshotFile, baseline); err != nil {
				return nil, snapshotStagingError("copying snapshot baseline for validate mode", err)
			}
		} else if !errors.Is(readErr, os.ErrNotExist) {
			return nil, fmt.Errorf("reading snapshot baseline for validate mode: %w", readErr)
		}
	}
	retryArgs := slices.Clone(args)
	retryArgs[1] = "<private-copy-of-input.bicepparam>"
	args[1] = snapshotInput
	if result, err := cli.runCommandWithCwd(ctx, opts.Env, workingDir, args...); err != nil {
		return nil, newBicepCommandError(
			cli.path, "snapshot", file, result, err, false, retryArgs...,
		)
	}

	//nolint:gosec // snapshotFile is a fixed child of the verified private staging directory.
	data, err := os.ReadFile(snapshotFile)
	if err != nil {
		return nil, fmt.Errorf("reading snapshot file %s: %w", snapshotFile, err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("reading snapshot file %s: snapshot command did not produce output", snapshotFile)
	}

	return data, nil
}

func writeOwnerOnlyFile(path string, content []byte) error {
	file, err := osutil.CreateOwnerOnly(path)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(content)
	syncErr := file.Sync()
	closeErr := file.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		//nolint:gosec // path is an internal child path inside a verified private directory.
		removeErr := os.Remove(path)
		return errors.Join(writeErr, syncErr, closeErr, removeErr)
	}
	return nil
}

// preserveBicepConfigExtends rewrites only the staged config's extends edge to
// an absolute path. Bicep then loads each inherited config from its original
// location, so relative extends and other relative config settings keep their
// original base directory throughout the inheritance chain.
func preserveBicepConfigExtends(content []byte, configFile string) ([]byte, error) {
	var config map[string]json.RawMessage
	if err := json.Unmarshal(content, &config); err != nil {
		return nil, fmt.Errorf("parsing Bicep configuration: %w", err)
	}
	rawExtends, ok := config["extends"]
	if !ok {
		return content, nil
	}
	var extends string
	if err := json.Unmarshal(rawExtends, &extends); err != nil {
		return nil, fmt.Errorf("parsing Bicep configuration extends path: %w", err)
	}
	if IsBicepRegistryReference(extends) || filepath.IsAbs(extends) {
		return content, nil
	}
	absolute, err := filepath.Abs(filepath.Join(filepath.Dir(configFile), filepath.FromSlash(extends)))
	if err != nil {
		return nil, fmt.Errorf("resolving Bicep configuration extends path: %w", err)
	}
	updated, err := json.Marshal(absolute)
	if err != nil {
		return nil, err
	}
	config["extends"] = updated
	return json.Marshal(config)
}

func findBicepConfigFile(directories ...string) string {
	seen := make(map[string]struct{})
	for _, directory := range directories {
		absolute, err := filepath.Abs(directory)
		if err != nil {
			continue
		}
		for current := filepath.Clean(absolute); ; current = filepath.Dir(current) {
			if _, ok := seen[current]; !ok {
				seen[current] = struct{}{}
				candidate := filepath.Join(current, "bicepconfig.json")
				if info, statErr := os.Stat(candidate); statErr == nil && info.Mode().IsRegular() {
					return candidate
				}
			}
			parent := filepath.Dir(current)
			if parent == current {
				break
			}
		}
	}
	return ""
}

func stageBicepParamDependencies(content []byte, sourceFile, stagingDir string) ([]byte, error) {
	references, err := parseBicepFileLoadReferences(content)
	if err != nil {
		return nil, err
	}
	if len(references) == 0 {
		return content, nil
	}

	dependencyDir := filepath.Join(stagingDir, "dependencies")
	//nolint:gosec // stagingDir is created by osutil as an owner-only directory.
	if err := os.Mkdir(dependencyDir, osutil.PermissionDirectoryOwnerOnly); err != nil &&
		!errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("creating private dependency directory: %w", err)
	}

	type replacement struct {
		start, end int
		value      string
	}
	staged := make(map[string]string)
	replacements := make([]replacement, 0, len(references))
	for index, reference := range references {
		if strings.Contains(reference.path, "${") {
			return nil, fmt.Errorf("Bicep file-load paths must be literal strings")
		}
		dependencyPath := reference.path
		if !filepath.IsAbs(dependencyPath) {
			dependencyPath = filepath.Join(filepath.Dir(sourceFile), filepath.FromSlash(dependencyPath))
		}
		dependencyPath, err = filepath.Abs(dependencyPath)
		if err != nil {
			return nil, fmt.Errorf("resolving Bicep file dependency: %w", err)
		}
		relativePath, ok := staged[dependencyPath]
		if !ok {
			data, readErr := os.ReadFile(dependencyPath)
			if readErr != nil {
				return nil, fmt.Errorf("reading Bicep file dependency: %w", readErr)
			}
			name := fmt.Sprintf("dependency-%03d%s", index, filepath.Ext(dependencyPath))
			relativePath = filepath.Join("dependencies", name)
			stagedPath := filepath.Join(stagingDir, relativePath)
			if writeErr := writeOwnerOnlyFile(stagedPath, data); writeErr != nil {
				return nil, fmt.Errorf("creating private Bicep dependency: %w", writeErr)
			}
			staged[dependencyPath] = relativePath
		}
		replacements = append(replacements, replacement{
			start: reference.start,
			end:   reference.end,
			value: string(reference.quote) + EscapeBicepStringLiteral(filepath.ToSlash(relativePath)) +
				string(reference.quote),
		})
	}

	for i := len(replacements) - 1; i >= 0; i-- {
		replacement := replacements[i]
		updated := make([]byte, 0, len(content)+len(replacement.value))
		updated = append(updated, content[:replacement.start]...)
		updated = append(updated, replacement.value...)
		updated = append(updated, content[replacement.end:]...)
		content = updated
	}
	return content, nil
}

// rewriteBicepParamUsingPath makes a local template reference independent of the
// private staging directory while preserving every other byte in the parameter file.
func rewriteBicepParamUsingPath(content []byte, sourceFile, stagingDir string) ([]byte, error) {
	usingPath, start, end, quote, err := parseBicepUsing(content)
	if err != nil {
		// Keep compatibility with callers that pass non-parameter fixtures.
		if errors.Is(err, errBicepUsingNotFound) {
			return content, nil
		}
		return nil, err
	}
	if IsBicepRegistryReference(usingPath) {
		return content, nil
	}

	absoluteSource, err := filepath.Abs(sourceFile)
	if err != nil {
		return nil, err
	}
	template := usingPath
	if !filepath.IsAbs(template) {
		template = filepath.Join(filepath.Dir(absoluteSource), template)
	}
	template, err = filepath.Abs(template)
	if err != nil {
		return nil, err
	}
	template, err = filepath.Rel(stagingDir, template)
	if err != nil {
		return nil, fmt.Errorf("making Bicep template path relative to private staging: %w", err)
	}
	replacement := string(quote) + EscapeBicepStringLiteral(filepath.ToSlash(template)) + string(quote)
	result := make([]byte, 0, len(content)-end+start+len(replacement))
	result = append(result, content[:start]...)
	result = append(result, replacement...)
	result = append(result, content[end:]...)
	return result, nil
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
	if json.Unmarshal([]byte(stderr), &diagnostics) != nil || diagnostics.Runs == nil {
		sarif := extractBicepSARIF(stderr)
		if sarif == "" || json.Unmarshal([]byte(sarif), &diagnostics) != nil {
			return
		}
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
	return cli.runCommandWithCwd(ctx, env, "", args...)
}

func (cli *Cli) runCommandWithCwd(
	ctx context.Context, env []string, cwd string, args ...string,
) (exec.RunResult, error) {
	executable := cli.path
	if executable != "" && executable != filepath.Base(executable) && !filepath.IsAbs(executable) {
		if absolute, err := filepath.Abs(executable); err == nil {
			executable = absolute
		}
	}
	runArgs := exec.NewRunArgs(executable, args...)
	if cwd != "" {
		runArgs = runArgs.WithCwd(cwd)
	}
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
