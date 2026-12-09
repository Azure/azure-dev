// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package projectctx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"azure.ai.connections/internal/exterrors"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/environment/azdcontext"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var plainEnvNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

// ReadAzdHostedSourcesFunc is a package-level seam so tests can stub the
// daemon-backed lookup without spinning up a real azd gRPC server.
var ReadAzdHostedSourcesFunc = readAzdHostedSources

// ResolveEnvironment resolves an endpoint exclusively from a named azd
// environment for lifecycle operations. Unlike Resolve, it never reads the
// default environment, global project context, or process environment.
func ResolveEnvironment(ctx context.Context, environmentName string) (*Resolved, error) {
	if strings.TrimSpace(environmentName) == "" {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidParameter,
			"an azd environment is required for lifecycle deployment",
			"select an azd environment with --environment <name>",
		)
	}
	client, err := azdext.NewAzdClient()
	if err != nil {
		return nil, fmt.Errorf("connect to azd for environment %q: %w", environmentName, err)
	}
	defer client.Close()

	// GetValues returns persisted values only. GetValue uses Getenv, which
	// includes process-variable fallbacks and would defeat this isolation.
	response, err := client.Environment().GetValues(ctx, &azdext.GetEnvironmentRequest{Name: environmentName})
	if err != nil {
		return nil, fmt.Errorf("read project endpoint from azd environment %q: %w", environmentName, err)
	}
	values := make(map[string]string, len(response.GetKeyValues()))
	for _, item := range response.GetKeyValues() {
		values[item.GetKey()] = item.GetValue()
	}
	for _, key := range []string{foundryEnvKey, azureAiEnvKey} {
		value := values[key]
		if strings.TrimSpace(value) == "" {
			continue
		}
		endpoint, _, err := Validate(value)
		if err != nil {
			return nil, err
		}
		return &Resolved{Endpoint: endpoint, Source: SourceAzdEnv, AzdEnvName: environmentName}, nil
	}
	suggestion := "set FOUNDRY_PROJECT_ENDPOINT (or AZURE_AI_PROJECT_ENDPOINT) in that azd environment"
	if azdcontext.IsValidEnvironmentName(environmentName) {
		// azd environment names allow characters and PowerShell numeric/parameter tokens that need double quotes,
		// but no characters that expand inside double quotes.
		envArg := environmentName
		if !plainEnvNameRE.MatchString(envArg) {
			envArg = `"` + envArg + `"`
		}
		suggestion = fmt.Sprintf("run `azd provision --environment %s` or %s", envArg, suggestion)
	}
	return nil, exterrors.Dependency(
		exterrors.CodeMissingProjectEndpoint,
		fmt.Sprintf("azd environment %q has no Foundry project endpoint", environmentName),
		suggestion,
	)
}

// readAzdHostedSources dials the azd daemon (if reachable) and reads both the
// active environment's project endpoint and the global-config project context
// in a single client lifetime. The active-env read prefers
// FOUNDRY_PROJECT_ENDPOINT and falls back to AZURE_AI_PROJECT_ENDPOINT (the key
// `azd ai agent init` / `azd add` persist). Errors talking to the daemon are
// returned only for non-Unavailable cases on the config read — Unavailable is
// treated as "no daemon" and the caller falls through to subsequent levels.
func readAzdHostedSources(ctx context.Context, environmentName string) (AzdHostedSources, error) {
	var out AzdHostedSources

	azdClient, err := azdext.NewAzdClient()
	if err != nil {
		// No azd client at all => no hosted sources, not an error.
		return out, nil
	}
	defer azdClient.Close()

	envName := environmentName
	if envName == "" {
		if envResp, err := azdClient.Environment().GetCurrent(
			ctx, &azdext.EmptyRequest{},
		); err == nil {
			envName = envResp.GetEnvironment().GetName()
		}
	}
	if envName != "" {
		for _, key := range []string{foundryEnvKey, azureAiEnvKey} {
			envVal, valErr := azdClient.Environment().GetValue(ctx, &azdext.GetEnvRequest{
				EnvName: envName,
				Key:     key,
			})
			if valErr == nil && envVal.Value != "" {
				out.EnvValue = envVal.Value
				out.EnvName = envName
				break
			}
		}
	}

	state, found, cfgErr := getProjectContext(ctx, azdClient)
	if cfgErr != nil {
		// A gRPC Unavailable code means the azd daemon is not reachable;
		// treat it the same as azdClient creation failing and fall through.
		// Any other error (e.g. parse failure) is a hard error.
		if !containsGRPCCode(cfgErr, codes.Unavailable) {
			return out, cfgErr
		}
	} else {
		out.CfgState = state
		out.CfgFound = found
	}

	return out, nil
}

