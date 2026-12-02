// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package grpcserver

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log"
	"maps"
	"slices"
	"sync"

	"github.com/azure/azure-dev/cli/azd/internal/mapper"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/config"
	"github.com/azure/azure-dev/cli/azd/pkg/environment"
	"github.com/azure/azure-dev/cli/azd/pkg/environment/azdcontext"
	"github.com/azure/azure-dev/cli/azd/pkg/ext"
	"github.com/azure/azure-dev/cli/azd/pkg/lazy"
	"github.com/azure/azure-dev/cli/azd/pkg/project"
	"github.com/azure/azure-dev/cli/azd/pkg/templates"
	"github.com/azure/azure-dev/cli/azd/pkg/tools/github"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

const maxAddServiceOperationIDBytes = 64

type projectService struct {
	azdext.UnimplementedProjectServiceServer

	lazyAzdContext      *lazy.Lazy[*azdcontext.AzdContext]
	lazyResourceManager *lazy.Lazy[project.ResourceManager]
	lazyEnv             *lazy.Lazy[*environment.Environment]
	importManager       *project.ImportManager
	lazyProjectConfig   *lazy.Lazy[*project.ProjectConfig]
	ghCli               *github.Cli
	configMutationMu    sync.Mutex
	// saveProject overrides the default named-service persistence.
	saveProject func(context.Context, *project.ProjectConfig, string) error
	mapService  func(*azdext.ServiceConfig) (*project.ServiceConfig, error)
}

// NewProjectService creates a new project service instance with lazy-loaded dependencies.
// The service provides gRPC methods for managing Azure Developer CLI projects, including
// project configuration, service management, and extension configuration through AdditionalProperties.
//
// Parameters:
//   - lazyAzdContext: Lazy-loaded Azure Developer CLI context for project directory operations
//   - lazyResourceManager: Lazy-loaded resource manager for resolving target resources
//   - lazyEnv: Lazy-loaded environment for accessing environment variables and subscription info
//   - lazyProjectConfig: Lazy-loaded project configuration for accessing project settings
//
// Returns an implementation of azdext.ProjectServiceServer.
func NewProjectService(
	lazyAzdContext *lazy.Lazy[*azdcontext.AzdContext],
	lazyResourceManager *lazy.Lazy[project.ResourceManager],
	lazyEnv *lazy.Lazy[*environment.Environment],
	lazyProjectConfig *lazy.Lazy[*project.ProjectConfig],
	importManager *project.ImportManager,
	ghCli *github.Cli,
) azdext.ProjectServiceServer {
	return &projectService{
		lazyAzdContext:      lazyAzdContext,
		lazyResourceManager: lazyResourceManager,
		lazyEnv:             lazyEnv,
		lazyProjectConfig:   lazyProjectConfig,
		importManager:       importManager,
		ghCli:               ghCli,
		mapService: func(source *azdext.ServiceConfig) (*project.ServiceConfig, error) {
			var service *project.ServiceConfig
			err := mapper.Convert(source, &service)
			return service, err
		},
	}
}

// reloadAndCacheProjectConfig reloads the project configuration from disk and updates the lazy cache.
// It preserves in-memory runtime state from the previous instance to maintain event handler continuity
// for both the project and all services.
//
// Runtime state must be preserved because it contains event handlers and registration state created by:
//   - azure.yaml hooks (prepackage, postdeploy, etc.)
//   - azd extensions that registered custom event handlers
//
// Without preserving this state, any event handlers registered before the reload would be lost,
// causing hooks and extension-registered handlers to stop working after configuration updates.
func (s *projectService) reloadAndCacheProjectConfig(ctx context.Context, projectPath string) error {
	// Get the current config to preserve runtime state.
	oldConfig, err := s.lazyProjectConfig.GetValue()
	if err != nil {
		// If we can't get old config, just reload without preserving runtime state.
		reloadedConfig, err := project.Load(ctx, projectPath)
		if err != nil {
			return err
		}
		s.lazyProjectConfig.SetValue(reloadedConfig)
		return nil
	}

	// Reload the config from disk
	reloadedConfig, err := project.Load(ctx, projectPath)
	if err != nil {
		return err
	}

	oldConfig.CopyRuntimeStateTo(reloadedConfig)

	// Update the lazy cache
	s.lazyProjectConfig.SetValue(reloadedConfig)
	return nil
}

// validateServiceExists checks if a service exists in the project configuration.
// Returns an error if the service doesn't exist.
func (s *projectService) validateServiceExists(ctx context.Context, serviceName string) error {
	projectConfig, err := s.lazyProjectConfig.GetValue()
	if err != nil {
		return err
	}

	if projectConfig.ServiceConfigs()[serviceName] == nil {
		return fmt.Errorf("service '%s' not found", serviceName)
	}

	return nil
}

