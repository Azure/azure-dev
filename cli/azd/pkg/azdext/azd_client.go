// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package azdext

import (
	"context"
	"net"
	"os"
	"strings"
	"sync"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	_ "google.golang.org/grpc/encoding/gzip" // registers gzip compressor for gRPC streams
	"google.golang.org/grpc/metadata"

	v1beta "github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta"
)

type AzdClientOption func(*AzdClient) error

// AddProviderBeta returns the beta-only add provider client.
func (c *AzdClient) AddProviderBeta() v1beta.AddProviderServiceClient {
	return v1beta.NewAddProviderServiceClient(c.connection)
}

// InfraGenerationBeta returns the beta-only infrastructure generation client.
func (c *AzdClient) InfraGenerationBeta() v1beta.InfraGenerationServiceClient {
	return v1beta.NewInfraGenerationServiceClient(c.connection)
}

// BetaServiceTarget returns the v1beta service target client.
//
// Deprecated: deployment preview is available through ServiceTarget in azd 1.37.0 or later.
func (c *AzdClient) BetaServiceTarget() v1beta.ServiceTargetServiceClient {
	return v1beta.NewServiceTargetServiceClient(c.connection)
}

// AzdClient is the client for the `azd` gRPC server.
type AzdClient struct {
	connection          *grpc.ClientConn
	clientsMu           sync.Mutex // guards the lazily created service clients below
	projectClient       ProjectServiceClient
	environmentClient   EnvironmentServiceClient
	userConfigClient    UserConfigServiceClient
	promptClient        PromptServiceClient
	deploymentClient    DeploymentServiceClient
	eventsClient        EventServiceClient
	betaEventsClient    v1beta.EventServiceClient
	commandResultClient v1beta.CommandResultServiceClient
	composeClient       v1beta.ComposeServiceClient
	workflowClient      WorkflowServiceClient
	extensionClient     ExtensionServiceClient
	serviceTargetClient ServiceTargetServiceClient
	containerClient     ContainerServiceClient
	accountClient       AccountServiceClient
	aiClient            AiModelServiceClient
	copilotClient       v1beta.CopilotServiceClient
	provisioningClient  ProvisioningServiceClient
	validationClient    ValidationServiceClient
}

// cachedClient returns the service client stored in cached, creating it on first use.
// Extensions call the accessors from several goroutines, so both the read and the write are locked.
func cachedClient[T comparable](c *AzdClient, cached *T, newClient func(grpc.ClientConnInterface) T) T {
	c.clientsMu.Lock()
	defer c.clientsMu.Unlock()

	var unset T
	if *cached == unset {
		*cached = newClient(c.connection)
	}

	return *cached
}

// WithAddress sets the address of the `azd` gRPC server.
func WithAddress(address string) AzdClientOption {
	return func(c *AzdClient) error {
		var opts []grpc.DialOption

		if isLocalhostAddress(address) {
			opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
		} else {
			// For non-localhost connections, require TLS to prevent man-in-the-middle attacks.
			opts = append(opts, grpc.WithTransportCredentials(credentials.NewTLS(nil)))
		}

		connection, err := grpc.NewClient(address, opts...)
		if err != nil {
			return err
		}

		c.connection = connection
		return nil
	}
}

