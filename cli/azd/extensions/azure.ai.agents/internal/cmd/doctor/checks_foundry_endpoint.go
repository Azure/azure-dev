// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package doctor

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"azureaiagent/internal/pkg/foundryendpoint"
	"azureaiagent/internal/pkg/useragent"
)

// foundryProbeTimeout caps the per-probe HTTP round trip. The design
// (`.tmp/pr-8057/azd-ai-agent-doctor-remote-checks.md`) calls for a
// 10 s ceiling with no retries — doctor is a one-shot diagnostic, not
// a resilient client. The context is the only retry strategy: callers
// can re-run the doctor command. Setting this any longer punishes
// users on stuck DNS / VPN with multi-minute hangs.
const foundryProbeTimeout = 10 * time.Second

// rbacLink is the canonical learn.microsoft.com link surfaced when
// the 403 branch suggests checking `remote.rbac`. Pinned here (rather
// than in checks_auth.go) so the 401 vs 403 link rationale is local
// to the file that owns the disambiguation.
const rbacLink = "https://learn.microsoft.com/azure/ai-foundry/concepts/rbac-azure-ai-foundry"

type foundryProbeStage uint8

const (
	foundryProbePrepareRequest foundryProbeStage = iota + 1
	foundryProbeAcquireCredential
	foundryProbeSendRequest
)

// foundryProbeResult holds either an HTTP status or the stage and error that
// prevented the probe from obtaining a usable response. Errors can include
// credentials or untrusted URLs; their text must never be rendered.
// requestedURL is the configured probe URL, not a redirect target. Diagnostics
// redact it before rendering.
type foundryProbeResult struct {
	statusCode   int
	requestedURL string
	failedStage  foundryProbeStage
	err          error
}

// newCheckFoundryEndpoint produces Check `remote.foundry-endpoint`.
// It issues one authenticated GET against
// `<FOUNDRY_PROJECT_ENDPOINT>/agents?api-version=<DefaultAgentAPIVersion>&limit=1`
// and maps the HTTP status code to a precise fix:
//
//   - 200 — Pass: "endpoint reachable (HTTP 200)"
//   - 401 — Fail: "token expired or scope mismatch"; fix:
//     `azd auth login` (cross-references `remote.auth`)
//   - 403 — Fail: "wrong tenant or insufficient RBAC"; fix: confirm
//     active subscription/tenant matches the Foundry project, then
//     see check `remote.rbac` (C16) for role assignments
//   - 404 — Fail: "endpoint wrong or project gone"; fix: `azd
//     provision` or `azd env set FOUNDRY_PROJECT_ENDPOINT`
//   - 3xx — Fail: report the status and explain that redirects are not followed
//   - 5xx — Fail: "Foundry returned <status>"; fix: retry doctor;
//     report to Foundry status if persistent
//   - no usable response — Fail: diagnose the stage that failed, such as
//     credential acquisition or transport, without showing raw errors
//
// Skip-cascade (per design dependency matrix lines 112-117):
//
//  1. `local.project-endpoint-set` — without an endpoint there's no
//     URL to probe.
//  2. `remote.auth` — without a valid token the probe would always
//     401, duplicating `remote.auth`'s diagnosis.
//
// We do NOT additionally gate on `local.environment-selected` because
// `local.project-endpoint-set` already cascades from it. Double-gating
// would surface two skip messages for a single root cause.
func newCheckFoundryEndpoint(deps Dependencies) Check {
	apiVersion := deps.AgentAPIVersion
	return Check{
		ID:     "remote.foundry-endpoint",
		Name:   "Foundry project endpoint reachable",
		Remote: true,
		Fn: func(ctx context.Context, _ Options, prior []Result) Result {
			if priorBlocked(prior, "local.project-endpoint-set") {
				return Result{
					Status: StatusSkip,
					Message: "skipped: FOUNDRY_PROJECT_ENDPOINT is not set " +
						"(see check `local.project-endpoint-set`).",
				}
			}
			if priorBlocked(prior, "remote.auth") {
				return Result{
					Status: StatusSkip,
					Message: "skipped: auth probe did not succeed " +
						"(see check `remote.auth`).",
				}
			}
			endpoint := readProjectEndpoint(prior)
			if endpoint == "" {
				// Defensive: project-endpoint-set passed but its
				// Details didn't carry the value. Skip rather than
				// guess — the design forbids guessing endpoint values.
				return Result{
					Status: StatusSkip,
					Message: "skipped: upstream check passed but did not " +
						"surface FOUNDRY_PROJECT_ENDPOINT in its Details.",
				}
			}
			if apiVersion == "" {
				// Defensive: production wiring must populate this
				// from the package-level DefaultAgentAPIVersion
				// constant. If it didn't, surface a Skip with a
				// clear message instead of guessing or failing
				// with a confusing HTTP error.
				return Result{
					Status: StatusSkip,
					Message: "skipped: doctor wiring did not provide an " +
						"agent API version for the probe.",
				}
			}
			// Refuse untrusted origins before invoking the authenticated probe.
			if err := validateFoundryEndpoint(endpoint); err != nil {
				return Result{
					Status: StatusFail,
					Message: fmt.Sprintf(
						"FOUNDRY_PROJECT_ENDPOINT is invalid: %s.",
						err),
					Suggestion: "Set a valid HTTPS Foundry project endpoint with " +
						"`azd env set FOUNDRY_PROJECT_ENDPOINT <https://...>`.",
					Details: map[string]any{"validationError": err.Error()},
				}
			}

			probe := deps.probeFoundryEndpoint
			if probe == nil {
				probe = makeRealProbeFoundryEndpoint(apiVersion)
			}
			probeCtx, cancel := context.WithTimeout(ctx, foundryProbeTimeout)
			defer cancel()
			res := probe(probeCtx, endpoint)

			// Handle cancellation first, then distinguish a credential
			// timeout from a timeout waiting for the endpoint.
			if errors.Is(ctx.Err(), context.Canceled) ||
				errors.Is(res.err, context.Canceled) {
				return Result{
					Status:  StatusSkip,
					Message: "skipped: Foundry reachability probe was cancelled.",
				}
			}
			if errors.Is(probeCtx.Err(), context.DeadlineExceeded) ||
				errors.Is(res.err, context.DeadlineExceeded) {
				if res.failedStage == foundryProbeAcquireCredential {
					return Result{
						Status:  StatusFail,
						Message: "Token acquisition timed out before the Foundry request was sent.",
						Suggestion: "Retry `azd ai agent doctor`; if token acquisition still times out, " +
							"check network access to Azure sign-in and see check `remote.auth`.",
						Details: foundryDetails(endpoint, res),
					}
				}
				return Result{
					Status: StatusFail,
					Message: fmt.Sprintf(
						"Foundry endpoint did not respond within %s.",
						foundryProbeTimeout),
					Suggestion: "Verify your network / VPN, confirm the URL " +
						"in `FOUNDRY_PROJECT_ENDPOINT`, then retry " +
						"`azd ai agent doctor`.",
					Details: foundryDetails(endpoint, res),
				}
			}

			return classifyFoundryResult(endpoint, res)
		},
	}
}