func allLayerServiceConfigs(layers []any) iter.Seq2[string, config.Config] {
	return func(yield func(string, config.Config) bool) {
		for _, rawLayer := range layers {
			layer, ok := rawLayer.(map[string]any)
			if !ok {
				continue
			}
			services, ok := layer["services"].(map[string]any)
			if !ok {
				continue
			}
			for name, rawService := range services {
				service, ok := rawService.(map[string]any)
				if ok && !yield(name, config.NewConfig(service)) {
					return
				}
			}
		}
	}
}

func (s *projectService) serviceConfig(cfg config.Config, serviceName string) (config.Config, error) {
	projectConfig, err := s.lazyProjectConfig.GetValue()
	if err != nil {
		return nil, err
	}

	if projectConfig.Format() != project.ProjectFormatLayersV2 {
		services, ok := cfg.Raw()["services"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("services configuration not found")
		}
		service, ok := services[serviceName].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("service configuration for '%s' not found", serviceName)
		}
		return config.NewConfig(service), nil
	}

	layers, ok := cfg.Raw()["layers"].([]any)
	if !ok {
		return nil, fmt.Errorf("layers configuration not found")
	}

	// NOTE: this is temporary. We'll make these services layer-scoped later instead of flattening them into one map.
	for name, service := range allLayerServiceConfigs(layers) {
		if name == serviceName {
			return service, nil
		}
	}

	return nil, fmt.Errorf("service '%s' not found", serviceName)
}

// Get retrieves the complete project configuration including all services and metadata.
// This method resolves environment variables in configuration values using the environment
// for the current session and converts the internal project configuration to the protobuf
// format for gRPC communication.
//
// The returned project includes:
//   - Basic project metadata (name, resource group, path)
//   - Infrastructure configuration (provider, path, module)
//   - All configured services with their settings
//   - Template metadata if available
//
// Environment variable substitution is performed using the session environment's variables;
// when no environment is available, values expand to empty strings.
func (s *projectService) Get(ctx context.Context, req *azdext.EmptyRequest) (*azdext.GetProjectResponse, error) {
	projectConfig, err := s.lazyProjectConfig.GetValue()
	if err != nil {
		reason := azdext.ProjectErrorReasonReadFailed
		if errors.Is(err, azdcontext.ErrNoProject) {
			reason = azdext.ProjectErrorReasonNotFound
		}
		return nil, withProjectErrorReason(ctx, err, reason)
	}

	var project *azdext.ProjectConfig
	if err := mapper.WithResolver(s.envResolver()).Convert(projectConfig, &project); err != nil {
		return nil, withProjectErrorReason(
			ctx, fmt.Errorf("converting project config to proto: %w", err), azdext.ProjectErrorReasonReadFailed)
	}

	return &azdext.GetProjectResponse{
		Project: project,
	}, nil
}

func withProjectErrorReason(ctx context.Context, err error, reason string) error {
	if !slices.Contains(metadata.ValueFromIncomingContext(ctx, azdext.ProjectErrorInfoMetadataKey), "1") {
		return err
	}

	mapped := mapHostError(err)
	st := status.Convert(mapped)
	withDetails, detailErr := st.WithDetails(&errdetails.ErrorInfo{
		Domain: azdext.ProjectErrorDomain,
		Reason: reason,
	})
	if detailErr != nil {
		log.Printf("failed to attach project ErrorInfo to gRPC status: %v", detailErr)
		return mapped
	}
	return withDetails.Err()
}

// envResolver returns a resolver backed by the environment for the current session (honoring
// the -e/--environment flag, like the framework, service target and event services), falling
// back to empty values when no environment is available.
func (s *projectService) envResolver() mapper.Resolver {
	if s.lazyEnv != nil {
		env, err := s.lazyEnv.GetValue()
		if err != nil {
			log.Printf("project service: environment unavailable, expanding with empty values: %v", err)
		} else if env != nil {
			return env.Getenv
		}
	}

	return noEnvResolver
}

// AddService adds a new service to the project configuration and persists the changes.
// The service configuration is converted from the protobuf format to the internal representation
// and added to the project's services map. The updated project configuration is then saved to disk.
//
// Parameters:
//   - req.Service: The service configuration to add, including name, host, language, and other settings
//
// The service name from req.Service.Name is used as the key in the services map.
// If the services map doesn't exist, it will be initialized.
//
// This stable entry point does not provide completion acknowledgments. The v1beta
// entry point accepts a typed operation_id and reports completion through a typed
// AddServiceAcknowledgment status detail. Both entry points share addService below.
func (s *projectService) AddService(
	ctx context.Context, req *azdext.AddServiceRequest,
) (*azdext.EmptyResponse, error) {
	_, err := s.addService(ctx, req, "")
	if err != nil {
		return nil, err
	}

	return &azdext.EmptyResponse{}, nil
}

