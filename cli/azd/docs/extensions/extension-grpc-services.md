# Extension gRPC Services Reference

[Extension documentation](extension-framework.md) | [Architecture overview](../../../../docs/architecture/extension-framework.md)

## gRPC Services

The following are a list of available gRPC services for extension developer to integrate with `azd` core.

Service-level `env` entries from `azure.yaml` are expanded by `azd` against the environment for
the current session and forwarded to extensions as `ServiceConfig.environment`. The forwarded
values are the expanded results, not the raw `${VAR}` templates. When a service config is written
back through `ProjectService.AddService`, entries whose values are unchanged keep their original
`${VAR}` references in `azure.yaml`, while new or changed values are persisted as literals (any
`$` or `\` in a stored literal is escaped in `azure.yaml` so the value round-trips unchanged).

Because `ServiceConfig.environment` carries expanded values, `AddService` cannot author `${VAR}`
references: a new service or a new env key is always persisted as a literal. To create or edit
raw `${VAR}` templates in `azure.yaml`, use the service config RPCs instead â€”
`GetServiceConfigSection`/`SetServiceConfigSection` (or the `Value` variants) with the `env`
path â€” which read and write the raw document exactly as written. Two caveats when using them:
values written through the config RPCs are treated as templates, so escape `$` as `$$` when a
literal dollar is intended; and when editing templates, read them through the config RPCs too â€”
writing values taken from `ServiceConfig.environment` back through a config RPC would persist
the expanded results in place of the original `${VAR}` references.

### Table of Contents

- [Project Service](#project-service)
- [Environment Service](#environment-service)
- [User Config Service](#user-config-service)
- [Deployment Service](#deployment-service)
- [Account Service](#account-service)
- [Prompt Service](#prompt-service)
- [AI Model Service](#ai-model-service)
- [Event Service](#event-service)
- [Container Service](#container-service)
- [Framework Service](#framework-service)
- [Service Target Service](#service-target-service)
- [Compose Service](#compose-service)
- [Workflow Service](#workflow-service)
- [Copilot Service](#copilot-service)

---

### Project Service

This service manages project configuration retrieval and related operations, including project and service-level configuration management.

> See [project.proto](../../grpc/proto/azd/extensions/v1/project.proto) for more details.

#### Get

Gets the current project configuration.

- **Request:** _EmptyRequest_ (no fields)
- **Response:** _GetProjectResponse_
  - Contains **ProjectConfig**:
    - `name` (string)
    - `resource_group_name` (string)
    - `path` (string)
    - `metadata`: `{ template: string }`
    - `services`: map of _ServiceConfig_
    - `infra`: _InfraOptions_

#### AddService

Adds a new service to the project.

- **Request:** _AddServiceRequest_
  - Contains:
    - `service`: _ServiceConfig_
- **Response:** _EmptyResponse_

#### GetConfigSection

Retrieves a project configuration section by path from AdditionalProperties.

- **Request:** _GetProjectConfigSectionRequest_
  - `path` (string): Dot-notation path to the config section
- **Response:** _GetProjectConfigSectionResponse_
  - Contains:
    - `section` (google.protobuf.Struct): The configuration section
    - `found` (bool): Whether the section exists

#### SetConfigSection

Sets a project configuration section at the specified path in AdditionalProperties.

- **Request:** _SetProjectConfigSectionRequest_
  - `path` (string): Dot-notation path to the config section
  - `section` (google.protobuf.Struct): The configuration section to set
- **Response:** _EmptyResponse_

#### GetConfigValue

Retrieves a single project configuration value by path from AdditionalProperties.

- **Request:** _GetProjectConfigValueRequest_
  - `path` (string): Dot-notation path to the config value
- **Response:** _GetProjectConfigValueResponse_
  - Contains:
    - `value` (google.protobuf.Value): The configuration value
    - `found` (bool): Whether the value exists

#### SetConfigValue

Sets a single project configuration value at the specified path in AdditionalProperties.

- **Request:** _SetProjectConfigValueRequest_
  - `path` (string): Dot-notation path to the config value
  - `value` (google.protobuf.Value): The configuration value to set
- **Response:** _EmptyResponse_

#### UnsetConfig

Removes a project configuration value or section at the specified path from AdditionalProperties.

- **Request:** _UnsetProjectConfigRequest_
  - `path` (string): Dot-notation path to the config to remove
- **Response:** _EmptyResponse_

#### GetServiceConfigSection

Retrieves a service configuration section by path from service AdditionalProperties.

- **Request:** _GetServiceConfigSectionRequest_
  - `service_name` (string): Name of the service
  - `path` (string): Dot-notation path to the config section
- **Response:** _GetServiceConfigSectionResponse_
  - Contains:
    - `section` (google.protobuf.Struct): The configuration section
    - `found` (bool): Whether the section exists

#### SetServiceConfigSection

Sets a service configuration section at the specified path in service AdditionalProperties.

- **Request:** _SetServiceConfigSectionRequest_
  - `service_name` (string): Name of the service
  - `path` (string): Dot-notation path to the config section
  - `section` (google.protobuf.Struct): The configuration section to set
- **Response:** _EmptyResponse_

#### GetServiceConfigValue

Retrieves a single service configuration value by path from service AdditionalProperties.

- **Request:** _GetServiceConfigValueRequest_
  - `service_name` (string): Name of the service
  - `path` (string): Dot-notation path to the config value
- **Response:** _GetServiceConfigValueResponse_
  - Contains:
    - `value` (google.protobuf.Value): The configuration value
    - `found` (bool): Whether the value exists

#### SetServiceConfigValue

Sets a single service configuration value at the specified path in service AdditionalProperties.

- **Request:** _SetServiceConfigValueRequest_
  - `service_name` (string): Name of the service
  - `path` (string): Dot-notation path to the config value
  - `value` (google.protobuf.Value): The configuration value to set
- **Response:** _EmptyResponse_

#### UnsetServiceConfig

Removes a service configuration value or section at the specified path from service AdditionalProperties.

- **Request:** _UnsetServiceConfigRequest_
  - `service_name` (string): Name of the service
  - `path` (string): Dot-notation path to the config to remove
- **Response:** _EmptyResponse_

---

### Environment Service

This service handles environment management including retrieval, selection, and key-value operations.

> See [environment.proto](../../grpc/proto/azd/extensions/v1/environment.proto) for more details.

#### GetCurrent

Gets the current environment.

- **Request:** _EmptyRequest_
- **Response:** _EnvironmentResponse_ (includes an _Environment_ with `name`)

#### List

Retrieves all azd environments.

- **Request:** _EmptyRequest_
- **Response:** _EnvironmentListResponse_ (list of _EnvironmentDescription_)

#### Get

Retrieves an environment by its name.

- **Request:** _GetEnvironmentRequest_
  - `name` (string)
- **Response:** _EnvironmentResponse_
  - Contains an **Environment** with `name` (string)

#### Select

Sets the selected environment as default.

- **Request:** _SelectEnvironmentRequest_
  - `name` (string)
- **Response:** _EmptyResponse_

#### GetValues

Retrieves all key-value pairs in the specified environment.

- **Request:** _GetEnvironmentRequest_
  - `name` (string)
- **Response:** _KeyValueListResponse_
  - Contains a list of **KeyValue**:
    - `key` (string)
    - `value` (string)

#### GetValue

Retrieves the value of a specific key.

- **Request:** _GetEnvRequest_
  - `env_name` (string)\
  - `key` (string)
- **Response:** _KeyValueResponse_
  - Contains:
    - `key` (string)
    - `value` (string)

#### SetValue

Sets the value of a key in an environment.

- **Request:** _SetEnvRequest_
  - `env_name` (string)\
  - `key` (string)\
  - `value` (string)
- **Response:** _EmptyResponse_

#### GetConfig

Retrieves a config value by path.

- **Request:** _GetConfigRequest_
  - `path` (string)
- **Response:** _GetConfigResponse_
  - Contains:
    - `value` (bytes)
    - `found` (bool)

#### GetConfigString

Retrieves a config value as a string by path.

- **Request:** _GetConfigStringRequest_
  - `path` (string)
- **Response:** _GetConfigStringResponse_
  - Contains:
    - `value` (string)
    - `found` (bool)

#### GetConfigSection

Retrieves a config section by path.

- **Request:** _GetConfigSectionRequest_
  - `path` (string)
- **Response:** _GetConfigSectionResponse_
  - Contains:
    - `section` (bytes)
    - `found` (bool)

#### SetConfig

Sets a config value at a given path.

- **Request:** _SetConfigRequest_
  - `path` (string)\
  - `value` (bytes)
- **Response:** _EmptyResponse_

#### UnsetConfig

Removes a config value at a given path.

- **Request:** _UnsetConfigRequest_
  - `path` (string)
- **Response:** _EmptyResponse_

---

### User Config Service

This service manages user-specific configuration retrieval and updates.

> See [user_config.proto](../../grpc/proto/azd/extensions/v1/user_config.proto) for more details.

#### Get

Retrieves a user configuration value by path.

- **Request:** _GetRequest_
  - `path` (string)
- **Response:** _GetResponse_
  - Contains:
    - `value` (bytes)
    - `found` (bool)

#### GetString

Retrieves a user configuration value as a string.

- **Request:** _GetStringRequest_
  - `path` (string)
- **Response:** _GetStringResponse_
  - Contains:
    - `value` (string)
    - `found` (bool)

#### GetSection

Retrieves a section of the user configuration by path.

- **Request:** _GetSectionRequest_
  - `path` (string)
- **Response:** _GetSectionResponse_
  - Contains:
    - `section` (bytes)
    - `found` (bool)

#### Set

Sets a user configuration value.

- **Request:** _SetRequest_
  - `path` (string)
  - `value` (bytes)
- **Response:** _SetResponse_
  - Contains:
    - `status` (string)

#### Unset

Removes a user configuration value.

- **Request:** _UnsetRequest_
  - `path` (string)
- **Response:** _UnsetResponse_
  - Contains:
    - `status` (string)

---

### Deployment Service

This service provides operations for deployment retrieval and context management.

> See [deployment.proto](../../grpc/proto/azd/extensions/v1/deployment.proto) for more details.

#### GetDeployment

Retrieves the latest Azure deployment provisioned by azd.

- **Request:** _EmptyRequest_
- **Response:** _GetDeploymentResponse_
  - Contains **Deployment**:
    - `id` (string)
    - `location` (string)
    - `deploymentId` (string)
    - `name` (string)
    - `type` (string)
    - `tags` (map<string, string>)
    - `outputs` (map<string, string>)
    - `resources` (repeated string)

#### GetDeploymentContext

Retrieves the current deployment context.

- **Request:** _EmptyRequest_
- **Response:** _GetDeploymentContextResponse_
  - Contains **AzureContext**:
    - `scope` with:
      - `tenantId` (string)
      - `subscriptionId` (string)
      - `location` (string)
      - `resourceGroup` (string)
    - `resources` (repeated string)

---

### Prompt Service

This service manages user prompt interactions for subscriptions, locations, resources, and confirmations.

> See [prompt.proto](../../grpc/proto/azd/extensions/v1/prompt.proto) for more details.

#### PromptSubscription

Prompts the user to select a subscription.

- **Request:** _PromptSubscriptionRequest_ (empty)
- **Response:** _PromptSubscriptionResponse_
  - Contains **Subscription**

#### PromptLocation

Prompts the user to select a location.

- **Request:** _PromptLocationRequest_
  - `azure_context` (AzureContext)
- **Response:** _PromptLocationResponse_
  - Contains **Location**

#### PromptResourceGroup

Prompts the user to select a resource group.

- **Request:** _PromptResourceGroupRequest_
  - `azure_context` (AzureContext)
- **Response:** _PromptResourceGroupResponse_
  - Contains **ResourceGroup**

#### Confirm

Prompts the user to confirm an action.

- **Request:** _ConfirmRequest_
  - `options` (ConfirmOptions) with:
    - `default_value` (optional bool)
    - `message` (string)
    - `helpMessage` (string)
    - `hint` (string)
    - `placeholder` (string)
- **Response:** _ConfirmResponse_
  - Contains an optional `value` (bool)

#### Prompt

Prompts the user for text input.

- **Request:** _PromptRequest_
  - `options` (PromptOptions) with:
    - `message` (string)
    - `help_message` (string)
    - `hint` (string)
    - `placeholder` (string)
    - `validation_message` (string)
    - `required_message` (string)
    - `required` (bool)
    - `defaultValue` (string)
    - `clear_on_completion` (bool)
    - `ignore_hint_keys` (bool)
    - `secret` (bool): When true, the typed value is masked as `*` in the terminal and `?` is treated as an input character (so it can be part of the secret) instead of triggering the help message; the auto-generated `[Type ? for hint]` affordance is therefore not shown. Use this for passwords, API keys, and other sensitive input.
- **Response:** _PromptResponse_
  - Contains `value` (string)

#### Select

Prompts the user to select an option from a list.

- **Request:** _SelectRequest_
  - `options` (SelectOptions) with:
    - `SelectedIndex` (optional int32)
    - `message` (string)
    - `allowed` (repeated string)
    - `help_message` (string)
    - `hint` (string)
    - `display_count` (int32)
    - `display_numbers` (optional bool)
    - `enable_filtering` (optional bool)
- **Response:** _SelectResponse_
  - Contains an optional `value` (int32)

#### MultiSelect

Prompts the user to select multiple options from a list.

- **Request:** _MultiSelectRequest_
  - `options` (MultiSelectOptions) with:
    - `message` (string)
    - `choices` (repeated MultiSelectChoice) with:
      - `value` (string): The actual value
      - `display` (string): Display text for the choice
      - `selected` (bool): Whether initially selected
    - `help_message` (string)
    - `hint` (string)
    - `display_count` (int32)
    - `allow_empty_selection` (optional bool): Whether the prompt can be submitted without a selection (default: `false`)
- **Response:** _MultiSelectResponse_
  - Contains a list of selected **MultiSelectChoice** items

**Example Usage (Go):**

```go
// Prompt for multiple environment selections
ctx := azdext.WithAccessToken(cmd.Context())
azdClient, err := azdext.NewAzdClient()
if err != nil {
    return fmt.Errorf("failed to create azd client: %w", err)
}
defer azdClient.Close()

choices := []*azdext.MultiSelectChoice{
    {Value: "dev", Display: "Development Environment", Selected: true},
    {Value: "staging", Display: "Staging Environment", Selected: false},
    {Value: "prod", Display: "Production Environment", Selected: false},
}

response, err := azdClient.Prompt().MultiSelect(ctx, &azdext.MultiSelectRequest{
    Options: &azdext.MultiSelectOptions{
        Message:     "Select environments to deploy to:",
        Choices:     choices,
        HelpMessage: "Choose one or more environments for deployment",
        Hint:        "Use space to select, enter to confirm",
    },
})
if err != nil {
    return fmt.Errorf("failed to prompt for environments: %w", err)
}

for _, choice := range response.Values {
    fmt.Printf("Selected: %s (%s)\n", choice.Display, choice.Value)
}
```

#### PromptSubscriptionResource

Prompts the user to select a resource from a subscription.

- **Request:** _PromptSubscriptionResourceRequest_ with:
  - `azure_context` (AzureContext)
  - `options` (PromptResourceOptions) with:
    - `resource_type` (string)
    - `kinds` (repeated string)
    - `resource_type_display_name` (string)
    - `select_options` (PromptResourceSelectOptions)
- **Response:** _PromptSubscriptionResourceResponse_
  - Contains **ResourceExtended**

#### PromptResourceGroupResource

Prompts the user to select a resource from a resource group.

- **Request:** _PromptResourceGroupResourceRequest_ with:
  - `azure_context` (AzureContext)
  - `options` (PromptResourceOptions) (same structure as above)
- **Response:** _PromptResourceGroupResourceResponse_
  - Contains **ResourceExtended**

#### PromptAiModel

Prompts the user to select an AI model from the AI catalog.

- **Request:** _PromptAiModelRequest_
  - `azure_context` (AzureContext) with `scope.subscription_id` required
  - `filter` (AiModelFilterOptions): optional model filters
  - `select_options` (SelectOptions): optional prompt customization (currently `message` override)
  - `quota` (QuotaCheckOptions): optional quota-aware filtering
- **Response:** _PromptAiModelResponse_
  - Contains `model` (_AiModel_)

Effective location is defined by `filter.locations`.
When `filter.locations` is empty, models are considered across subscription locations.
When `quota` is set:
- if `filter.locations` is empty, quota is evaluated across available locations
- if `filter.locations` contains exactly one location, quota is evaluated at that location
- if `filter.locations` contains multiple locations, quota is evaluated across that provided location set
Models are kept when quota is sufficient in at least one effective location.
Effective location only controls model eligibility for selection; returned `model.locations` remains canonical.

#### PromptAiDeployment

Prompts the user to select deployment configuration (version, SKU, and capacity).

- **Request:** _PromptAiDeploymentRequest_
  - `azure_context` (AzureContext) with `scope.subscription_id` required
  - `model_name` (string): target model
  - `quota` (QuotaCheckOptions): optional quota-aware filtering
  - `options` (AiModelDeploymentOptions): optional filters for locations/versions/skus/capacity
  - `use_default_version` (bool): use default version when available; otherwise prompt for version
  - `use_default_capacity` (bool): skip capacity prompt when true
  - `include_finetune_skus` (bool): include fine-tune SKUs
- **Response:** _PromptAiDeploymentResponse_
  - Contains `deployment` (_AiModelDeployment_)

Effective location is defined by `options.locations`.
When `options.locations` is empty, model catalog is considered across subscription locations.
When `quota` is set, exactly one effective location is required via `options.locations`.
SKU selection is always prompted when one or more valid SKU candidates are available.

#### PromptAiLocationWithQuota

Prompts the user to select a location that satisfies quota requirements.

- **Request:** _PromptAiLocationWithQuotaRequest_
  - `azure_context` (AzureContext) with `scope.subscription_id` required
  - `requirements` (repeated QuotaRequirement): usage meter requirements
  - `allowed_locations` (repeated string): optional allowed location filter
  - `select_options` (SelectOptions): optional prompt customization (currently `message` override)
- **Response:** _PromptAiLocationWithQuotaResponse_
  - Contains `location` (_Location_)

#### PromptAiModelLocationWithQuota

Prompts the user to select a location for a specific model and shows quota available in list labels.

- **Request:** _PromptAiModelLocationWithQuotaRequest_
  - `azure_context` (AzureContext) with `scope.subscription_id` required
  - `model_name` (string): required model name
  - `allowed_locations` (repeated string): optional location filter
  - `quota` (QuotaCheckOptions): optional minimum available requirement (defaults to 1)
  - `select_options` (SelectOptions): optional prompt customization (currently `message` override)
- **Response:** _PromptAiModelLocationWithQuotaResponse_
  - Contains `location` (_Location_) and `max_remaining_quota` (double, maximum quota available across model SKUs)

---

### AI Model Service

This service provides non-interactive AI catalog, deployment resolution, and quota usage primitives.

> See [ai_model.proto](../../grpc/proto/azd/extensions/v1/ai_model.proto) for more details.

#### ListModels

Returns available AI models for a subscription.

- **Request:** _ListModelsRequest_
  - `azure_context` (AzureContext) with `scope.subscription_id` required
  - `filter` (AiModelFilterOptions), optional:
    - `locations` (repeated string)
    - `capabilities` (repeated string)
    - `formats` (repeated string)
    - `statuses` (repeated string, applied to version lifecycle status before aggregation)
    - `exclude_model_names` (repeated string)
- **Response:** _ListModelsResponse_
  - `models` (repeated _AiModel_)

`filter.statuses` matches version-level lifecycle status before aggregation. Returned models
only contain versions (and locations) that matched. `AiModel.lifecycle_status` is deprecated
and always empty; use `AiModelVersion.lifecycle_status` for lifecycle state.

If `filter.locations` is empty, models are listed across all subscription locations.
When `filter.locations` is provided, it limits which models are returned, but each returned model still contains canonical
`locations`.

#### ResolveModelDeployments

Resolves valid deployment configurations for a model.

- **Request:** _ResolveModelDeploymentsRequest_
  - `azure_context` (AzureContext) with `scope.subscription_id` required
  - `model_name` (string)
  - `options` (AiModelDeploymentOptions), optional:
    - `locations` (repeated string)
    - `versions` (repeated string)
    - `skus` (repeated string)
    - `capacity` (optional int32)
  - `quota` (QuotaCheckOptions), optional:
    - `min_remaining_capacity` (double)
- **Response:** _ResolveModelDeploymentsResponse_
  - `deployments` (repeated _AiModelDeployment_)
    - each deployment includes model/version/location/SKU/capacity and optional `remaining_quota`

If `options.locations` is empty, all subscription locations are considered.
When `quota` is set, `options.locations` must contain exactly one location.

#### ListUsages

Returns usage meter data for a specific location.

- **Request:** _ListUsagesRequest_
  - `azure_context` (AzureContext) with `scope.subscription_id` required
  - `location` (string), required (no fallback from `azure_context.scope.location`)
- **Response:** _ListUsagesResponse_
  - `usages` (repeated _AiModelUsage_) with:
    - `name` (string)
    - `current_value` (double)
    - `limit` (double)

#### ListLocationsWithQuota

Returns locations that satisfy all provided quota requirements.

- **Request:** _ListLocationsWithQuotaRequest_
  - `azure_context` (AzureContext) with `scope.subscription_id` required
  - `requirements` (repeated QuotaRequirement)
  - `allowed_locations` (repeated string), optional
- **Response:** _ListLocationsWithQuotaResponse_
  - `locations` (repeated _Location_)

#### ListModelLocationsWithQuota

Returns locations where a model has sufficient quota, with per-location available quota.

- **Request:** _ListModelLocationsWithQuotaRequest_
  - `azure_context` (AzureContext) with `scope.subscription_id` required
  - `model_name` (string), required
  - `allowed_locations` (repeated string), optional
  - `quota` (QuotaCheckOptions), optional (`min_remaining_capacity` defaults to `1`)
- **Response:** _ListModelLocationsWithQuotaResponse_
  - `locations` (repeated _ModelLocationQuota_)
    - each entry includes `location` (_Location_) and `max_remaining_quota` (double, maximum quota available)

#### AI Error Reasons

AI model and AI prompt APIs return structured gRPC errors with `ErrorInfo`:

- `domain`: `azd.ai`
- `reason`: one of:
  - `AI_MISSING_SUBSCRIPTION`
  - `AI_LOCATION_REQUIRED`
  - `AI_QUOTA_LOCATION_REQUIRED`
  - `AI_MODEL_NOT_FOUND`
  - `AI_NO_MODELS_MATCH`
  - `AI_NO_DEPLOYMENT_MATCH`
  - `AI_NO_VALID_SKUS`
  - `AI_NO_LOCATIONS_WITH_QUOTA`
  - `AI_INVALID_CAPACITY`
  - `AI_INTERACTIVE_REQUIRED`

Some reasons include `ErrorInfo.metadata` for additional context (for example `model_name`, `version`, `sku`).

Extensions should prefer `ErrorInfo.reason` over parsing error text when handling recoverable branches.

**Example Usage (Go):**

```go
ctx := azdext.WithAccessToken(cmd.Context())
azdClient, err := azdext.NewAzdClient()
if err != nil {
	return fmt.Errorf("failed to create azd client: %w", err)
}
defer azdClient.Close()

azureContext := &azdext.AzureContext{
	Scope: &azdext.AzureScope{
		SubscriptionId: "<subscription-id>",
		Location:       "eastus2",
	},
}

modelResp, err := azdClient.Prompt().PromptAiModel(ctx, &azdext.PromptAiModelRequest{
	AzureContext: azureContext,
	Filter: &azdext.AiModelFilterOptions{
		Locations:    []string{"eastus2"},
		Capabilities: []string{"chatCompletion"},
	},
	Quota: &azdext.QuotaCheckOptions{MinRemainingCapacity: 1},
})
if err != nil {
	return fmt.Errorf("selecting model: %w", err)
}

deploymentResp, err := azdClient.Prompt().PromptAiDeployment(ctx, &azdext.PromptAiDeploymentRequest{
	AzureContext: azureContext,
	ModelName:    modelResp.Model.Name,
	Options: &azdext.AiModelDeploymentOptions{
		Locations: []string{"eastus2"},
	},
	Quota: &azdext.QuotaCheckOptions{MinRemainingCapacity: 1},
})
if err != nil {
	return fmt.Errorf("selecting deployment: %w", err)
}

fmt.Printf("Selected deployment: %s %s %s\n",
	deploymentResp.Deployment.ModelName,
	deploymentResp.Deployment.Version,
	deploymentResp.Deployment.Sku.Name)
```

---

### Event Service

This service defines methods for event subscription, invocation, and status updates.\
Clients can subscribe to events and receive notifications via a bidirectional stream.

#### EventStream

- Establishes a bidirectional stream that enables clients to:
  - Subscribe to project and service events.
  - Invoke event handlers.
  - Send status updates regarding event processing.

The message types below describe the stable
[v1 event contract](../../grpc/proto/azd/extensions/v1/event.proto). The
[v1beta event contract](../../grpc/proto/azd/extensions/v1beta/event.proto)
also adds `request_id` for correlating stream requests and responses,
structured `error` details, and project and service subscription
acknowledgements. Its `InvokeProjectHandler` includes an `invocation_id`
used with the beta
[CommandResultService](../../grpc/proto/azd/extensions/v1beta/command_result.proto).

#### Message Types

- **EventMessage**
  Encapsulates a single event payload among several possible types.

  Contains:
  - Uses a oneof field to encapsulate different event types.
- **SubscribeProjectEvent**
  Allows clients to subscribe to events specific to project lifecycle changes.

  Contains:
  - `event_names`: A list of event names to subscribe to for project events.
- **SubscribeServiceEvent**
  Allows clients to subscribe to service-specific events along with context details.

  Contains:
  - `event_names`: A list of event names to subscribe to for service events.
  - `language`: The language of the service.
  - `host`: The host identifier.
- **InvokeProjectHandler**
  Instructs the invocation of a project event handler with configuration details.

  Contains:
  - `event_name`: The name of the event being invoked.
  - `project`: The project configuration.
- **InvokeServiceHandler**
  Instructs the invocation of a service event handler including associated configurations.

  Contains:
  - `event_name`: The name of the event being invoked.
  - `project`: The project configuration.
  - `service`: The specific service configuration.
  - `service_context`: The service context containing artifacts from all lifecycle phases (restore, build, package, publish, deploy).
- **ProjectHandlerStatus**
  Provides status updates for project events.

  Contains:
  - `event_name`: The event name for which this status update applies.
  - `status`: Status such as "running", "completed", or "failed".
  - `message`: Optional additional details.
- **ServiceHandlerStatus**
  Provides status updates for service events.

  Contains:
  - `event_name`: The event name for which this status update applies.
  - `service_name`: The name of the service.
  - `status`: Status such as "running", "completed", or "failed".
  - `message`: Optional additional details.
  - `messages`: Optional structured `ServiceEventMessage` values for `predeploy` and `postdeploy`.
- **ServiceEventMessage**
  Carries a non-blocking info or warning returned by a service deploy hook.

  Contains:
  - `kind`: Whether the message is informational or a warning.
  - `message`: The text displayed by azd.
  - `suggestion`: Optional next-step guidance.
  - `links`: Optional references with titles and URLs.

Structured messages use the stable `ServiceHandlerStatus.messages` field in
azd 1.40.0 or later, and only for service `predeploy` and `postdeploy`
handlers. Go extensions register them with
`ExtensionHost.WithServiceEventResponseHandler`. The stable stream correlates
statuses by extension, service, and event, so no request ID is needed. Older
hosts ignore the messages and continue the deployment.

Returned messages are displayed after the deploy table and included in
deploy/up JSON results, including when the handler also returns an error. Each
message needs an info or warning kind and text, and each link needs a URL.
The deprecated `ExtensionHost.WithBetaServiceEventHandler` keeps using the beta
event stream, which must begin with a subscription containing a `request_id`;
service statuses carrying beta messages must echo the invocation ID. Legacy
beta streams whose first subscription has no request ID cannot send messages.

See [contract versioning](contract-versioning.md#november-2026-third-graduation-target-azd-1400)
for the graduation record and the [SDK reference](extension-sdk-reference.md#structured-deploy-messages)
for registration details.

#### ServiceContext and Service Event Arguments

When service events are invoked, extensions receive a `ServiceEventArgs` structure that includes:

- `Project`: The current project configuration
- `Service`: The specific service configuration
- `ServiceContext`: Artifacts accumulated across all service lifecycle phases

**ServiceContext Structure:**

```go
type ServiceContext struct {
    Restore []*Artifact  // Artifacts from restore phase
    Build   []*Artifact  // Artifacts from build phase
    Package []*Artifact  // Artifacts from package phase
    Publish []*Artifact  // Artifacts from publish phase
    Deploy  []*Artifact  // Artifacts from deploy phase
}
```

**Artifact Definition:**

```go
type Artifact struct {
    Kind        ArtifactKind    // Type of artifact (Directory, Config, Archive, Container, etc.)
    Path        string          // Location of the artifact
    LocationKind LocationKind   // Whether it's local, remote, or service-based
}
```

**Artifact Kinds:**
- `ARTIFACT_KIND_DIRECTORY`: Directory containing project or build artifacts
- `ARTIFACT_KIND_CONFIG`: Configuration file
- `ARTIFACT_KIND_ARCHIVE`: Zip/archive package
- `ARTIFACT_KIND_CONTAINER`: Docker/container image
- `ARTIFACT_KIND_ENDPOINT`: Service endpoint URL
- `ARTIFACT_KIND_DEPLOYMENT`: Deployment result or endpoint
- `ARTIFACT_KIND_RESOURCE`: Azure Resource

**Example: Using ServiceContext in Event Handlers**

```go
host := azdext.NewExtensionHost(azdClient).
    WithServiceEventHandler("prepackage", func(ctx context.Context, args *azdext.ServiceEventArgs) error {
        // Access build artifacts from previous phase
        for _, artifact := range args.ServiceContext.Build {
            fmt.Printf("Build artifact: %s (kind: %s)\n", artifact.Path, artifact.Kind)
        }

        // Access restore artifacts
        for _, artifact := range args.ServiceContext.Restore {
            fmt.Printf("Restore artifact: %s\n", artifact.Path)
        }

        return nil
    }, nil).
    WithServiceEventHandler("postdeploy", func(ctx context.Context, args *azdext.ServiceEventArgs) error {
        // Access deployment results
        for _, artifact := range args.ServiceContext.Deploy {
            if artifact.Kind == azdext.ARTIFACT_KIND_ENDPOINT {
                fmt.Printf("Service deployed to: %s\n", artifact.Path)
            }
        }

        return nil
    }, nil)
```

---

### Container Service

This service provides container build, package, and publish operations for extensions that need to work with containers but don't want to implement the full complexity of Docker CLI integration, registry authentication, etc.

> See [container.proto](../../grpc/proto/azd/extensions/v1/container.proto) for more details.

#### Build

Builds a service's container image.

- **Request:** _ContainerBuildRequest_
  - Contains:
    - `service_name` (string): Name of the service to build
    - `service_context` (ServiceContext): Current service context with artifacts
- **Response:** _ContainerBuildResponse_
  - Contains:
    - `result` (ServiceBuildResult): Build result with artifacts

**Example Usage (Go):**

```go
// Build a container for a service
buildResponse, err := azdClient.Container().Build(ctx, &azdext.ContainerBuildRequest{
    ServiceName: "api",
    ServiceContext: &azdext.ServiceContext{
        Restore: restoreArtifacts,
        Build:   buildArtifacts,
    },
})
if err != nil {
    return fmt.Errorf("failed to build container: %w", err)
}

// Access build artifacts
for _, artifact := range buildResponse.Result.Artifacts {
    fmt.Printf("Built artifact: %s\n", artifact.Path)
}
```

#### Package

Packages a service's container for deployment.

- **Request:** _ContainerPackageRequest_
  - Contains:
    - `service_name` (string): Name of the service to package
    - `service_context` (ServiceContext): Current service context with artifacts
- **Response:** _ContainerPackageResponse_
  - Contains:
    - `result` (ServicePackageResult): Package result with artifacts

#### Publish

Publishes a container service to a registry.

- **Request:** _ContainerPublishRequest_
  - Contains:
    - `service_name` (string): Name of the service to publish
    - `service_context` (ServiceContext): Current service context with artifacts
- **Response:** _ContainerPublishResponse_
  - Contains:
    - `result` (ServicePublishResult): Publish result with artifacts

**Complete Container Workflow Example (Go):**

```go
ctx := azdext.WithAccessToken(cmd.Context())
azdClient, err := azdext.NewAzdClient()
if err != nil {
    return fmt.Errorf("failed to create azd client: %w", err)
}
defer azdClient.Close()

serviceName := "web-api"
serviceContext := &azdext.ServiceContext{}

// Build the container
buildResp, err := azdClient.Container().Build(ctx, &azdext.ContainerBuildRequest{
    ServiceName:    serviceName,
    ServiceContext: serviceContext,
})
if err != nil {
    return fmt.Errorf("container build failed: %w", err)
}

// Update context with build artifacts
serviceContext.Build = buildResp.Result.Artifacts

// Package the container
packageResp, err := azdClient.Container().Package(ctx, &azdext.ContainerPackageRequest{
    ServiceName:    serviceName,
    ServiceContext: serviceContext,
})
if err != nil {
    return fmt.Errorf("container package failed: %w", err)
}

// Update context with package artifacts
serviceContext.Package = packageResp.Result.Artifacts

// Publish the container
publishResp, err := azdClient.Container().Publish(ctx, &azdext.ContainerPublishRequest{
    ServiceName:    serviceName,
    ServiceContext: serviceContext,
})
if err != nil {
    return fmt.Errorf("container publish failed: %w", err)
}

fmt.Printf("Container published successfully with %d artifacts\n", len(publishResp.Result.Artifacts))
```

---

### Framework Service

This service handles language and framework-specific operations like restore, build, and package for services. Extensions can register framework service providers to handle custom languages or override default behavior.

> See [framework_service.proto](../../grpc/proto/azd/extensions/v1/framework_service.proto) for more details.

#### Provider Interface

Framework service providers implement the `FrameworkServiceProvider` interface:

```go
type FrameworkServiceProvider interface {
    Initialize(ctx context.Context, serviceConfig *ServiceConfig) error
    RequiredExternalTools(ctx context.Context, serviceConfig *ServiceConfig) ([]*ExternalTool, error)
    Requirements() (*FrameworkRequirements, error)
    Restore(ctx context.Context, serviceConfig *ServiceConfig, serviceContext *ServiceContext, progress ProgressReporter) (*ServiceRestoreResult, error)
    Build(ctx context.Context, serviceConfig *ServiceConfig, serviceContext *ServiceContext, progress ProgressReporter) (*ServiceBuildResult, error)
    Package(ctx context.Context, serviceConfig *ServiceConfig, serviceContext *ServiceContext, progress ProgressReporter) (*ServicePackageResult, error)
}
```

#### Stream

The framework service uses a bidirectional stream for communication between azd and the extension.

- **Request/Response:** _FrameworkServiceMessage_ (bidirectional stream)
  - Contains various message types:
    - `RegisterFrameworkServiceRequest/Response`: Register a framework provider
    - `FrameworkServiceInitializeRequest/Response`: Initialize the service
    - `FrameworkServiceRequiredExternalToolsRequest/Response`: Get required tools
    - `FrameworkServiceRequirementsRequest/Response`: Get framework requirements
    - `FrameworkServiceRestoreRequest/Response`: Restore dependencies
    - `FrameworkServiceBuildRequest/Response`: Build the service
    - `FrameworkServicePackageRequest/Response`: Package the service

**Example: Registering a Framework Service Provider (Go):**

```go
// Custom Rust framework provider
type RustFrameworkProvider struct{}

func (r *RustFrameworkProvider) Initialize(ctx context.Context, serviceConfig *azdext.ServiceConfig) error {
    // Initialize Rust-specific settings
    return nil
}

func (r *RustFrameworkProvider) RequiredExternalTools(ctx context.Context, serviceConfig *azdext.ServiceConfig) ([]*azdext.ExternalTool, error) {
    return []*azdext.ExternalTool{
        {
            Name:       "cargo",
            InstallUrl: "https://rustup.rs/",
        },
    }, nil
}

func (r *RustFrameworkProvider) Requirements() (*azdext.FrameworkRequirements, error) {
    return &azdext.FrameworkRequirements{
        Package: &azdext.FrameworkPackageRequirements{
            RequireRestore: true,
            RequireBuild:   true,
        },
    }, nil
}

func (r *RustFrameworkProvider) Restore(ctx context.Context, serviceConfig *azdext.ServiceConfig, serviceContext *azdext.ServiceContext, progress azdext.ProgressReporter) (*azdext.ServiceRestoreResult, error) {
    // Run cargo fetch or similar
    return &azdext.ServiceRestoreResult{
        Artifacts: []*azdext.Artifact{
            {
                Kind: azdext.ARTIFACT_KIND_DIRECTORY,
                Path: "target/deps",
            },
        },
    }, nil
}

func (r *RustFrameworkProvider) Build(ctx context.Context, serviceConfig *azdext.ServiceConfig, serviceContext *azdext.ServiceContext, progress azdext.ProgressReporter) (*azdext.ServiceBuildResult, error) {
    // Run cargo build
    return &azdext.ServiceBuildResult{
        Artifacts: []*azdext.Artifact{
            {
                Kind: azdext.ARTIFACT_KIND_DIRECTORY,
                Path: "target/release",
            },
        },
    }, nil
}

func (r *RustFrameworkProvider) Package(ctx context.Context, serviceConfig *azdext.ServiceConfig, serviceContext *azdext.ServiceContext, progress azdext.ProgressReporter) (*azdext.ServicePackageResult, error) {
    // Package Rust application
    return &azdext.ServicePackageResult{
        Artifacts: []*azdext.Artifact{
            {
                Kind: azdext.ARTIFACT_KIND_ARCHIVE,
                Path: "dist/app.tar.gz",
            },
        },
    }, nil
}

// Register the framework provider
func main() {
    ctx := azdext.WithAccessToken(azdext.NewContext())
    azdClient, err := azdext.NewAzdClient()
    if err != nil {
        log.Fatal(err)
    }
    defer azdClient.Close()

    host := azdext.NewExtensionHost(azdClient).
        WithFrameworkService("rust", func() azdext.FrameworkServiceProvider {
            return &RustFrameworkProvider{}
        })

    if err := host.Run(ctx); err != nil {
        log.Fatalf("failed to run extension: %v", err)
    }
}
```

---

### Service Target Service

This service handles the full deployment lifecycle for services, including packaging, publishing, and deploying to Azure resources. Extensions can register service target providers for custom deployment scenarios.

> See [service_target.proto](../../grpc/proto/azd/extensions/v1/service_target.proto) for more details.

#### Provider Interface

Service target providers implement the `ServiceTargetProvider` interface:

```go
type ServiceTargetProvider interface {
    Initialize(ctx context.Context, serviceConfig *ServiceConfig) error
    GetTargetResource(ctx context.Context, subscriptionId string, serviceConfig *ServiceConfig) (*TargetResource, error)
    Package(ctx context.Context, serviceConfig *ServiceConfig, frameworkPackage *ServicePackageResult, progress ProgressReporter) (*ServicePackageResult, error)
    Publish(ctx context.Context, serviceConfig *ServiceConfig, servicePackage *ServicePackageResult, targetResource *TargetResource, progress ProgressReporter) (*ServicePublishResult, error)
    Deploy(ctx context.Context, serviceConfig *ServiceConfig, servicePackage *ServicePackageResult, servicePublish *ServicePublishResult, targetResource *TargetResource, progress ProgressReporter) (*ServiceDeployResult, error)
    Endpoints(ctx context.Context, serviceConfig *ServiceConfig, targetResource *TargetResource) ([]string, error)
}
```

#### Stream

The service target service uses a bidirectional stream for communication between azd and the extension.

- **Request/Response:** _ServiceTargetMessage_ (bidirectional stream)
  - Contains various message types:
    - `RegisterServiceTargetRequest/Response`: Register a service target provider
    - `ServiceTargetInitializeRequest/Response`: Initialize the service target
    - `GetTargetResourceRequest/Response`: Get the target Azure resource
    - `ServiceTargetPackageRequest/Response`: Package the service
    - `ServiceTargetPublishRequest/Response`: Publish the service
    - `ServiceTargetDeployRequest/Response`: Deploy the service
    - `ServiceTargetEndpointsRequest/Response`: Get service endpoints

**Example: Custom Service Target Provider (Go):**

```go
// Custom VM service target provider
type VMServiceTargetProvider struct{}

func (v *VMServiceTargetProvider) Initialize(ctx context.Context, serviceConfig *azdext.ServiceConfig) error {
    // Initialize VM-specific settings
    return nil
}

func (v *VMServiceTargetProvider) GetTargetResource(ctx context.Context, subscriptionId string, serviceConfig *azdext.ServiceConfig) (*azdext.TargetResource, error) {
    return &azdext.TargetResource{
        ResourceId: fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Compute/virtualMachines/%s",
            subscriptionId, serviceConfig.ResourceGroupName, serviceConfig.ResourceName),
    }, nil
}