// classifyFoundryResult maps a foundryProbeResult onto a doctor
// Result, leaving the skip-cascade / cancellation / timeout branches
// to the caller. Pulled out as a free function so unit tests can
// pin the status-code → message/suggestion table directly without
// stubbing the probe.
func classifyFoundryResult(endpoint string, res foundryProbeResult) Result {
	details := foundryDetails(endpoint, res)

	if res.statusCode == 0 {
		return classifyFoundryProbeFailure(endpoint, res, details)
	}

	switch {
	case res.statusCode == http.StatusOK:
		return Result{
			Status:  StatusPass,
			Message: fmt.Sprintf("endpoint reachable (HTTP %d)", res.statusCode),
			Details: details,
		}
	case res.statusCode == http.StatusUnauthorized:
		return Result{
			Status:  StatusFail,
			Message: "Foundry returned HTTP 401 (token expired or scope mismatch).",
			Suggestion: "Run `azd auth login` to refresh credentials; " +
				"if the issue persists, see check `remote.auth`.",
			Links:   []string{authLoginLink},
			Details: details,
		}
	case res.statusCode == http.StatusForbidden:
		return Result{
			Status: StatusFail,
			Message: "Foundry returned HTTP 403 " +
				"(wrong tenant or insufficient RBAC).",
			Suggestion: "Confirm the active azd subscription/tenant matches " +
				"the Foundry project's tenant; if it does, see check " +
				"`remote.rbac` for the role-assignment fix.",
			Links:   []string{rbacLink},
			Details: details,
		}
	case res.statusCode == http.StatusNotFound:
		return Result{
			Status: StatusFail,
			Message: "Foundry returned HTTP 404 " +
				"(endpoint is wrong or the project no longer exists).",
			Suggestion: "Run `azd provision` to (re)create the Foundry " +
				"project, or `azd env set FOUNDRY_PROJECT_ENDPOINT " +
				"<https://...>` to point at an existing one.",
			Details: details,
		}
	case res.statusCode >= 300 && res.statusCode < 400:
		return Result{
			Status:  StatusFail,
			Message: fmt.Sprintf("Foundry returned HTTP %d; the probe does not follow redirects.", res.statusCode),
			Suggestion: "Verify `FOUNDRY_PROJECT_ENDPOINT` points directly to the Foundry project " +
				"and check whether a proxy is redirecting requests.",
			Details: details,
		}
	case res.statusCode >= 500 && res.statusCode <= 599:
		return Result{
			Status: StatusFail,
			Message: fmt.Sprintf(
				"Foundry returned HTTP %d (service-side error).",
				res.statusCode),
			Suggestion: "Retry `azd ai agent doctor` after a moment; if the " +
				"failure persists, check the Azure AI Foundry status page.",
			Details: details,
		}
	default:
		return Result{
			Status: StatusFail,
			Message: fmt.Sprintf(
				"Foundry returned unexpected HTTP %d.", res.statusCode),
			Suggestion: "Inspect the response in `--verbose` mode and verify " +
				"`FOUNDRY_PROJECT_ENDPOINT` is correct.",
			Details: details,
		}
	}
}

