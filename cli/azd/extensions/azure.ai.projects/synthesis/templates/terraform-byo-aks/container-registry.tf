# cspell:ignore kubelet
# Premium ACR for local or remote source-container builds. AKS pulls through
# its kubelet identity; the Foundry project identity is used only by the connection.

locals {
  container_registry_name     = "cr${local.resource_token}"
  acr_pull_role_definition_id = "/subscriptions/${var.subscription_id}/providers/Microsoft.Authorization/roleDefinitions/7f951dda-4ed3-4680-a7ca-43fe172d538d"
  project_principal_id        = try(azapi_resource.project.output.identity.principalId, "")
}

resource "azurerm_container_registry" "this" {
  name                = local.container_registry_name
  resource_group_name = azurerm_resource_group.this.name
  location            = azurerm_resource_group.this.location
  tags                = var.tags
  sku                 = "Premium"
  admin_enabled       = false

  identity {
    type = "SystemAssigned"
  }

  public_network_access_enabled                = true
  zone_redundancy_enabled                      = false
  azuread_authentication_as_arm_policy_enabled = false
}

resource "azurerm_role_assignment" "kubelet_acr_pull" {
  name               = uuidv5("url", lower(join("|", [azurerm_container_registry.this.id, local.kubelet_object_id, local.acr_pull_role_definition_id])))
  scope              = azurerm_container_registry.this.id
  role_definition_id = local.acr_pull_role_definition_id
  principal_id       = local.kubelet_object_id
  principal_type     = "ServicePrincipal"
}

resource "azapi_resource" "acr_connection" {
  type      = "Microsoft.CognitiveServices/accounts/projects/connections@2025-04-01-preview"
  name      = "${local.container_registry_name}-conn"
  parent_id = azapi_resource.project.id

  body = {
    properties = {
      category = "ContainerRegistry"
      target   = azurerm_container_registry.this.login_server
      authType = "ManagedIdentity"
      credentials = {
        clientId   = local.project_principal_id
        resourceId = azurerm_container_registry.this.id
      }
      isSharedToAll = false
      metadata = {
        ResourceId = azurerm_container_registry.this.id
      }
    }
  }

  depends_on = [azurerm_role_assignment.kubelet_acr_pull]
}