func (v *VMServiceTargetProvider) Package(ctx context.Context, serviceConfig *azdext.ServiceConfig, frameworkPackage *azdext.ServicePackageResult, progress azdext.ProgressReporter) (*azdext.ServicePackageResult, error) {
    // Create deployment package for VM
    return &azdext.ServicePackageResult{
        Artifacts: []*azdext.Artifact{
            {
                Kind: azdext.ARTIFACT_KIND_ARCHIVE,
                Path: "vm-deploy.zip",
            },
        },
    }, nil
}

func (v *VMServiceTargetProvider) Publish(ctx context.Context, serviceConfig *azdext.ServiceConfig, servicePackage *azdext.ServicePackageResult, targetResource *azdext.TargetResource, progress azdext.ProgressReporter) (*azdext.ServicePublishResult, error) {
    // Upload package to storage or registry
    return &azdext.ServicePublishResult{
        Artifacts: []*azdext.Artifact{
            {
                Kind: azdext.ARTIFACT_KIND_ENDPOINT,
                Path: "https://storage.azure.com/packages/vm-deploy.zip",
            },
        },
    }, nil
}

func (v *VMServiceTargetProvider) Deploy(ctx context.Context, serviceConfig *azdext.ServiceConfig, servicePackage *azdext.ServicePackageResult, servicePublish *azdext.ServicePublishResult, targetResource *azdext.TargetResource, progress azdext.ProgressReporter) (*azdext.ServiceDeployResult, error) {
    // Deploy to VM using scripts or ARM templates
    return &azdext.ServiceDeployResult{
        Artifacts: []*azdext.Artifact{
            {
                Kind: azdext.ARTIFACT_KIND_DEPLOYMENT,
                Path: "deployment-12345",
            },
        },
    }, nil
}