func classifyFoundryProbeFailure(endpoint string, res foundryProbeResult, details map[string]any) Result {
	result := Result{Status: StatusFail, Details: details}
	switch res.failedStage {
	case foundryProbePrepareRequest:
		result.Message = "Could not prepare the Foundry reachability request."
		result.Suggestion = "Verify the URL in `FOUNDRY_PROJECT_ENDPOINT`."
	case foundryProbeAcquireCredential:
		result.Message = "Could not acquire a Foundry token; no request was sent to the endpoint."
		result.Suggestion = "Run `azd auth login` to refresh credentials; if the issue persists, see check `remote.auth`."
		result.Links = []string{authLoginLink}
	default:
		result.Message, result.Suggestion = foundryTransportDiagnosis(endpointHost(endpoint), res.err)
	}
	return result
}

// foundryTransportDiagnosis uses error types, not error text. In particular,
// http.Client can reject a malformed redirect Location before CheckRedirect is
// called. The resulting error can quote the Location but has no reliable type
// to distinguish it from other failures to obtain a usable HTTP response.
func foundryTransportDiagnosis(host string, err error) (message, suggestion string) {
	const networkFix = "Verify network / VPN / firewall reachability and the URL in `FOUNDRY_PROJECT_ENDPOINT`."
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return fmt.Sprintf("DNS lookup failed while reaching %s.", host), networkFix
	}
	_, certErr := errors.AsType[*tls.CertificateVerificationError](err)
	_, recordErr := errors.AsType[tls.RecordHeaderError](err)
	if certErr || recordErr {
		return fmt.Sprintf("Could not establish a TLS connection to %s.", host),
			"Check your TLS proxy or certificate configuration and verify `FOUNDRY_PROJECT_ENDPOINT`."
	}
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return fmt.Sprintf("Network error while reaching %s.", host), networkFix
	}
	return fmt.Sprintf("No usable HTTP response from %s.", host),
		"Verify `FOUNDRY_PROJECT_ENDPOINT` and check for proxy or network issues."
}

// makeRealProbeFoundryEndpoint returns the production probe closure
// for the given api-version. The api-version is read from the
// package-level DefaultAgentAPIVersion constant by the doctor
// command's Cobra wiring and passed in via
// `Dependencies.AgentAPIVersion`, so drift between the diagnostic
// and the runtime invoke flow is impossible: both pin to the same
// constant.
//
// The closure issues a single GET — no retries. It uses the same
// credential + scope as the production runtime path
// (`internal/cmd/agent_context.go:newAgentCredential` and
// `internal/pkg/agents/agent_api/operations.go`'s
// `https://ai.azure.com/.default` scope) so the doctor's diagnosis
// applies directly to what the runtime invoke flow needs.
//
// The response body is drained but not parsed: we only need the
// status code. Draining lets the underlying HTTP/2 stream be
// returned to the connection pool. The body bytes are never
// surfaced to the user.
func makeRealProbeFoundryEndpoint(apiVersion string) func(context.Context, string) foundryProbeResult {
	return makeFoundryEndpointProbe(apiVersion, func() (azcore.TokenCredential, error) {
		return azidentity.NewAzureDeveloperCLICredential(nil)
	}, newFoundryProbeHTTPClient())
}

