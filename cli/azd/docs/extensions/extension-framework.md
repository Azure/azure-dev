# Extension framework

Use this page to find extension development guidance without loading the entire framework reference. For the system's design and boundaries, start with the [architecture overview](../../../../docs/architecture/extension-framework.md).

## Getting started

The `azd` extension framework is generally available (GA). See the [Azure Developer CLI extension framework is GA](https://devblogs.microsoft.com/azure-sdk/azd-extension-framework-ga/) announcement for release context. Individual extensions or capabilities might have their own preview status.

- Official Microsoft-authored extensions must be developed in a fork of the [azure/azure-dev](https://github.com/azure/azure-dev) GitHub repo.
- Our official pipelines publish each extension as its own release in this repo, separate from `azd` CLI releases.

Start with [Creating an extension](../../../../docs/guides/creating-an-extension.md) for the scaffold, build, and publishing path, or the [end-to-end walkthrough](extension-e2e-walkthrough.md) for a complete worked example.

### Related guides

| Page | Use it for |
|------|------------|
| [Managing extensions](extension-management.md) | Registry setup and source, list, show, install, uninstall, and update commands. |
| [Extension development](extension-development.md) | Supported languages, root commands, tracing, authenticated gRPC calls, and lifecycle subscriptions. |
| [Capabilities and providers](extension-capabilities.md) | Capability implementation and declaration, metadata, the host builder, and deployment preview. |
| [Building and publishing](extension-developer-workflow.md) | Developer extension commands, project layout, testing, releases, and publishing workflows. |
| [Extension manifest reference](extension-manifest.md) | Schema properties, complete examples, dependencies, packs, providers, MCP, and platform configuration. |
| [gRPC services reference](extension-grpc-services.md) | Service operations, requests, responses, streaming messages, and examples. |
| [Custom language frameworks](custom-language-frameworks.md) | Implementing language-specific restore, build, and package support. |
| [Resolution and versioning](extension-resolution-and-versioning.md) | Source resolution, constraints, compatibility, installation, caching, registries, and registry schema versions. |
| [SDK reference](extension-sdk-reference.md) | API reference for Go SDK helpers. |
| [Migration guide](extension-migration-guide.md) | Before/after migration from legacy patterns to SDK helpers. |
| [Extension style guide](extensions-style-guide.md) | Command integration, flags, and discoverability. |
| [Contract versioning](contract-versioning.md) | Stable and beta gRPC channels, generation, and compatibility. |

## Legacy section links

Existing section URLs remain valid below. Follow the link at the destination to the owning page; new links should point directly to that page.

The [former custom-language guide](extension-framework-services.md) also retains
its historical section URLs.

<!-- Keep every historical heading ID, including duplicate-generated IDs. Remove this section per https://github.com/Azure/azure-dev/issues/11185. -->

<a id="managing-extensions"></a>

[Managing Extensions](extension-management.md#managing-extensions)

<a id="extension-sources"></a><a id="official-registry"></a><a id="dev-experimental-registry"></a><a id="azd-extension-source-list"></a><a id="azd-extension-source-add-flags"></a><a id="azd-extension-source-remove-name"></a>

[Extension Sources](extension-management.md#extension-sources)

<a id="extension-management"></a><a id="azd-extension-list-flags"></a><a id="azd-extension-show-extension-id-flags"></a><a id="azd-extension-install-extension-ids-flags"></a><a id="azd-extension-uninstall-extension-ids-flags"></a><a id="azd-extension-update-extension-ids"></a>

[Extension Management](extension-management.md#extension-management)

<a id="developing-extensions"></a>

[Developing Extensions](extension-development.md#developing-extensions)

<a id="prerequisites"></a>

[Prerequisites](extension-development.md#prerequisites)

<a id="capabilities"></a><a id="event-handlers"></a><a id="command-level-follow-up-text"></a><a id="service-target-providers"></a><a id="metadata"></a><a id="complete-extension-host-builder-pattern"></a>

[Capabilities](extension-capabilities.md#capabilities)

<a id="supported-languages"></a>

[Supported Languages](extension-development.md#supported-languages)

<a id="building-a-root-command"></a><a id="per-subcommand-flag-options"></a>

[Building a Root Command](extension-development.md#building-a-root-command)

<a id="distributed-tracing"></a>

[Distributed Tracing](extension-development.md#distributed-tracing)

<a id="developer-extension"></a><a id="commands"></a>

[Developer Extension](extension-developer-workflow.md#developer-extension)

<a id="extension-structure-overview"></a><a id="go-extension-structure"></a><a id="net-extension-structure"></a><a id="python-extension-structure"></a><a id="javascript-extension-structure"></a>

[Extension Structure Overview](extension-developer-workflow.md#extension-structure-overview)

<a id="version-upgrade-path"></a><a id="version-compatibility"></a>

[Version Upgrade Path](extension-developer-workflow.md#version-upgrade-path)

<a id="github-authentication-requirements"></a>

[GitHub Authentication Requirements](extension-developer-workflow.md#github-authentication-requirements)

<a id="publishing-workflow"></a><a id="cross-platform-support"></a>

[Publishing Workflow](extension-developer-workflow.md#publishing-workflow)

<a id="troubleshooting"></a><a id="build-issues"></a><a id="release-issues"></a><a id="publishing-issues"></a>

[Troubleshooting](extension-developer-workflow.md#troubleshooting)

<a id="capabilities-1"></a><a id="current-capabilities"></a><a id="extension-commands-custom-commands"></a><a id="lifecycle-events-lifecycle-events"></a><a id="service-target-providers-service-target-provider"></a><a id="framework-service-providers-framework-service-provider"></a><a id="provisioning-providers-provisioning-provider"></a><a id="model-context-protocol-server-mcp-server"></a><a id="validation-provider-validation-provider"></a><a id="future-considerations"></a>

[Capability Reference](extension-capabilities.md#capability-reference)

<a id="infrastructure-generation-providers-infra-generation-provider-beta"></a>

[Infrastructure generation providers](extension-capabilities.md#infrastructure-generation-providers-infra-generation-provider-beta)

<a id="add-providers-add-provider-beta"></a>

[Add providers](extension-capabilities.md#add-providers-add-provider-beta)

<a id="snapshot-testing-for-extensions"></a>

[Snapshot Testing for Extensions](extension-developer-workflow.md#snapshot-testing-for-extensions)

<a id="developer-workflow"></a><a id="creating-a-new-extension"></a><a id="developing-an-extension"></a><a id="validate-release-and-publish-development-extension"></a><a id="validate-release-and-publish-official-extension"></a><a id="after-pr-has-been-merged"></a>

[Developer Workflow](extension-developer-workflow.md#developer-workflow)

<a id="extension-manifest"></a><a id="schema-properties"></a><a id="extension-capabilities"></a><a id="complete-extension-manifest-example"></a><a id="extension-dependencies"></a><a id="extension-packs"></a><a id="provider-registration"></a><a id="model-context-protocol-mcp-configuration"></a><a id="platform-specific-configuration"></a><a id="basic-extension-manifest-example"></a>

[Extension Manifest](extension-manifest.md#extension-manifest)

<a id="invoking-extension-commands"></a>

[Invoking Extension Commands](extension-development.md#invoking-extension-commands)

<a id="structured-error-reporting-custom-commands"></a><a id="go"></a><a id="other-languages"></a>

[Structured Error Reporting (Custom Commands)](extension-development.md#structured-error-reporting-custom-commands)

<a id="how-to-set-azd-access-token-on-requests"></a>

[How to set `azd` access token on requests](extension-development.md#how-to-set-azd-access-token-on-requests)

<a id="how-to-call-azd-grpc-service"></a>

[How to call `azd` gRPC service](extension-development.md#how-to-call-azd-grpc-service)

<a id="how-to-subscribe-to-lifecycle-events"></a>

[How to subscribe to lifecycle events](extension-development.md#how-to-subscribe-to-lifecycle-events)

<a id="deployment-preview"></a>

[Deployment Preview](extension-capabilities.md#deployment-preview)

<a id="developer-artifacts"></a>

[Developer Artifacts](extension-development.md#developer-artifacts)

<a id="grpc-services"></a>

[gRPC Services](extension-grpc-services.md#grpc-services)

<a id="table-of-contents"></a>

[Table of Contents](extension-grpc-services.md#table-of-contents)

<a id="project-service"></a><a id="get"></a><a id="addservice"></a><a id="getconfigsection"></a><a id="setconfigsection"></a><a id="getconfigvalue"></a><a id="setconfigvalue"></a><a id="unsetconfig"></a><a id="getserviceconfigsection"></a><a id="setserviceconfigsection"></a><a id="getserviceconfigvalue"></a><a id="setserviceconfigvalue"></a><a id="unsetserviceconfig"></a>

[Project Service](extension-grpc-services.md#project-service)

<a id="environment-service"></a><a id="getcurrent"></a><a id="list"></a><a id="get-1"></a><a id="select"></a><a id="getvalues"></a><a id="getvalue"></a><a id="setvalue"></a><a id="getconfig"></a><a id="getconfigstring"></a><a id="getconfigsection-1"></a><a id="setconfig"></a><a id="unsetconfig-1"></a>

[Environment Service](extension-grpc-services.md#environment-service)

<a id="user-config-service"></a><a id="get-2"></a><a id="getstring"></a><a id="getsection"></a><a id="set"></a><a id="unset"></a>

[User Config Service](extension-grpc-services.md#user-config-service)

<a id="deployment-service"></a><a id="getdeployment"></a><a id="getdeploymentcontext"></a>

[Deployment Service](extension-grpc-services.md#deployment-service)

<a id="prompt-service"></a><a id="promptsubscription"></a><a id="promptlocation"></a><a id="promptresourcegroup"></a><a id="confirm"></a><a id="prompt"></a><a id="select-1"></a><a id="multiselect"></a><a id="promptsubscriptionresource"></a><a id="promptresourcegroupresource"></a><a id="promptaimodel"></a><a id="promptaideployment"></a><a id="promptailocationwithquota"></a><a id="promptaimodellocationwithquota"></a>

[Prompt Service](extension-grpc-services.md#prompt-service)

<a id="ai-model-service"></a><a id="listmodels"></a><a id="resolvemodeldeployments"></a><a id="listusages"></a><a id="listlocationswithquota"></a><a id="listmodellocationswithquota"></a><a id="ai-error-reasons"></a>

[AI Model Service](extension-grpc-services.md#ai-model-service)

<a id="event-service"></a><a id="eventstream"></a><a id="message-types"></a><a id="servicecontext-and-service-event-arguments"></a>

[Event Service](extension-grpc-services.md#event-service)

<a id="container-service"></a><a id="build"></a><a id="package"></a><a id="publish"></a>

[Container Service](extension-grpc-services.md#container-service)

<a id="framework-service"></a><a id="provider-interface"></a><a id="stream"></a>

[Framework Service](extension-grpc-services.md#framework-service)

<a id="service-target-service"></a><a id="provider-interface-1"></a><a id="stream-1"></a>

[Service Target Service](extension-grpc-services.md#service-target-service)

<a id="compose-service"></a><a id="listresources"></a><a id="getresource"></a><a id="listresourcetypes"></a><a id="getresourcetype"></a><a id="addresource"></a>

[Compose Service](extension-grpc-services.md#compose-service)

<a id="workflow-service"></a><a id="run"></a>

[Workflow Service](extension-grpc-services.md#workflow-service)

<a id="account-service"></a><a id="listsubscriptions"></a><a id="lookuptenant"></a><a id="getcurrentprincipal"></a>

[Account Service](extension-grpc-services.md#account-service)

<a id="copilot-service"></a><a id="initialize"></a><a id="listsessions"></a><a id="sendmessage"></a><a id="getusagemetrics"></a><a id="getfilechanges"></a><a id="stopsession"></a><a id="getmessages"></a>

[Copilot Service](extension-grpc-services.md#copilot-service)

<a id="registry-schema-versioning"></a>

[Registry Schema Versioning](extension-resolution-and-versioning.md#registry-schema-versioning)

<a id="version-format"></a>

[Version Format](extension-resolution-and-versioning.md#version-format)

<a id="compatibility-rules"></a>

[Compatibility Rules](extension-resolution-and-versioning.md#compatibility-rules)

<a id="update-guidance"></a>

[Update Guidance](extension-resolution-and-versioning.md#update-guidance)

<a id="for-registry-authors"></a>

[For Registry Authors](extension-resolution-and-versioning.md#for-registry-authors)