// isLocalhostAddress checks if the given address refers to the local machine.
// It parses host:port format and checks against known localhost identifiers.
func isLocalhostAddress(address string) bool {
	host := address
	// Strip port if present
	if h, _, err := net.SplitHostPort(address); err == nil {
		host = h
	}

	host = strings.TrimSpace(strings.ToLower(host))

	switch host {
	case "localhost", "127.0.0.1", "::1", "[::1]":
		return true
	}

	// Check if it's a loopback IP
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// WithAccessToken sets the access token for the `azd` client into a new Go
// context. It also forwards the W3C trace context so telemetry the host
// records while serving the call joins the azd command's trace instead of
// starting an unrelated one.
func WithAccessToken(ctx context.Context, params ...string) context.Context {
	tokenValue := strings.Join(params, "")
	if tokenValue == "" {
		tokenValue = os.Getenv("AZD_ACCESS_TOKEN")
	}

	pairs := append([]string{"authorization", tokenValue}, traceContextPairs(ctx)...)

	return metadata.NewOutgoingContext(ctx, metadata.Pairs(pairs...))
}

// traceContextPairs returns W3C trace context metadata pairs. A span
// already on ctx wins; otherwise the TRACEPARENT/TRACESTATE variables
// azd sets on the extension process are used, which is the common
// case because extensions build their context from scratch. Values
// always round-trip through the propagator, so only well-formed trace
// context reaches gRPC metadata.
func traceContextPairs(ctx context.Context) []string {
	propagator := propagation.TraceContext{}

	// Extract rather than forward the environment values directly. A
	// malformed one is dropped here instead of reaching gRPC, which
	// rejects headers holding non-printable characters and would fail
	// every call on this client, not just telemetry.
	if !trace.SpanContextFromContext(ctx).IsValid() {
		ctx = propagator.Extract(ctx, propagation.MapCarrier{
			TraceparentKey: os.Getenv(TraceparentEnv),
			TracestateKey:  os.Getenv(TracestateEnv),
		})
	}

	carrier := propagation.MapCarrier{}
	propagator.Inject(ctx, carrier)

	parent := carrier.Get(TraceparentKey)
	if parent == "" {
		return nil
	}

	pairs := []string{TraceparentKey, parent}
	if state := carrier.Get(TracestateKey); state != "" {
		pairs = append(pairs, TracestateKey, state)
	}

	return pairs
}

// NewAzdClient creates a new `azd` client.
func NewAzdClient(opts ...AzdClientOption) (*AzdClient, error) {
	if opts == nil {
		opts = append(opts, WithAddress(os.Getenv("AZD_SERVER")))
	}

	client := &AzdClient{}

	for _, opt := range opts {
		if err := opt(client); err != nil {
			return nil, err
		}
	}

	return client, nil
}

// Close closes the connection to the `azd` server.
func (c *AzdClient) Close() {
	c.connection.Close()
}

// Project returns the project service client.
func (c *AzdClient) Project() ProjectServiceClient {
	return cachedClient(c, &c.projectClient, NewProjectServiceClient)
}

// ProjectBeta returns the preview project client, including read-only AddService
// capability discovery and typed completed-failure acknowledgments.
func (c *AzdClient) ProjectBeta() v1beta.ProjectServiceClient {
	return v1beta.NewProjectServiceClient(c.connection)
}

// Environment returns the environment service client.
func (c *AzdClient) Environment() EnvironmentServiceClient {
	return cachedClient(c, &c.environmentClient, NewEnvironmentServiceClient)
}

// UserConfig returns the user config service client.
func (c *AzdClient) UserConfig() UserConfigServiceClient {
	return cachedClient(c, &c.userConfigClient, NewUserConfigServiceClient)
}

// Prompt returns the prompt service client.
func (c *AzdClient) Prompt() PromptServiceClient {
	return cachedClient(c, &c.promptClient, NewPromptServiceClient)
}

// Deployment returns the deployment service client.
func (c *AzdClient) Deployment() DeploymentServiceClient {
	return cachedClient(c, &c.deploymentClient, NewDeploymentServiceClient)
}

// Events returns the event service client.
func (c *AzdClient) Events() EventServiceClient {
	return cachedClient(c, &c.eventsClient, NewEventServiceClient)
}

// EventsBeta returns the preview event service client.
func (c *AzdClient) EventsBeta() v1beta.EventServiceClient {
	return cachedClient(c, &c.betaEventsClient, v1beta.NewEventServiceClient)
}

// CommandResult returns the preview command result service client.
func (c *AzdClient) CommandResult() v1beta.CommandResultServiceClient {
	return cachedClient(c, &c.commandResultClient, v1beta.NewCommandResultServiceClient)
}

// Compose returns the preview compose service client.
func (c *AzdClient) Compose() v1beta.ComposeServiceClient {
	return cachedClient(c, &c.composeClient, v1beta.NewComposeServiceClient)
}

// Workflow returns the workflow service client.
func (c *AzdClient) Workflow() WorkflowServiceClient {
	return cachedClient(c, &c.workflowClient, NewWorkflowServiceClient)
}

// ServiceTarget returns the service target service client.
func (c *AzdClient) ServiceTarget() ServiceTargetServiceClient {
	return cachedClient(c, &c.serviceTargetClient, NewServiceTargetServiceClient)
}

// FrameworkService returns the framework service client.
func (c *AzdClient) FrameworkService() FrameworkServiceClient {
	// Create framework service client directly as it's not yet added to the client struct
	return NewFrameworkServiceClient(c.connection)
}

// Container returns the container service client.
func (c *AzdClient) Container() ContainerServiceClient {
	return cachedClient(c, &c.containerClient, NewContainerServiceClient)
}

// Extension returns the extension service client.
func (c *AzdClient) Extension() ExtensionServiceClient {
	return cachedClient(c, &c.extensionClient, NewExtensionServiceClient)
}

// Account returns the account service client.
func (c *AzdClient) Account() AccountServiceClient {
	return cachedClient(c, &c.accountClient, NewAccountServiceClient)
}

// AccountBeta returns the beta account service client.
//
// Deprecated: use Account, including GetCurrentPrincipal in azd 1.36.0 or later.
func (c *AzdClient) AccountBeta() v1beta.AccountServiceClient {
	return v1beta.NewAccountServiceClient(c.connection)
}

// Ai returns the AI model service client.
func (c *AzdClient) Ai() AiModelServiceClient {
	return cachedClient(c, &c.aiClient, NewAiModelServiceClient)
}

// Copilot returns the preview Copilot agent service client.
func (c *AzdClient) Copilot() v1beta.CopilotServiceClient {
	return cachedClient(c, &c.copilotClient, v1beta.NewCopilotServiceClient)
}

// Provisioning returns the provisioning service client.
func (c *AzdClient) Provisioning() ProvisioningServiceClient {
	return cachedClient(c, &c.provisioningClient, NewProvisioningServiceClient)
}

// Validation returns the validation service client.
func (c *AzdClient) Validation() ValidationServiceClient {
	return cachedClient(c, &c.validationClient, NewValidationServiceClient)
}

// Telemetry returns the telemetry service client used to report extension
// usage events using the stable v1 contract in azd 1.36.0 or later.
// Earlier SDKs returned a beta client; callers must migrate beta request types to v1.
//
// A fresh client is returned on each call rather than caching it on the
// AzdClient struct. Service target providers can deploy services concurrently,
// so an unsynchronized lazily-written cache field could race on first use. The
// generated client wrapper is cheap and shares the existing connection.
func (c *AzdClient) Telemetry() TelemetryServiceClient {
	return NewTelemetryServiceClient(c.connection)
}