// addService performs the mutation shared by stable v1 and the v1beta typed
// AddServiceAcknowledgment contract. operationToken is the beta operation identifier,
// or empty for stable calls and beta callers that did not opt in.
//
// acknowledged reports whether the mutation lock was acquired and any synchronous save/restore
// work completed before the returned error -- the same point at which the documented
// acknowledgment contract promises a signal to an opted-in caller. Success, panics, cancellation,
// deadline expiration, and errors returned before the lock do not set acknowledged.
// Completion and cache restoration happen under the lock. The caller serializes the
// acknowledgment after this function returns and the lock has been released.
func (s *projectService) addService(
	ctx context.Context, req *azdext.AddServiceRequest, operationToken string,
) (acknowledged bool, resultErr error) {
	if req.Service == nil || req.Service.Name == "" {
		return false, status.Error(codes.InvalidArgument, "service name cannot be empty")
	}

	s.configMutationMu.Lock()
	defer s.configMutationMu.Unlock()

	if operationToken != "" {
		// Runs after synchronous work and cache restoration, but before releasing the mutation lock.
		// acknowledged stays false during a panic, which is not a confirmed completion.
		defer func() {
			code := status.Code(resultErr)
			if resultErr != nil &&
				!errors.Is(resultErr, context.Canceled) &&
				!errors.Is(resultErr, context.DeadlineExceeded) &&
				code != codes.Canceled && code != codes.DeadlineExceeded {
				acknowledged = true
			}
		}()
	}

	azdContext, err := s.lazyAzdContext.GetValue()
	if err != nil {
		return false, err
	}

	// Reload the project config from disk before mutating so we never clobber
	// properties (e.g. hooks, or any other top-level keys) that were written to
	// azure.yaml after the lazy cache was first resolved. Other mutating handlers
	// (SetConfig*, SetServiceConfig*, UnsetConfig*) reload for the same reason.
	if err := s.reloadAndCacheProjectConfig(ctx, azdContext.ProjectPath()); err != nil {
		return false, err
	}

	projectConfig, err := s.lazyProjectConfig.GetValue()
	if err != nil {
		return false, err
	}
	if projectConfig.Format() == project.ProjectFormatLayersV2 {
		return false, status.Error(codes.Unimplemented, "adding services to layered projects is not supported")
	}

	serviceConfig, err := s.mapService(req.Service)
	if err != nil {
		return false, fmt.Errorf("failed converting service configuration, %w", err)
	}

	if projectConfig.Services == nil {
		projectConfig.Services = map[string]*project.ServiceConfig{}
	}

	// Check if service already exists to preserve EventDispatcher
	if existingService, exists := projectConfig.Services[req.Service.Name]; exists &&
		existingService.EventDispatcher != nil {
		serviceConfig.EventDispatcher = existingService.EventDispatcher
	} else {
		// Initialize EventDispatcher for new service
		serviceConfig.EventDispatcher = ext.NewEventDispatcher[project.ServiceLifecycleEventArgs]()
	}

	// Incoming env values are expanded literals. For values the caller did not change,
	// keep the original ${VAR} templates from azure.yaml so a read-modify-write round
	// trip does not bake expanded values into the persisted file.
	if existingService, exists := projectConfig.Services[req.Service.Name]; exists {
		preserveUnchangedEnvTemplates(existingService, serviceConfig, s.envResolver())
	}

	// Set the Project reference and Name (required fields not set by mapper)
	serviceConfig.Project = projectConfig
	serviceConfig.Name = req.Service.Name

	previous, existed := projectConfig.Services[req.Service.Name]
	projectConfig.Services[req.Service.Name] = serviceConfig
	save := s.saveProject
	if save == nil {
		save = func(ctx context.Context, cfg *project.ProjectConfig, path string) error {
			return project.SaveService(ctx, cfg, req.Service.Name, path)
		}
	}
	if err := save(ctx, projectConfig, azdContext.ProjectPath()); err != nil {
		if existed {
			projectConfig.Services[req.Service.Name] = previous
		} else {
			delete(projectConfig.Services, req.Service.Name)
		}
		return false, err
	}

	return false, nil
}

// preserveUnchangedEnvTemplates restores the original env value templates from existing for
// every incoming env entry whose expanded value is unchanged, so unmodified entries keep
// their ${VAR} references when the service config is persisted back to azure.yaml.
func preserveUnchangedEnvTemplates(existing, incoming *project.ServiceConfig, resolver mapper.Resolver) {
	for key, incomingValue := range incoming.Environment {
		existingValue, has := existing.Environment[key]
		if !has {
			continue
		}

		existingExpanded, err := existingValue.Envsubst(resolver)
		if err != nil {
			continue
		}

		incomingExpanded, err := incomingValue.Envsubst(resolver)
		if err != nil {
			continue
		}

		if existingExpanded == incomingExpanded {
			incoming.Environment[key] = existingValue
		}
	}
}

