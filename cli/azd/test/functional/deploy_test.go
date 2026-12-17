// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/azure/azure-dev/cli/azd/pkg/osutil"
	"github.com/azure/azure-dev/cli/azd/test/azdcli"
	"github.com/azure/azure-dev/cli/azd/test/recording"
	"github.com/sethvargo/go-retry"
	"github.com/stretchr/testify/require"
)

// test for errors when running deploy in invalid working directories
func Test_CLI_Deploy_Err_WorkingDirectory(t *testing.T) {
	// running this test in parallel is ok as it uses a t.TempDir()
	t.Parallel()
	ctx, cancel := newTestContext(t)
	defer cancel()

	dir := tempDirWithDiagnostics(t)
	t.Logf("DIR: %s", dir)

	cli := azdcli.NewCLI(t)
	cli.WorkingDirectory = dir
	cli.Env = append(os.Environ(), "AZURE_LOCATION=eastus2")

	err := copySample(dir, "webapp")
	require.NoError(t, err, "failed expanding sample")

	_, err = cli.RunCommandWithStdIn(ctx, stdinForInit("testenv"), "init")
	require.NoError(t, err)

	// Otherwise, deploy with 'infrastructure has not been provisioned. Run `azd provision`'
	_, err = cli.RunCommand(ctx, "env", "set", "AZURE_SUBSCRIPTION_ID", cfg.SubscriptionID)
	require.NoError(t, err)

	// cd infra
	err = os.MkdirAll(filepath.Join(dir, "infra"), osutil.PermissionDirectory)
	require.NoError(t, err)
	cli.WorkingDirectory = filepath.Join(dir, "infra")

	result, err := cli.RunCommand(ctx, "deploy")
	require.Error(t, err, "deploy should fail in non-project and non-service directory")
	require.Contains(t, result.Stdout, "current working directory")
}

// test for azd deploy with invalid flag options
func Test_CLI_DeployInvalidFlags(t *testing.T) {
	// running this test in parallel is ok as it uses a t.TempDir()
	t.Parallel()
	ctx, cancel := newTestContext(t)
	defer cancel()

	dir := tempDirWithDiagnostics(t)
	t.Logf("DIR: %s", dir)

	envName := randomEnvName()
	t.Logf("AZURE_ENV_NAME: %s", envName)

	cli := azdcli.NewCLI(t)
	cli.WorkingDirectory = dir
	cli.Env = append(os.Environ(), "AZURE_LOCATION=eastus2")

	err := copySample(dir, "webapp")
	require.NoError(t, err, "failed expanding sample")

	_, err = cli.RunCommandWithStdIn(ctx, stdinForInit(envName), "init")
	require.NoError(t, err)

	// Otherwise, deploy with 'infrastructure has not been provisioned. Run `azd provision`'
	_, err = cli.RunCommand(ctx, "env", "set", "AZURE_SUBSCRIPTION_ID", cfg.SubscriptionID)
	require.NoError(t, err)

	// invalid service name
	res, err := cli.RunCommand(ctx, "deploy", "badServiceName")
	require.Error(t, err)
	require.Contains(t, res.Stdout, "badServiceName")

	// --service with --all
	res, err = cli.RunCommand(ctx, "deploy", "web", "--all")
	require.Error(t, err)
	require.Contains(t, res.Stdout, "--all")
	require.Contains(t, res.Stdout, "<service>")

	// --from-package with --all
	res, err = cli.RunCommand(ctx, "deploy", "--all", "--from-package", "output")
	require.Error(t, err)
	require.Contains(t, res.Stdout, "--all")
	require.Contains(t, res.Stdout, "--from-package")
}