func (v *VMServiceTargetProvider) Endpoints(ctx context.Context, serviceConfig *azdext.ServiceConfig, targetResource *azdext.TargetResource) ([]string, error) {
    // Return VM endpoints
    return []string{"https://myvm.azure.com:8080"}, nil
}

// Register the service target provider
func main() {
    ctx := azdext.WithAccessToken(azdext.NewContext())
    azdClient, err := azdext.NewAzdClient()
    if err != nil {
        log.Fatal(err)
    }
    defer azdClient.Close()

    host := azdext.NewExtensionHost(azdClient).
        WithServiceTarget("vm", func() azdext.ServiceTargetProvider {
            return &VMServiceTargetProvider{}
        })

    if err := host.Run(ctx); err != nil {
        log.Fatalf("failed to run extension: %v", err)
    }
}
```

---

### Compose Service

This service manages composability resources in an azd project.

> See [compose.proto](../../grpc/proto/azd/extensions/v1beta/compose.proto) for more details.

#### ListResources

Lists all configured composability resources.

- **Request:** _EmptyRequest_
- **Response:** _ListResourcesResponse_
  - Contains a list of **ComposedResource**

#### GetResource

Retrieves the configuration of a specific composability resource.

- **Request:** _GetResourceRequest_
  - Contains:
    - `name` (string)
- **Response:** _GetResourceResponse_
  - Contains:
    - `resource`: _ComposedResource_

#### ListResourceTypes

Lists all supported composability resource types.

- **Request:** _EmptyRequest_
- **Response:** _ListResourceTypesResponse_
  - Contains a list of **ComposedResourceType**

#### GetResourceType

Retrieves the schema of a specific composability resource type.

- **Request:** _GetResourceTypeRequest_
  - Contains:
    - `type_name` (string)
- **Response:** _GetResourceTypeResponse_
  - Contains:
    - `resource_type`: _ComposedResourceType_

#### AddResource

Adds a new composability resource to the project.

- **Request:** _AddResourceRequest_
  - Contains:
    - `resource`: _ComposedResource_
- **Response:** _AddResourceResponse_
  - Contains:
    - `resource`: _ComposedResource_

---

### Workflow Service

This service executes workflows defined within the project.

> See [workflow.proto](../../grpc/proto/azd/extensions/v1/workflow.proto) for more details.

#### Run

Executes a workflow consisting of sequential steps.

Command steps inherit the parent's working directory unless they explicitly
provide `-C` or `--cwd`. A step-level directory overrides the parent's selection
for both core and extension commands. Relative paths resolve from the workflow's
current working directory. A step's directory override does not replace the
parent selection. If a step fails, the workflow stops after restoring the previous
directory and parent selection. Restoration errors are returned alongside the
step error.

- **Request:** _RunWorkflowRequest_
  - Contains:
    - `workflow`: _Workflow_ (with `name` and `steps`)
- **Response:** _EmptyResponse_

---

### Account Service

This service provides information about the currently logged-in user or identity.

> See [account.proto](../../grpc/proto/azd/extensions/v1/account.proto) for more details.

#### ListSubscriptions

Lists all subscriptions accessible by the current account.

- **Request:** _ListSubscriptionsRequest_
  - Contains:
    - `tenant_id` (optional string): Filter subscriptions by tenant ID
- **Response:** _ListSubscriptionsResponse_
  - Contains a list of **Subscription**:
    - `id` (string): Subscription ID (GUID)
    - `name` (string): Subscription display name
    - `tenant_id` (string): The tenant that owns the subscription
    - `user_tenant_id` (string): The tenant under which the user has access to the subscription
    - `is_default` (bool): Whether this is the user's default subscription

**Example Usage (Go):**

```go
ctx := azdext.WithAccessToken(cmd.Context())
azdClient, err := azdext.NewAzdClient()
if err != nil {
    return fmt.Errorf("failed to create azd client: %w", err)
}
defer azdClient.Close()