// GetConfigSection retrieves a configuration section from the project configuration.
// This method provides access to both core struct fields (e.g., "infra", "services")
// and extension-specific configuration data stored in AdditionalProperties using
// dot-notation paths (e.g., "extension.database.connection", "infra").
//
// Parameters:
//   - req.Path: Dot-notation path to the configuration section (e.g., "custom.settings", "infra")
//
// Returns:
//   - Section: The configuration section as a protobuf Struct if found
//   - Found: Boolean indicating whether the section exists
//
// Examples:
//   - "infra" - retrieves the infrastructure configuration section
//   - "custom.database" - retrieves custom extension configuration
func (s *projectService) GetConfigSection(
	ctx context.Context, req *azdext.GetProjectConfigSectionRequest,
) (*azdext.GetProjectConfigSectionResponse, error) {
	azdContext, err := s.lazyAzdContext.GetValue()
	if err != nil {
		return nil, err
	}

	// Load entire project config as a map (includes core fields and AdditionalProperties)
	cfg, err := project.LoadConfig(ctx, azdContext.ProjectPath())
	if err != nil {
		return nil, err
	}

	section, found := cfg.GetMap(req.Path)

	if !found {
		return &azdext.GetProjectConfigSectionResponse{
			Found: false,
		}, nil
	}

	// Convert section to protobuf Struct
	protoStruct, err := structpb.NewStruct(section)
	if err != nil {
		return nil, fmt.Errorf("failed to convert section to protobuf struct: %w", err)
	}

	return &azdext.GetProjectConfigSectionResponse{
		Section: protoStruct,
		Found:   true,
	}, nil
}

// GetConfigValue retrieves a specific configuration value from the project configuration.
// This method provides access to both core struct fields (e.g., "name", "infra.provider")
// and extension-specific configuration values stored in AdditionalProperties using
// dot-notation paths (e.g., "extension.database.port", "infra.path").
//
// Parameters:
//   - req.Path: Dot-notation path to the configuration value (e.g., "custom.settings.timeout", "infra.provider")
//
// Returns:
//   - Value: The configuration value as a protobuf Value if found
//   - Found: Boolean indicating whether the value exists
//
// Supports all JSON types: strings, numbers, booleans, objects, and arrays.
// Examples:
//   - "name" - retrieves the project name
//   - "infra.provider" - retrieves the infrastructure provider
//   - "custom.timeout" - retrieves custom extension configuration
func (s *projectService) GetConfigValue(
	ctx context.Context,
	req *azdext.GetProjectConfigValueRequest,
) (*azdext.GetProjectConfigValueResponse, error) {
	if req.Path == "" {
		return nil, status.Error(codes.InvalidArgument, "path cannot be empty")
	}

	azdContext, err := s.lazyAzdContext.GetValue()
	if err != nil {
		return nil, err
	}

	// Load entire project config as a map (includes core fields and AdditionalProperties)
	cfg, err := project.LoadConfig(ctx, azdContext.ProjectPath())
	if err != nil {
		return nil, err
	}

	value, ok := cfg.Get(req.Path)

	if !ok {
		return &azdext.GetProjectConfigValueResponse{
			Found: false,
		}, nil
	}

	// Convert value to protobuf Value
	protoValue, err := structpb.NewValue(value)
	if err != nil {
		return nil, fmt.Errorf("failed to convert value to protobuf value: %w", err)
	}

	return &azdext.GetProjectConfigValueResponse{
		Value: protoValue,
		Found: true,
	}, nil
}

// SetConfigSection sets or updates a configuration section in the project configuration.
// This method allows extensions to store complex configuration data as nested objects
// (both core fields and AdditionalProperties) using dot-notation paths.
// The changes are immediately persisted to the project file.
//
// Parameters:
//   - req.Path: Dot-notation path where to store the section (e.g., "custom.database", "infra.module")
//   - req.Section: The configuration section as a protobuf Struct containing the data
//
// If the path doesn't exist, it will be created. Existing data at the path will be replaced.
func (s *projectService) SetConfigSection(
	ctx context.Context,
	req *azdext.SetProjectConfigSectionRequest,
) (*azdext.EmptyResponse, error) {
	if req.Path == "" {
		return nil, status.Error(codes.InvalidArgument, "path cannot be empty")
	}

	s.configMutationMu.Lock()
	defer s.configMutationMu.Unlock()

	azdContext, err := s.lazyAzdContext.GetValue()
	if err != nil {
		return nil, err
	}

	// Load entire project config as a map
	cfg, err := project.LoadConfig(ctx, azdContext.ProjectPath())
	if err != nil {
		return nil, err
	}

	// Convert protobuf Struct to map
	sectionMap := req.Section.AsMap()
	if err := cfg.Set(req.Path, sectionMap); err != nil {
		return nil, fmt.Errorf("failed to set config section: %w", err)
	}

	// Save the updated configuration (validates structure)
	if err := project.SaveConfig(ctx, cfg, azdContext.ProjectPath()); err != nil {
		return nil, err
	}

	// Reload and update the lazy cache, preserving the EventDispatcher
	if err := s.reloadAndCacheProjectConfig(ctx, azdContext.ProjectPath()); err != nil {
		return nil, err
	}

	return &azdext.EmptyResponse{}, nil
}