// Test_CLI_Deploy_SlotDeployment tests the deployment slot feature where:
// - Initial deployment (via `azd up`) deploys to main app using SLOT_NAME=production
// - Subsequent deployment (via `azd deploy`) deploys only to the staging slot using env var
// - The main app retains the original version while slot gets the update
func Test_CLI_Deploy_SlotDeployment(t *testing.T) {
	t.Parallel()
	ctx, cancel := newTestContext(t)
	defer cancel()

	dir := tempDirWithDiagnostics(t)
	t.Logf("DIR: %s", dir)

	session := recording.Start(t)

	envName := randomOrStoredEnvName(session)
	t.Logf("AZURE_ENV_NAME: %s", envName)

	cli := azdcli.NewCLI(t, azdcli.WithSession(session))
	cli.WorkingDirectory = dir
	cli.Env = append(cli.Env, os.Environ()...)
	// Experiment (see issue #9235): use westus3 instead of eastus2 to avoid the recurring
	// App Service "No available instances to satisfy this request" capacity failures that East US 2
	// has been hitting on live nightly runs. Playback is unaffected (the recording proxy matches on
	// method + URL only and no request URL contains the region).
	cli.Env = append(cli.Env, "AZURE_LOCATION=westus3")

	// Deploy to main app on initial `azd up` — explicit targeting required when slots exist
	cli.Env = append(cli.Env, "AZD_DEPLOY_API_SLOT_NAME=production")

	defer cleanupDeployments(ctx, t, cli, session, envName)

	// Defer cleanup to delete resource group regardless of test outcome
	// The resource group name follows the pattern: rg-{envName}
	t.Cleanup(func() {
		cleanupRg(context.Background(), t, cli, session, "rg-"+envName)
	})

	err := copySample(dir, "webapp-slots")
	require.NoError(t, err, "failed expanding sample")

	_, err = cli.RunCommandWithStdIn(ctx, stdinForInit(envName), "init")
	require.NoError(t, err)

	// Run azd up - provision and deploy to main app (SLOT_NAME=production)
	t.Logf("Running azd up (provision + deploy to main app)\n")
	_, err = cli.RunCommandWithStdIn(ctx, stdinForProvision(), "up")
	require.NoError(t, err)

	// Get the deployed URLs from environment
	result, err := cli.RunCommand(ctx, "env", "get-values", "-o", "json", "--cwd", dir)
	require.NoError(t, err)

	var envValues map[string]any
	err = json.Unmarshal([]byte(result.Stdout), &envValues)
	require.NoError(t, err)

	websiteURL := envValues["WEBSITE_URL"].(string)
	slotURL := envValues["SLOT_URL"].(string)
	t.Logf("Main app URL: %s", websiteURL)
	t.Logf("Slot URL: %s", slotURL)

	// Define expected responses
	originalResponse := `{
  "message": "Hello from Azure App Service!",
  "version": "1.0.0"
}
`
	updatedResponse := `{
  "message": "Updated deployment!",
  "version": "2.0.0"
}
`

	httpClient := http.DefaultClient
	if session != nil {
		httpClient = session.ProxyClient
	}

	// Create service health prober with session-aware retry delay
	prober := newServiceHealthProber(httpClient, session)

	// Verify main app returns the original response after initial deployment
	t.Logf("Verifying main app returns original response\n")
	err = prober.probe(t, ctx, websiteURL, originalResponse)
	require.NoError(t, err, "main app should return original response after azd up")

	// Update the data.json file with new content
	t.Logf("Updating data.json with new content\n")
	dataJSONPath := filepath.Join(dir, "src", "data.json")
	err = os.WriteFile(dataJSONPath, []byte(updatedResponse), osutil.PermissionFile)
	require.NoError(t, err, "failed to update data.json")

	// Switch to deploying to the staging slot by replacing the env var value
	t.Logf("Running azd deploy with AZD_DEPLOY_API_SLOT_NAME=staging\n")
	for i, e := range cli.Env {
		if strings.HasPrefix(e, "AZD_DEPLOY_API_SLOT_NAME=") {
			cli.Env[i] = "AZD_DEPLOY_API_SLOT_NAME=staging"
			break
		}
	}
	_, err = cli.RunCommand(ctx, "deploy", "--cwd", dir)
	require.NoError(t, err)

	// Verify main app still returns original response (unchanged)
	t.Logf("Verifying main app still returns original response after slot deploy\n")
	err = prober.probe(t, ctx, websiteURL, originalResponse)
	require.NoError(t, err, "main app should still return original response after slot deploy")

	// Verify slot returns updated response
	t.Logf("Verifying slot returns updated response after slot deploy\n")
	err = prober.probe(t, ctx, slotURL, updatedResponse)
	require.NoError(t, err, "slot should return updated response after slot deploy")

	t.Logf("Done\n")
}

// serviceHealthProber probes service endpoints for expected responses with configurable retry delays.
type serviceHealthProber struct {
	client         *http.Client
	retryDelay     time.Duration
	requestTimeout time.Duration
}