// List all subscriptions
response, err := azdClient.Account().ListSubscriptions(ctx, &azdext.ListSubscriptionsRequest{})
if err != nil {
    return fmt.Errorf("failed to list subscriptions: %w", err)
}

fmt.Printf("Found %d subscriptions:\n", len(response.Subscriptions))
for _, sub := range response.Subscriptions {
    defaultMarker := ""
    if sub.IsDefault {
        defaultMarker = " (default)"
    }
    fmt.Printf("  %s (%s)%s\n", sub.Name, sub.Id, defaultMarker)
    fmt.Printf("    Tenant: %s\n", sub.TenantId)
    if sub.UserTenantId != sub.TenantId {
        fmt.Printf("    User Tenant: %s\n", sub.UserTenantId)
    }
}

// Filter by tenant ID
tenantId := "your-tenant-id"
filteredResponse, err := azdClient.Account().ListSubscriptions(ctx, &azdext.ListSubscriptionsRequest{
    TenantId: &tenantId,
})
if err != nil {
    return fmt.Errorf("failed to list subscriptions for tenant: %w", err)
}

fmt.Printf("Subscriptions in tenant %s: %d\n", tenantId, len(filteredResponse.Subscriptions))
```

**Use Cases:**

- List available subscriptions for user selection
- Filter subscriptions by tenant in multi-tenant scenarios
- Display subscription details for user confirmation
- Find default subscription for automated operations

#### LookupTenant

Resolves the tenant ID required by the current account to access a given subscription. This is useful in multi-tenant scenarios where a user may have access to subscriptions through different tenants.

- **Request:** _LookupTenantRequest_
  - Contains:
    - `subscription_id` (string): The subscription ID to look up
- **Response:** _LookupTenantResponse_
  - Contains:
    - `tenant_id` (string): The tenant ID that provides access to the subscription

**Example Usage (Go):**

```go
// Look up the tenant for a specific subscription
subscriptionId := "12345678-1234-1234-1234-123456789abc"
response, err := azdClient.Account().LookupTenant(ctx, &azdext.LookupTenantRequest{
    SubscriptionId: subscriptionId,
})
if err != nil {
    return fmt.Errorf("failed to lookup tenant for subscription %s: %w", subscriptionId, err)
}