// SetConfigValue sets or updates a specific configuration value in the project configuration.
// This method allows extensions to store individual configuration values (both core fields and
// AdditionalProperties) using dot-notation paths. The changes are immediately persisted to the project file.
//
// Parameters:
//   - req.Path: Dot-notation path where to store the value (e.g., "custom.settings.timeout", "name", "infra.provider")
//   - req.Value: The configuration value as a protobuf Value (string, number, boolean, etc.)
//
// If the path doesn't exist, intermediate objects will be created automatically.
// Existing data at the path will be replaced.
func (s *projectService) SetConfigValue(
	ctx context.Context,
	req *azdext.SetProjectConfigValueRequest,
) (*azdext.EmptyResponse, error) {
	if req.Path == "" {
		return nil, status.Error(codes.InvalidArgument, "path cannot be empty")
	}

	s.configMutationMu.Lock()
	defer s.configMutationMu.Unlock()

	azdContext, err := s.lazyAzdContext.GetValue()
	if err != nil {
		return nil, err
	}

	// Load entire project config as a map
	cfg, err := project.LoadConfig(ctx, azdContext.ProjectPath())
	if err != nil {
		return nil, err
	}

	// Convert protobuf Value to interface{}
	value := req.Value.AsInterface()
	if err := cfg.Set(req.Path, value); err != nil {
		return nil, fmt.Errorf("failed to set config value: %w", err)
	}

	// Save the updated configuration (validates structure)
	if err := project.SaveConfig(ctx, cfg, azdContext.ProjectPath()); err != nil {
		return nil, err
	}

	// Reload and update the lazy cache, preserving the EventDispatcher
	if err := s.reloadAndCacheProjectConfig(ctx, azdContext.ProjectPath()); err != nil {
		return nil, err
	}

	return &azdext.EmptyResponse{}, nil
}

// UnsetConfig removes a configuration value or section from the project configuration.
// This method allows extensions to clean up configuration data (both core fields and AdditionalProperties)
// using dot-notation paths. The changes are immediately persisted to the project file.
//
// Parameters:
//   - req.Path: Dot-notation path to the configuration to remove (e.g., "custom.settings.timeout", "infra.module")
//
// If the path points to a value, only that value is removed.
// If the path points to a section, the entire section and all its contents are removed.
// If the path doesn't exist, the operation succeeds without error.
func (s *projectService) UnsetConfig(
	ctx context.Context,
	req *azdext.UnsetProjectConfigRequest,
) (*azdext.EmptyResponse, error) {
	if req.Path == "" {
		return nil, status.Error(codes.InvalidArgument, "path cannot be empty")
	}

	s.configMutationMu.Lock()
	defer s.configMutationMu.Unlock()

	azdContext, err := s.lazyAzdContext.GetValue()
	if err != nil {
		return nil, err
	}

	// Load entire project config as a map
	cfg, err := project.LoadConfig(ctx, azdContext.ProjectPath())
	if err != nil {
		return nil, err
	}

	if err := cfg.Unset(req.Path); err != nil {
		return nil, fmt.Errorf("failed to unset config: %w", err)
	}

	// Save the updated configuration (validates structure)
	if err := project.SaveConfig(ctx, cfg, azdContext.ProjectPath()); err != nil {
		return nil, err
	}

	// Reload and update the lazy cache, preserving the EventDispatcher
	if err := s.reloadAndCacheProjectConfig(ctx, azdContext.ProjectPath()); err != nil {
		return nil, err
	}

	return &azdext.EmptyResponse{}, nil
}