// newServiceHealthProber creates a new service health prober.
// The retry delay is set based on the session's playback mode:
// - 1ms in playback mode for fast test execution
// - 10 seconds in live/record modes for actual service health checks
func newServiceHealthProber(
	client *http.Client,
	session *recording.Session,
) *serviceHealthProber {
	retryDelay := 10 * time.Second
	if session != nil && session.Playback {
		retryDelay = 1 * time.Millisecond
	}

	return &serviceHealthProber{
		client:         client,
		retryDelay:     retryDelay,
		requestTimeout: 30 * time.Second,
	}
}

// probe verifies that an endpoint returns the expected JSON response.
// It retries up to 120 times, with a 30-second limit per request (including body reads)
// and a 20-minute overall limit matching the live retry window.
func (p *serviceHealthProber) probe(t *testing.T, ctx context.Context, url string, expectedBody string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()

	err := retry.Do(ctx, retry.WithMaxRetries(120, retry.NewConstant(p.retryDelay)), func(ctx context.Context) error {
		t.Logf("Attempting to GET URL: %s", url)

		requestCtx, cancel := context.WithTimeout(ctx, p.requestTimeout)
		defer cancel()

		req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}

		/* #nosec G107 - Potential HTTP request made with variable url false positive */
		res, err := p.client.Do(req)
		if err != nil {
			return retry.RetryableError(err)
		}
		defer res.Body.Close()

		if res.StatusCode != http.StatusOK {
			return retry.RetryableError(
				fmt.Errorf("expected status 200 but got %d for request to %s", res.StatusCode, url),
			)
		}

		var buf bytes.Buffer
		_, err = buf.ReadFrom(res.Body)
		if err != nil {
			return retry.RetryableError(err)
		}

		bodyString := buf.String()
		if bodyString != expectedBody {
			return retry.RetryableError(
				fmt.Errorf("expected %q but got %q for request to %s", expectedBody, bodyString, url),
			)
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("probing %s for the expected response failed: %w", url, err)
	}

	return nil
}

func TestServiceHealthProber_RequestTimeout(t *testing.T) {
	t.Parallel()

	for _, stallBody := range []bool{false, true} {
		t.Run(fmt.Sprintf("stallBody=%t", stallBody), func(t *testing.T) {
			t.Parallel()
			var attempts atomic.Int32
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if attempts.Add(1) == 1 {
					if stallBody {
						w.WriteHeader(http.StatusOK)
						if err := http.NewResponseController(w).Flush(); err != nil {
							t.Error(err)
							return
						}
					}
					select {
					case <-r.Context().Done():
					case <-release:
					}
					return
				}
				_, err := w.Write([]byte(`{"ready":true}`))
				if err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(release) })

			// A client timeout also bounds a regression that stops propagating request contexts.
			client := server.Client()
			client.Timeout = 5 * time.Second
			prober := newServiceHealthProber(client, nil)
			prober.retryDelay = time.Millisecond
			prober.requestTimeout = 100 * time.Millisecond
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()

			err := prober.probe(t, ctx, server.URL, `{"ready":true}`)
			require.NoError(t, err)
			require.EqualValues(t, 2, attempts.Load(), "a stalled request should time out and retry")
		})
	}
}

func TestServiceHealthProber_Cancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	client := server.Client()
	client.Timeout = 5 * time.Second
	prober := newServiceHealthProber(client, nil)

	start := time.Now()
	err := prober.probe(t, ctx, server.URL, `{}`)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, server.URL)
	require.Less(t, time.Since(start), 2*time.Second, "cancellation should interrupt the in-flight request")
}

type stalledProbeTransport struct{}

func (stalledProbeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestServiceHealthProber_OverallTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prober := newServiceHealthProber(&http.Client{Transport: stalledProbeTransport{}}, nil)

		start := time.Now()
		err := prober.probe(t, t.Context(), "https://example.com", `{}`)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "https://example.com")
		require.Equal(t, 20*time.Minute, time.Since(start))
	})
}