fmt.Printf("Subscription %s requires tenant %s for access\n", subscriptionId, response.TenantId)

// Complete example: Get subscription info and tenant
func getSubscriptionDetails(ctx context.Context, azdClient *azdext.AzdClient, subscriptionId string) error {
    // First lookup the required tenant
    tenantResp, err := azdClient.Account().LookupTenant(ctx, &azdext.LookupTenantRequest{
        SubscriptionId: subscriptionId,
    })
    if err != nil {
        return fmt.Errorf("failed to lookup tenant: %w", err)
    }

    // Then get subscription details using the tenant filter
    subsResp, err := azdClient.Account().ListSubscriptions(ctx, &azdext.ListSubscriptionsRequest{
        TenantId: &tenantResp.TenantId,
    })
    if err != nil {
        return fmt.Errorf("failed to list subscriptions: %w", err)
    }

    // Find the specific subscription
    for _, sub := range subsResp.Subscriptions {
        if sub.Id == subscriptionId {
            fmt.Printf("Subscription Details:\n")
            fmt.Printf("  Name: %s\n", sub.Name)
            fmt.Printf("  ID: %s\n", sub.Id)
            fmt.Printf("  Tenant: %s\n", sub.TenantId)
            fmt.Printf("  User Tenant: %s\n", sub.UserTenantId)
            fmt.Printf("  Is Default: %t\n", sub.IsDefault)
            break
        }
    }

    return nil
}
```

**Use Cases:**

- Determine which tenant ID to use when making Azure API calls for a subscription
- Handle multi-tenant scenarios where users access subscriptions through different tenants
- Validate subscription access before performing operations
- Set up proper authentication context for Azure SDK calls

#### GetCurrentPrincipal

This stable method (since azd 1.36.0) resolves the current identity for role assignments in a specified subscription. The host returns the object ID in the subscription's resource tenant, which can differ from a guest user's home-tenant object ID. Unlike `LookupTenant`, this method uses the resource tenant rather than the user access tenant.

| Field | Description |
|---|---|
| Request `subscription_id` | Required subscription ID. No active environment or default subscription is used. |
| Response `object_id` | Object ID of the signed-in identity in the resource tenant, not an application client ID. |
| Response `principal_type` | `PRINCIPAL_TYPE_USER` or `PRINCIPAL_TYPE_SERVICE_PRINCIPAL`, determined from azd's login details. |

The host reuses its principal lookup, including the ARM token `oid` claim and Graph fallback. Service-principal logins and both system-assigned and user-assigned managed identities return `PRINCIPAL_TYPE_SERVICE_PRINCIPAL`. Access tokens are neither accepted nor returned by this RPC. An empty subscription ID returns `InvalidArgument`; authentication, subscription, and principal lookup failures return errors rather than an empty identity.

```go
// Import "github.com/azure/azure-dev/cli/azd/pkg/azdext".
principal, err := azdClient.Account().GetCurrentPrincipal(ctx, &azdext.GetCurrentPrincipalRequest{
    SubscriptionId: subscriptionId,
})
if err != nil {
    return fmt.Errorf("resolving current principal: %w", err)
}