// GetServiceConfigSection retrieves a configuration section from a specific service's configuration.
// This method provides access to service-specific configuration data (both core fields like "host", "project"
// and AdditionalProperties) using dot-notation paths.
//
// Parameters:
//   - req.ServiceName: Name of the service to retrieve configuration from
//   - req.Path: Dot-notation path to the configuration section (e.g., "custom.database", or empty for entire service config)
//
// Returns:
//   - Section: The configuration section as a protobuf Struct if found
//   - Found: Boolean indicating whether the section exists
//
// Returns an error if the specified service doesn't exist in the project.
func (s *projectService) GetServiceConfigSection(
	ctx context.Context,
	req *azdext.GetServiceConfigSectionRequest,
) (*azdext.GetServiceConfigSectionResponse, error) {
	if req.ServiceName == "" {
		return nil, status.Error(codes.InvalidArgument, "service name cannot be empty")
	}

	azdContext, err := s.lazyAzdContext.GetValue()
	if err != nil {
		return nil, err
	}

	// Validate service exists
	if err := s.validateServiceExists(ctx, req.ServiceName); err != nil {
		return nil, err
	}

	// Load entire project config as a map
	cfg, err := project.LoadConfig(ctx, azdContext.ProjectPath())
	if err != nil {
		return nil, err
	}

	serviceConfig, err := s.serviceConfig(cfg, req.ServiceName)
	if err != nil {
		return nil, err
	}

	section, found := serviceConfig.GetMap(req.Path)
	if req.Path == "" {
		section, found = serviceConfig.Raw(), true
	}

	if !found {
		return &azdext.GetServiceConfigSectionResponse{
			Found: false,
		}, nil
	}

	// Convert section to protobuf Struct
	protoStruct, err := structpb.NewStruct(section)
	if err != nil {
		return nil, fmt.Errorf("failed to convert section to protobuf struct: %w", err)
	}

	return &azdext.GetServiceConfigSectionResponse{
		Section: protoStruct,
		Found:   true,
	}, nil
}

// GetServiceConfigValue retrieves a specific configuration value from a service's configuration.
// This method provides access to individual service-specific configuration values (both core fields
// like "host", "project" and AdditionalProperties) using dot-notation paths.
//
// Parameters:
//   - req.ServiceName: Name of the service to retrieve configuration from
//   - req.Path: Dot-notation path to the configuration value (e.g., "custom.database.port", "host", "project")
//
// Returns:
//   - Value: The configuration value as a protobuf Value if found
//   - Found: Boolean indicating whether the value exists
//
// Supports all JSON types: strings, numbers, booleans, objects, and arrays.
// Returns an error if the specified service doesn't exist in the project.
func (s *projectService) GetServiceConfigValue(
	ctx context.Context,
	req *azdext.GetServiceConfigValueRequest,
) (*azdext.GetServiceConfigValueResponse, error) {
	if req.ServiceName == "" {
		return nil, status.Error(codes.InvalidArgument, "service name cannot be empty")
	}
	if req.Path == "" {
		return nil, status.Error(codes.InvalidArgument, "path cannot be empty")
	}

	azdContext, err := s.lazyAzdContext.GetValue()
	if err != nil {
		return nil, err
	}

	// Validate service exists
	if err := s.validateServiceExists(ctx, req.ServiceName); err != nil {
		return nil, err
	}

	// Load entire project config as a map
	cfg, err := project.LoadConfig(ctx, azdContext.ProjectPath())
	if err != nil {
		return nil, err
	}

	serviceConfig, err := s.serviceConfig(cfg, req.ServiceName)
	if err != nil {
		return nil, err
	}

	value, ok := serviceConfig.Get(req.Path)

	if !ok {
		return &azdext.GetServiceConfigValueResponse{
			Found: false,
		}, nil
	}

	// Convert value to protobuf Value
	protoValue, err := structpb.NewValue(value)
	if err != nil {
		return nil, fmt.Errorf("failed to convert value to protobuf value: %w", err)
	}

	return &azdext.GetServiceConfigValueResponse{
		Value: protoValue,
		Found: true,
	}, nil
}

// SetServiceConfigSection sets or updates a configuration section in a service's configuration.
// This method allows extensions to store complex service-specific configuration data (both core fields
// and AdditionalProperties) as nested objects. The changes are immediately persisted to the project file.
//
// Parameters:
//   - req.ServiceName: Name of the service to update configuration for
//   - req.Path: Dot-notation path where to store the section
//   - req.Section: The configuration section as a protobuf Struct containing the data
//
// Returns an error if the specified service doesn't exist in the project.
// If the path doesn't exist, it will be created. Existing data at the path will be replaced.
func (s *projectService) SetServiceConfigSection(
	ctx context.Context,
	req *azdext.SetServiceConfigSectionRequest,
) (*azdext.EmptyResponse, error) {
	if req.ServiceName == "" {
		return nil, status.Error(codes.InvalidArgument, "service name cannot be empty")
	}

	s.configMutationMu.Lock()
	defer s.configMutationMu.Unlock()

	azdContext, err := s.lazyAzdContext.GetValue()
	if err != nil {
		return nil, err
	}

	// Validate service exists
	if err := s.validateServiceExists(ctx, req.ServiceName); err != nil {
		return nil, err
	}

	// Load the full config as a map
	cfg, err := project.LoadConfig(ctx, azdContext.ProjectPath())
	if err != nil {
		return nil, err
	}

	serviceConfig, err := s.serviceConfig(cfg, req.ServiceName)
	if err != nil {
		return nil, err
	}

	// Convert protobuf Struct to map
	sectionMap := req.Section.AsMap()
	if req.Path == "" {
		clear(serviceConfig.Raw())
		maps.Copy(serviceConfig.Raw(), sectionMap)
	} else if err := serviceConfig.Set(req.Path, sectionMap); err != nil {
		return nil, fmt.Errorf("failed to set service config section: %w", err)
	}

	// Save the updated configuration (validates structure)
	if err := project.SaveConfig(ctx, cfg, azdContext.ProjectPath()); err != nil {
		return nil, err
	}

	// Reload and update the lazy cache, preserving the EventDispatcher
	if err := s.reloadAndCacheProjectConfig(ctx, azdContext.ProjectPath()); err != nil {
		return nil, err
	}

	return &azdext.EmptyResponse{}, nil
}