// containsGRPCCode walks the error chain looking for a gRPC status with the
// specified code. fmt.Errorf("%w", ...) wraps errors without forwarding the
// GRPCStatus() method, so we must unwrap manually.
//
// Note: only follows errors.Unwrap chains; errors.Join multi-wraps are not traversed.
func containsGRPCCode(err error, code codes.Code) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		if st, ok := status.FromError(err); ok && st.Code() == code {
			return true
		}
	}
	return false
}

// Resolve resolves a Foundry project endpoint using the 5-level cascade:
//
//  1. --project-endpoint flag
//  2. Active azd env value (FOUNDRY_PROJECT_ENDPOINT, then AZURE_AI_PROJECT_ENDPOINT)
//  3. Global config: extensions.ai-projects.context.endpoint (read-only;
//     owned by azure.ai.projects)
//  4. Host environment variable (FOUNDRY_PROJECT_ENDPOINT, then AZURE_AI_PROJECT_ENDPOINT)
//  5. Structured error with actionable suggestion
//
// Invalid values at any level produce a hard validation error (no silent fallback).
func Resolve(ctx context.Context, opts ResolveOpts) (*Resolved, error) {
	// Level 1: explicit flag.
	if opts.FlagValue != "" {
		normalized, _, err := Validate(opts.FlagValue)
		if err != nil {
			return nil, err
		}
		return &Resolved{Endpoint: normalized, Source: SourceFlag}, nil
	}

	// Levels 2 + 3: azd-hosted sources (active env, then global config).
	sources, err := ReadAzdHostedSourcesFunc(ctx, opts.EnvironmentName)
	if err != nil {
		return nil, err
	}

	// Level 2: active azd environment's FOUNDRY_PROJECT_ENDPOINT (with the
	// AZURE_AI_PROJECT_ENDPOINT fallback applied in readAzdHostedSources).
	if sources.EnvValue != "" {
		normalized, _, err := Validate(sources.EnvValue)
		if err != nil {
			return nil, err
		}
		return &Resolved{
			Endpoint:   normalized,
			Source:     SourceAzdEnv,
			AzdEnvName: sources.EnvName,
		}, nil
	}

	// Level 3: global config (~/.azd/config.json).
	if sources.CfgFound && sources.CfgState.Endpoint != "" {
		normalized, _, err := Validate(sources.CfgState.Endpoint)
		if err != nil {
			return nil, err
		}
		return &Resolved{
			Endpoint: normalized,
			Source:   SourceGlobalConfig,
			SetAt:    sources.CfgState.SetAt,
		}, nil
	}

	// Level 4: host environment variable (FOUNDRY_PROJECT_ENDPOINT, then the
	// AZURE_AI_PROJECT_ENDPOINT fallback).
	for _, key := range []string{foundryEnvKey, azureAiEnvKey} {
		envVal := os.Getenv(key)
		if envVal == "" {
			continue
		}
		normalized, _, err := Validate(envVal)
		if err != nil {
			return nil, err
		}
		return &Resolved{Endpoint: normalized, Source: SourceFoundryEnv}, nil
	}

	// Level 5: structured error.
	return nil, NoEndpointError()
}