var principalType string
switch principal.PrincipalType {
case azdext.PrincipalType_PRINCIPAL_TYPE_USER:
    principalType = "User"
case azdext.PrincipalType_PRINCIPAL_TYPE_SERVICE_PRINCIPAL:
    principalType = "ServicePrincipal"
default:
    return fmt.Errorf("unsupported principal type: %v", principal.PrincipalType)
}
// Pass principal.ObjectId and principalType to the role assignment.
```

This method and its request, response, and enum types are available in [`v1`](../../grpc/proto/azd/extensions/v1/account.proto). Use `Account()` with stable types from `azdext` or `contracts/v1`, pin the published SDK to v1.36.0 or later, and set `requiredAzdVersion: ">=1.36.0"`. Older hosts return `Unimplemented` on the stable route. The equivalent beta symbols and `AccountBeta()` are deprecated, but released beta binaries remain supported. See [contract graduation](contract-versioning.md#october-2026-graduation-azd-1360).

---

### Copilot Service

This service provides Copilot agent capabilities to extensions. Sessions are created lazily on the first `SendMessage` call and can be reused across multiple calls. Sessions run in headless/autopilot mode by default when invoked via gRPC, suppressing all console output.

> See [copilot.proto](../../grpc/proto/azd/extensions/v1beta/copilot.proto) for more details.

#### Initialize

Starts the Copilot client, verifies authentication, and resolves model/reasoning configuration. Call before `SendMessage` to warm up the client and validate settings. This method is idempotent.

- **Request:** _InitializeCopilotRequest_
  - Contains:
    - `model` (string): Model to configure (empty = use existing/default)
    - `reasoning_effort` (string): Reasoning effort level (`low`, `medium`, `high`)
- **Response:** _InitializeCopilotResponse_
  - Contains:
    - `model` (string): Resolved model name
    - `reasoning_effort` (string): Resolved reasoning effort level
    - `is_first_run` (bool): True if this was the first configuration

#### ListSessions

Returns available Copilot sessions for a working directory.

- **Request:** _ListCopilotSessionsRequest_
  - Contains:
    - `working_directory` (string): Directory to list sessions for (empty = current working directory)
- **Response:** _ListCopilotSessionsResponse_
  - Contains a list of **CopilotSessionMetadata**:
    - `session_id` (string): Unique session identifier
    - `modified_time` (string): Last modified time (RFC 3339 format)
    - `summary` (string): Optional session summary

#### SendMessage

Sends a prompt to the Copilot agent. On the first call, a new session is created using the provided configuration. If `session_id` is set, that existing session is resumed instead. Subsequent calls with the returned `session_id` reuse the same session without re-bootstrapping.

- **Request:** _SendCopilotMessageRequest_
  - Contains:
    - `prompt` (string): The prompt/message to send
    - `session_id` (string, optional): Session to reuse or resume
    - `model` (string, optional): Model override (first call or resume)
    - `reasoning_effort` (string, optional): Reasoning effort (`low`, `medium`, `high`)
    - `system_message` (string, optional): Custom system message appended to the default
    - `mode` (string, optional): Agent mode (`autopilot`, `interactive`, `plan`)
    - `debug` (bool, optional): Enable debug logging
    - `headless` (bool, optional): Set to true for headless mode (suppresses console output)
- **Response:** _SendCopilotMessageResponse_
  - Contains:
    - `session_id` (string): Session ID â€” use in subsequent calls to reuse the session
    - `usage` (_CopilotUsageMetrics_): Usage metrics for this message turn
    - `file_changes` (repeated _CopilotFileChange_): Files changed during this message turn

#### GetUsageMetrics

Returns cumulative usage metrics cached for a session.

- **Request:** _GetCopilotUsageMetricsRequest_
  - Contains:
    - `session_id` (string): Session to get metrics for
- **Response:** _GetCopilotUsageMetricsResponse_
  - Contains **CopilotUsageMetrics**:
    - `model` (string): Model used
    - `input_tokens` (double): Total input tokens consumed
    - `output_tokens` (double): Total output tokens consumed
    - `total_tokens` (double): Sum of input + output tokens
    - `billing_rate` (double, deprecated): Legacy per-request cost multiplier; use `ai_credits` instead
    - `premium_requests` (double, deprecated): Legacy premium request count; use `ai_credits` instead
    - `ai_credits` (double): Total AI credits consumed
    - `duration_ms` (double): Total API duration in milliseconds

#### GetFileChanges

Returns files created, modified, or deleted during a session.

- **Request:** _GetCopilotFileChangesRequest_
  - Contains:
    - `session_id` (string): Session to get file changes for
- **Response:** _GetCopilotFileChangesResponse_
  - Contains a list of **CopilotFileChange**:
    - `path` (string): File path (relative to working directory)
    - `change_type` (_CopilotFileChangeType_): One of `CREATED`, `MODIFIED`, `DELETED`

#### StopSession

Stops and cleans up a Copilot agent session.

- **Request:** _StopCopilotSessionRequest_
  - Contains:
    - `session_id` (string): Session to stop
- **Response:** _EmptyResponse_

#### GetMessages

Returns the session event log from the Copilot SDK. Each event contains a type, timestamp, and dynamic data as a `google.protobuf.Struct`.

- **Request:** _GetCopilotMessagesRequest_
  - Contains:
    - `session_id` (string): Session to get messages for
- **Response:** _GetCopilotMessagesResponse_
  - Contains a list of **CopilotSessionEvent**:
    - `type` (string): Event type (e.g., `assistant.message`, `tool.execution_complete`)
    - `timestamp` (string): ISO 8601 timestamp
    - `data` (google.protobuf.Struct): Full event data as a dynamic struct

**Example Usage (Go):**

Import `github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta`
as `v1beta` for the preview request and response types used below.

```go
ctx := azdext.WithAccessToken(cmd.Context())
azdClient, err := azdext.NewAzdClient()
if err != nil {
    return fmt.Errorf("failed to create azd client: %w", err)
}
defer azdClient.Close()