// SetServiceConfigValue sets or updates a specific configuration value in a service's configuration.
// This method allows extensions to store individual service-specific configuration values (both core
// fields like "host", "project" and AdditionalProperties). The changes are immediately persisted to the project file.
//
// Parameters:
//   - req.ServiceName: Name of the service to update configuration for
//   - req.Path: Dot-notation path where to store the value (e.g., "custom.database.port", "host", "project")
//   - req.Value: The configuration value as a protobuf Value (string, number, boolean, etc.)
//
// Returns an error if the specified service doesn't exist in the project.
// If the path doesn't exist, intermediate objects will be created automatically.
// Existing data at the path will be replaced.
func (s *projectService) SetServiceConfigValue(
	ctx context.Context,
	req *azdext.SetServiceConfigValueRequest,
) (*azdext.EmptyResponse, error) {
	if req.ServiceName == "" {
		return nil, status.Error(codes.InvalidArgument, "service name cannot be empty")
	}
	if req.Path == "" {
		return nil, status.Error(codes.InvalidArgument, "path cannot be empty")
	}

	s.configMutationMu.Lock()
	defer s.configMutationMu.Unlock()

	azdContext, err := s.lazyAzdContext.GetValue()
	if err != nil {
		return nil, err
	}

	// Validate service exists
	if err := s.validateServiceExists(ctx, req.ServiceName); err != nil {
		return nil, err
	}

	// Load the full config as a map
	cfg, err := project.LoadConfig(ctx, azdContext.ProjectPath())
	if err != nil {
		return nil, err
	}

	serviceConfig, err := s.serviceConfig(cfg, req.ServiceName)
	if err != nil {
		return nil, err
	}

	// Convert protobuf Value to interface{}
	value := req.Value.AsInterface()
	if err := serviceConfig.Set(req.Path, value); err != nil {
		return nil, fmt.Errorf("failed to set service config value: %w", err)
	}

	// Save the updated configuration (validates structure)
	if err := project.SaveConfig(ctx, cfg, azdContext.ProjectPath()); err != nil {
		return nil, err
	}

	// Reload and update the lazy cache, preserving the EventDispatcher
	if err := s.reloadAndCacheProjectConfig(ctx, azdContext.ProjectPath()); err != nil {
		return nil, err
	}

	return &azdext.EmptyResponse{}, nil
}

// UnsetServiceConfig removes a configuration value or section from a service's configuration.
// This method allows extensions to clean up service-specific configuration data (both core fields
// and AdditionalProperties). The changes are immediately persisted to the project file.
//
// Parameters:
//   - req.ServiceName: Name of the service to remove configuration from
//   - req.Path: Dot-notation path to the configuration to remove (e.g., "custom.database.port", "module")
//
// Returns an error if the specified service doesn't exist in the project.
// If the path points to a value, only that value is removed.
// If the path points to a section, the entire section and all its contents are removed.
// If the path doesn't exist, the operation succeeds without error.
func (s *projectService) UnsetServiceConfig(
	ctx context.Context,
	req *azdext.UnsetServiceConfigRequest,
) (*azdext.EmptyResponse, error) {
	if req.ServiceName == "" {
		return nil, status.Error(codes.InvalidArgument, "service name cannot be empty")
	}
	if req.Path == "" {
		return nil, status.Error(codes.InvalidArgument, "path cannot be empty")
	}

	s.configMutationMu.Lock()
	defer s.configMutationMu.Unlock()

	azdContext, err := s.lazyAzdContext.GetValue()
	if err != nil {
		return nil, err
	}

	// Validate service exists
	if err := s.validateServiceExists(ctx, req.ServiceName); err != nil {
		return nil, err
	}

	// Load the full config as a map
	cfg, err := project.LoadConfig(ctx, azdContext.ProjectPath())
	if err != nil {
		return nil, err
	}

	serviceConfig, err := s.serviceConfig(cfg, req.ServiceName)
	if err != nil {
		return nil, err
	}

	if err := serviceConfig.Unset(req.Path); err != nil {
		return nil, fmt.Errorf("failed to unset service config: %w", err)
	}

	// Save the updated configuration (validates structure)
	if err := project.SaveConfig(ctx, cfg, azdContext.ProjectPath()); err != nil {
		return nil, err
	}

	// Reload and update the lazy cache, preserving the EventDispatcher
	if err := s.reloadAndCacheProjectConfig(ctx, azdContext.ProjectPath()); err != nil {
		return nil, err
	}

	return &azdext.EmptyResponse{}, nil
}

