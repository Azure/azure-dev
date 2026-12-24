# Foundry account, model deployments, and project for existing-AKS hosting.

locals {
  resource_group_name = (
    var.resource_group_name != "" ? var.resource_group_name : "rg-${local.derived_rg_suffix}"
  )
  derived_rg_suffix = trimsuffix(
    substr(trim(coalesce(var.environment_name, "env"), "-."), 0, 87),
    "-",
  )

  resource_token = substr(sha1(join("-", compact([
    var.subscription_id,
    local.resource_group_name,
    var.location,
    var.resource_token_salt,
  ]))), 0, 13)

  foundry_account_name = "aks-cog-${local.resource_token}"

  foundry_project_name = (
    var.foundry_project_name != "" ? var.foundry_project_name : local.derived_project_name
  )
  sanitized_env_name = trim(
    replace(lower(coalesce(var.environment_name, "")), "/[^a-z0-9-]/", "-"),
    "-",
  )
  capped_env_name = (
    length(local.sanitized_env_name) > 32
    ? substr(local.sanitized_env_name, 0, 32)
    : local.sanitized_env_name
  )
  derived_project_name = (
    length(local.capped_env_name) >= 3
    ? local.capped_env_name
    : (local.capped_env_name == "" ? "foundryproject" : "${local.capped_env_name}prj")
  )
}

resource "azurerm_resource_group" "this" {
  name       = local.resource_group_name
  location   = var.location
  tags       = var.tags
  depends_on = [terraform_data.aks_prerequisites]
}

resource "azapi_resource" "foundry_account" {
  type      = "Microsoft.CognitiveServices/accounts@2026-07-15-preview"
  name      = local.foundry_account_name
  location  = azurerm_resource_group.this.location
  parent_id = azurerm_resource_group.this.id
  tags      = var.tags

  identity {
    type         = "SystemAssigned, UserAssigned"
    identity_ids = [azurerm_user_assigned_identity.hosting.id]
  }

  body = {
    kind = "AIServices"
    sku = {
      name = "S0"
    }
    properties = {
      allowProjectManagement = true
      customSubDomainName    = local.foundry_account_name
      publicNetworkAccess    = "Enabled"
      disableLocalAuth       = true
      networkAcls = {
        defaultAction       = "Allow"
        virtualNetworkRules = []
        ipRules             = []
      }
      agentHostingConfigurations = [{
        hostingType                         = "ManagedCluster"
        name                                = "default"
        clusterResourceId                   = var.agent_hosting.cluster_resource_id
        hostingManagementIdentityResourceId = azurerm_user_assigned_identity.hosting.id
        storageAccountResourceId            = azurerm_storage_account.hosting.id
        workloadIdentityResourceId          = azurerm_user_assigned_identity.workload.id
      }]
    }
  }

  depends_on = [
    azurerm_role_assignment.hosting_aks_reader,
    azurerm_role_assignment.hosting_aks_extension_contributor,
    azurerm_role_assignment.hosting_federation,
    azurerm_role_assignment.workload_storage_blob,
  ]
}

# Locks serialize model deployment changes on one Foundry account.
resource "azapi_resource" "model" {
  for_each = { for deployment in var.deployments : deployment.name => deployment }

  type      = "Microsoft.CognitiveServices/accounts/deployments@2026-07-15-preview"
  name      = each.value.name
  parent_id = azapi_resource.foundry_account.id
  locks     = [azapi_resource.foundry_account.id]

  body = {
    properties = {
      model = each.value.model
    }
    sku = each.value.sku
  }
}

resource "azapi_resource" "project" {
  type      = "Microsoft.CognitiveServices/accounts/projects@2026-07-15-preview"
  name      = local.foundry_project_name
  location  = azurerm_resource_group.this.location
  parent_id = azapi_resource.foundry_account.id

  identity {
    type = "SystemAssigned"
  }

  body = {
    properties = {
      description = "${local.foundry_project_name} Project"
      displayName = local.foundry_project_name
    }
  }

  response_export_values = ["identity.principalId"]
  depends_on             = [azapi_resource.model]
}