copilot := azdClient.Copilot()

// Copilot request and response messages are in the preview v1beta contract package.
// Optional: warm up the client and resolve configuration
initResp, err := copilot.Initialize(ctx, &v1beta.InitializeCopilotRequest{
    Model:           "gpt-4o",
    ReasoningEffort: "medium",
})
if err != nil {
    return fmt.Errorf("failed to initialize copilot: %w", err)
}
fmt.Printf("Model: %s, Reasoning: %s\n", initResp.Model, initResp.ReasoningEffort)

// Send the first message â€” creates a new session
sendResp, err := copilot.SendMessage(ctx, &v1beta.SendCopilotMessageRequest{
    Prompt:          "Add a health check endpoint to the API",
    Mode:            "autopilot",
    Headless:        true,
    SystemMessage:   "You are an expert Go developer.",
})
if err != nil {
    return fmt.Errorf("failed to send message: %w", err)
}

// Capture the session ID for subsequent calls
sessionID := sendResp.SessionId

// Send a follow-up message in the same session
followUp, err := copilot.SendMessage(ctx, &v1beta.SendCopilotMessageRequest{
    Prompt:    "Now add tests for the health check endpoint",
    SessionId: sessionID,
})
if err != nil {
    return fmt.Errorf("failed to send follow-up: %w", err)
}
fmt.Printf("Turn usage: %.0f tokens\n", followUp.Usage.TotalTokens)