// GetResolvedServices returns the resolved list of services after processing any importers (e.g., Aspire projects).
// This includes services generated by importers like Aspire AppHost projects.
func (s *projectService) GetResolvedServices(
	ctx context.Context,
	req *azdext.EmptyRequest,
) (*azdext.GetResolvedServicesResponse, error) {
	azdContext, err := s.lazyAzdContext.GetValue()
	if err != nil {
		return nil, err
	}

	projectConfig, err := project.Load(ctx, azdContext.ProjectPath())
	if err != nil {
		return nil, err
	}

	envKeyMapper := s.envResolver()

	// Get resolved services using ImportManager
	servicesStable, err := s.importManager.ServiceStable(ctx, projectConfig)
	if err != nil {
		return nil, fmt.Errorf("resolving services: %w", err)
	}

	// Convert to proto format
	protoServices := make(map[string]*azdext.ServiceConfig)
	for _, service := range servicesStable {
		var protoService *azdext.ServiceConfig

		// Use mapper with environment variable resolver
		if err := mapper.WithResolver(envKeyMapper).Convert(service, &protoService); err != nil {
			return nil, fmt.Errorf("converting service config to proto: %w", err)
		}

		protoServices[service.Name] = protoService
	}

	return &azdext.GetResolvedServicesResponse{
		Services: protoServices,
	}, nil
}

func (
	s *projectService,
) ParseGitHubUrl(
	ctx context.Context,
	req *azdext.ParseGitHubUrlRequest,
) (*azdext.ParseGitHubUrlResponse, error) {
	urlInfo, err := templates.ParseGitHubUrl(ctx, req.Url, s.ghCli)
	if err != nil {
		return nil, fmt.Errorf("failed to parse GitHub URL: %w", err)
	}

	return &azdext.ParseGitHubUrlResponse{
		Hostname: urlInfo.Hostname,
		RepoSlug: urlInfo.RepoSlug,
		Branch:   urlInfo.Branch,
		FilePath: urlInfo.FilePath,
	}, nil
}

// GetServiceTargetResource resolves the target Azure resource for a service.
// This uses azd's standard resource discovery logic which:
// - Looks up resources by azd-service-name tag
// - Falls back to explicit resourceName from configuration
// - Resolves the resource group name from configuration or environment
//
// The returned TargetResource includes subscription, resource group, resource name, and resource type.
func (s *projectService) GetServiceTargetResource(
	ctx context.Context,
	req *azdext.GetServiceTargetResourceRequest,
) (*azdext.GetServiceTargetResourceResponse, error) {
	if req.ServiceName == "" {
		return nil, status.Error(codes.InvalidArgument, "service_name is required")
	}

	// Get the project configuration
	projectConfig, err := s.lazyProjectConfig.GetValue()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get project config: %v", err)
	}

	// Validate the service exists
	serviceConfig, exists := projectConfig.ServiceConfigs()[req.ServiceName]
	if !exists {
		return nil, status.Errorf(codes.NotFound, "service '%s' not found in project", req.ServiceName)
	}

	// Get the environment to read subscription ID
	env, err := s.lazyEnv.GetValue()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get environment: %v", err)
	}

	subscriptionId := env.GetSubscriptionId()
	if subscriptionId == "" {
		return nil, status.Error(codes.FailedPrecondition, "AZURE_SUBSCRIPTION_ID not set in environment")
	}

	// Get the resource manager
	resourceManager, err := s.lazyResourceManager.GetValue()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get resource manager: %v", err)
	}

	// Resolve the target resource using azd's standard logic
	targetResource, err := resourceManager.GetTargetResource(ctx, subscriptionId, serviceConfig)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to resolve target resource: %v", err)
	}

	return &azdext.GetServiceTargetResourceResponse{
		TargetResource: &azdext.TargetResource{
			SubscriptionId:    targetResource.SubscriptionId(),
			ResourceGroupName: targetResource.ResourceGroupName(),
			ResourceName:      targetResource.ResourceName(),
			ResourceType:      targetResource.ResourceType(),
			Metadata:          targetResource.Metadata(),
		},
	}, nil
}