// Test_CLI_Deploy_StorageStaticWebsite deploys static content to a storage account (host: storage). The first
// deploy enables static website hosting (the infra leaves it disabled), and the redeploy verifies changed content
// is served and stale blobs are removed.
func Test_CLI_Deploy_StorageStaticWebsite(t *testing.T) {
	t.Parallel()
	ctx, cancel := newTestContext(t)
	defer cancel()

	dir := tempDirWithDiagnostics(t)
	t.Logf("DIR: %s", dir)

	session := recording.Start(t)

	envName := randomOrStoredEnvName(session)
	t.Logf("AZURE_ENV_NAME: %s", envName)

	cli := azdcli.NewCLI(t, azdcli.WithSession(session))
	cli.WorkingDirectory = dir
	// The parent environment comes first so the values injected for the recording take precedence.
	cli.Env = append(os.Environ(), cli.Env...)
	cli.Env = append(cli.Env, "AZURE_LOCATION=eastus2")

	defer cleanupDeployments(ctx, t, cli, session, envName)
	defer cleanupRg(ctx, t, cli, session, "rg-"+envName)

	err := copySample(dir, "storage-staticwebsite")
	require.NoError(t, err, "failed expanding sample")

	_, err = cli.RunCommandWithStdIn(ctx, stdinForInit(envName), "init")
	require.NoError(t, err)

	_, err = cli.RunCommandWithStdIn(ctx, stdinForProvision(), "provision", "--cwd", dir)
	require.NoError(t, err)

	result, err := cli.RunCommand(ctx, "env", "get-values", "-o", "json", "--cwd", dir)
	require.NoError(t, err)

	var envValues map[string]any
	require.NoError(t, json.Unmarshal([]byte(result.Stdout), &envValues))

	if session != nil {
		subID, ok := envValues["AZURE_SUBSCRIPTION_ID"].(string)
		require.True(t, ok, "AZURE_SUBSCRIPTION_ID should be a string in env values")
		session.Variables[recording.SubscriptionIdKey] = subID
	}

	websiteURL, ok := envValues["WEBSITE_URL"].(string)
	require.True(t, ok, "WEBSITE_URL should be a string in env values")
	websiteURL = strings.TrimSuffix(websiteURL, "/")

	retryDelay := 15 * time.Second
	httpClient := http.DefaultClient
	if session != nil {
		httpClient = session.ProxyClient
		if session.Playback {
			retryDelay = time.Millisecond
		}
	}

	// The Storage Blob Data Contributor assignment created during provision can take a few minutes to propagate,
	// so data-plane uploads may be denied right after provisioning.
	deploy := func() {
		err := retry.Do(ctx, retry.WithMaxRetries(20, retry.NewConstant(retryDelay)), func(ctx context.Context) error {
			if _, err := cli.RunCommand(ctx, "deploy", "--cwd", dir); err != nil {
				return retry.RetryableError(err)
			}
			return nil
		})
		require.NoError(t, err)
	}

	getStatus := func(url string) (int, error) {
		/* #nosec G107 - Potential HTTP request made with variable url false positive */
		res, err := httpClient.Get(url)
		if err != nil {
			return 0, err
		}
		defer res.Body.Close()
		return res.StatusCode, nil
	}

	prober := newServiceHealthProber(httpClient, session)
	indexPath := filepath.Join(dir, "src", "index.html")

	// Write the page from the test instead of relying on the sample file, so git line-ending conversion (CRLF on
	// Windows checkouts) cannot change the content compared against the recording.
	v1 := "<!DOCTYPE html>\n<html><body><h1>azd storage static website v1</h1></body></html>\n"
	//nolint:gosec // G703: indexPath is inside the test temp dir
	require.NoError(t, os.WriteFile(indexPath, []byte(v1), osutil.PermissionFile))

	t.Log("Deploying static website (enables static website hosting)")
	deploy()

	require.NoError(t, prober.probe(t, ctx, websiteURL+"/", v1))
	require.NoError(t, prober.probe(t, ctx, websiteURL+"/old.txt", "removed on redeploy\n"))

	t.Log("Redeploying updated static website")
	v2 := strings.Replace(v1, "v1", "v2", 1)
	//nolint:gosec // G703: indexPath is inside the test temp dir
	require.NoError(t, os.WriteFile(indexPath, []byte(v2), osutil.PermissionFile))
	require.NoError(t, os.Remove(filepath.Join(dir, "src", "old.txt")))

	deploy()

	require.NoError(t, prober.probe(t, ctx, websiteURL+"/", v2))

	// Blobs no longer present in the content folder are removed, so the site serves the 404 document.
	err = retry.Do(ctx, retry.WithMaxRetries(20, retry.NewConstant(retryDelay)), func(ctx context.Context) error {
		status, err := getStatus(websiteURL + "/old.txt")
		if err != nil {
			return retry.RetryableError(err)
		}
		if status != http.StatusNotFound {
			return retry.RetryableError(fmt.Errorf("expected 404 for removed blob but got %d", status))
		}
		return nil
	})
	require.NoError(t, err)
}