// Retrieve cumulative metrics
metricsResp, err := copilot.GetUsageMetrics(ctx, &v1beta.GetCopilotUsageMetricsRequest{
    SessionId: sessionID,
})
if err != nil {
    return fmt.Errorf("failed to get metrics: %w", err)
}
fmt.Printf("Total tokens: %.0f, AI credits: %.2f AIC\n",
  metricsResp.Usage.TotalTokens, metricsResp.Usage.AiCredits)

// Retrieve file changes
changesResp, err := copilot.GetFileChanges(ctx, &v1beta.GetCopilotFileChangesRequest{
    SessionId: sessionID,
})
if err != nil {
    return fmt.Errorf("failed to get file changes: %w", err)
}
for _, change := range changesResp.FileChanges {
    fmt.Printf("  %s: %s\n", change.ChangeType, change.Path)
}

// Clean up the session
_, err = copilot.StopSession(ctx, &v1beta.StopCopilotSessionRequest{
    SessionId: sessionID,
})
if err != nil {
    return fmt.Errorf("failed to stop session: %w", err)
}
```

**Use Cases:**

- Automate code generation or refactoring tasks within an extension workflow
- Build interactive AI-assisted tools powered by Copilot
- Track token consumption and file modifications during AI-driven operations
- Resume previous sessions for iterative, multi-step tasks