// newFoundryProbeHTTPClient limits authenticated doctor probes to the original request.
func newFoundryProbeHTTPClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func makeFoundryEndpointProbe(
	apiVersion string,
	newCredential func() (azcore.TokenCredential, error),
	client *http.Client,
) func(context.Context, string) foundryProbeResult {
	return func(ctx context.Context, endpoint string) foundryProbeResult {
		probeURL, err := buildFoundryProbeURL(endpoint, apiVersion)
		if err != nil {
			return foundryProbeResult{
				failedStage: foundryProbePrepareRequest,
				err:         fmt.Errorf("build probe URL: %w", err),
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
		if err != nil {
			return foundryProbeResult{failedStage: foundryProbePrepareRequest, err: err, requestedURL: probeURL}
		}

		cred, err := newCredential()
		if err != nil {
			return foundryProbeResult{
				failedStage:  foundryProbeAcquireCredential,
				err:          fmt.Errorf("create credential: %w", err),
				requestedURL: probeURL,
			}
		}
		tok, err := cred.GetToken(ctx, policy.TokenRequestOptions{
			Scopes: []string{authScope},
		})
		if err != nil {
			return foundryProbeResult{failedStage: foundryProbeAcquireCredential, err: err, requestedURL: probeURL}
		}

		req.Header.Set("Authorization", "Bearer "+tok.Token)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", useragent.Doctor())

		resp, err := client.Do(req)
		if err != nil {
			return foundryProbeResult{failedStage: foundryProbeSendRequest, err: err, requestedURL: probeURL}
		}
		defer func() {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}()
		return foundryProbeResult{
			statusCode:   resp.StatusCode,
			requestedURL: probeURL,
		}
	}
}

// validateFoundryEndpoint checks that the endpoint has a trusted HTTPS Foundry origin.
func validateFoundryEndpoint(endpoint string) error {
	_, err := parseFoundryProbeEndpoint(endpoint)
	return err
}

func parseFoundryProbeEndpoint(endpoint string) (*url.URL, error) {
	trimmed := strings.TrimSpace(endpoint)
	if trimmed == "" {
		return nil, errors.New("endpoint is empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		// url.Parse errors can include the entire input, including credentials.
		return nil, errors.New("not a valid URL")
	}
	if err := foundryendpoint.ValidateOrigin(u); err != nil {
		return nil, err
	}
	return u, nil
}

// buildFoundryProbeURL joins the user-supplied endpoint with the
// fixed `/agents` path and the canonical api-version / `limit=1`
// query parameters. It parses the endpoint FIRST and then mutates
// the parsed URL's Path / RawQuery / Fragment so user-supplied
// query strings or fragments cannot displace the `/agents` segment:
//
//   - Trailing slashes on the endpoint Path are tolerated (so users
//     who set `.../projects/example/` and `.../projects/example` see
//     the same probe URL).
//   - Any user-supplied `?api-version=foo` (or any other query
//     parameter) is dropped: we overwrite RawQuery wholesale with
//     the canonical pair.
//   - Any user-supplied `#fragment` is dropped: fragments are never
//     sent over the wire and would prevent `/agents` from landing on
//     the URL Path.
//   - The endpoint must have a trusted HTTPS Foundry origin, even when
//     the caller bypasses the check entry point.
//
// We use `limit=1` (not `$top=1`) to match the production runtime
// client in `internal/pkg/agents/agent_api/operations.go`, so a Pass
// here proves the same query shape the runtime invoke flow uses.
func buildFoundryProbeURL(endpoint, apiVersion string) (string, error) {
	u, err := parseFoundryProbeEndpoint(endpoint)
	if err != nil {
		return "", err
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/agents"
	u.Fragment = ""
	u.RawFragment = ""
	q := url.Values{}
	q.Set("api-version", apiVersion)
	q.Set("limit", "1")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// endpointHost returns the validated host or a generic label for invalid input.
func endpointHost(endpoint string) string {
	u, err := parseFoundryProbeEndpoint(endpoint)
	if err != nil {
		return "the Foundry endpoint"
	}
	return u.Host
}

// readProjectEndpoint pulls the FOUNDRY_PROJECT_ENDPOINT value out
// of the upstream `local.project-endpoint-set` check's Details map.
// Returns "" if not present or not a non-empty string — the caller
// is responsible for deciding whether that is a Skip or a hard fail.
func readProjectEndpoint(prior []Result) string {
	for _, p := range prior {
		if p.ID != "local.project-endpoint-set" {
			continue
		}
		v, ok := p.Details["projectEndpoint"].(string)
		if !ok {
			return ""
		}
		return strings.TrimSpace(v)
	}
	return ""
}

// foundryDetails includes only validated, redacted URLs and the response status.
func foundryDetails(endpoint string, res foundryProbeResult) map[string]any {
	d := map[string]any{}
	for key, value := range map[string]string{"endpoint": endpoint, "requestedURL": res.requestedURL} {
		if u, err := parseFoundryProbeEndpoint(value); err == nil {
			u.User = nil
			u.RawQuery, u.Fragment, u.RawFragment = "", "", ""
			u.ForceQuery = false
			d[key] = u.String()
		}
	}
	if res.statusCode != 0 {
		d["statusCode"] = res.statusCode
	}
	return d
}