// Test_CLI_Deploy_StoppedWebApp tests that deploying to a stopped Linux web app
// succeeds without hanging. This verifies the fix for https://github.com/Azure/azure-dev/issues/7708
// where azd deploy would poll indefinitely when the web app had 0 running instances.
func Test_CLI_Deploy_StoppedWebApp(t *testing.T) {
	t.Parallel()
	ctx, cancel := newTestContext(t)
	defer cancel()

	dir := tempDirWithDiagnostics(t)
	t.Logf("DIR: %s", dir)

	session := recording.Start(t)

	// This test requires live Azure resources and uses az CLI calls (webapp stop/show)
	// that bypass the recording proxy, so it cannot be replayed from recordings.
	if session != nil && session.Playback {
		t.Skip("Skipping test in playback mode. This test is live only.")
	}

	envName := randomOrStoredEnvName(session)
	t.Logf("AZURE_ENV_NAME: %s", envName)

	cli := azdcli.NewCLI(t, azdcli.WithSession(session))
	cli.WorkingDirectory = dir
	cli.Env = append(cli.Env, os.Environ()...)
	// Experiment (see issue #9235): use westus3 instead of eastus2 to avoid the recurring
	// App Service "No available instances to satisfy this request" capacity failures that East US 2
	// has been hitting on live nightly runs. This test is live-only, so there is no cassette to update.
	cli.Env = append(cli.Env, "AZURE_LOCATION=westus3")

	defer cleanupDeployments(ctx, t, cli, session, envName)

	t.Cleanup(func() {
		cleanupRg(context.Background(), t, cli, session, "rg-"+envName)
	})

	err := copySample(dir, "webapp-stopped")
	require.NoError(t, err, "failed expanding sample")

	_, err = cli.RunCommandWithStdIn(ctx, stdinForInit(envName), "init")
	require.NoError(t, err)

	// Provision the web app
	t.Logf("Running azd provision\n")
	_, err = cli.RunCommandWithStdIn(ctx, stdinForProvision(), "provision")
	require.NoError(t, err)

	// Get the web app name and resource group from environment
	result, err := cli.RunCommand(ctx, "env", "get-values", "-o", "json", "--cwd", dir)
	require.NoError(t, err)

	var envValues map[string]any
	err = json.Unmarshal([]byte(result.Stdout), &envValues)
	require.NoError(t, err)

	webAppName, ok := envValues["AZURE_WEB_APP_NAME"].(string)
	require.True(t, ok, "AZURE_WEB_APP_NAME should be in environment")
	resourceGroup, ok := envValues["AZURE_RESOURCE_GROUP"].(string)
	require.True(t, ok, "AZURE_RESOURCE_GROUP should be in environment")
	t.Logf("Web app: %s, Resource group: %s", webAppName, resourceGroup)

	// Stop the web app using az CLI
	t.Logf("Stopping web app %s\n", webAppName)
	//nolint:gosec // test-only: arguments come from test infrastructure, not user input
	cmd := exec.CommandContext(ctx, "az", "webapp", "stop",
		"--name", webAppName,
		"--resource-group", resourceGroup)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "az webapp stop failed: %s", string(out))

	// Verify app is stopped
	//nolint:gosec // test-only: arguments come from test infrastructure, not user input
	cmd = exec.CommandContext(ctx, "az", "webapp", "show",
		"--name", webAppName,
		"--resource-group", resourceGroup,
		"--query", "state", "-o", "tsv")
	stateOut, err := cmd.CombinedOutput()
	require.NoError(t, err, "az webapp show failed: %s", string(stateOut))
	state := strings.TrimSpace(string(stateOut))
	require.Equal(t, "Stopped", state, "web app should be in Stopped state")

	// Deploy to the stopped web app — this should succeed without hanging
	t.Logf("Running azd deploy to stopped web app\n")
	_, err = cli.RunCommand(ctx, "deploy")
	require.NoError(t, err, "azd deploy to a stopped web app should succeed")
}
