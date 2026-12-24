# cspell:ignore Kata australiacentral australiasoutheast azurelinux brazilsoutheast canadaeast francesouth germanynorth katagen koreasouth kubelet kubeletidentity northcentralus norwaywest southafricawest southindia swedensouth switzerlandwest systemassigned taiwannorth taiwannorthwest uaecentral ukwest userassigned westcentralus westindia
# Read-only AKS validation and the default supporting resources for existing-AKS hosting.

locals {
  aks_resource_id_parts = split("/", trim(var.agent_hosting.cluster_resource_id, "/"))
  aks_subscription_id   = local.aks_resource_id_parts[1]
  aks_resource_group    = local.aks_resource_id_parts[3]

  aks_cluster        = data.azapi_resource.aks_cluster.output
  kubernetes_version = try(coalesce(local.aks_cluster.kubernetes_version, ""), "")
  kubernetes_parts   = try([for part in split(".", local.kubernetes_version) : tonumber(part)], [])
  kubernetes_supported = length(local.kubernetes_parts) >= 2 && length(local.kubernetes_parts) <= 3 && try(
    local.kubernetes_parts[0] > 1 ||
    (local.kubernetes_parts[0] == 1 && local.kubernetes_parts[1] >= 31),
    false,
  )
  network_plugin        = lower(try(coalesce(local.aks_cluster.network_plugin, ""), ""))
  network_plugin_mode   = lower(try(coalesce(local.aks_cluster.network_plugin_mode, ""), ""))
  network_policy        = lower(try(coalesce(local.aks_cluster.network_policy, ""), ""))
  network_dataplane     = lower(try(coalesce(local.aks_cluster.network_dataplane, ""), ""))
  cluster_pool_profiles = try(local.aks_cluster.agent_pool_profiles, [])
  cluster_uses_pod_subnets = length(local.cluster_pool_profiles) > 0 && alltrue([
    for pool in local.cluster_pool_profiles : length(trimspace(try(coalesce(pool.pod_subnet_id, ""), ""))) > 0
  ])
  kubelet_object_id = trimspace(try(coalesce(local.aks_cluster.kubelet_object_id, ""), ""))

  agent_pools = [for pool in try(data.azapi_resource_list.aks_agent_pools.output.pools, []) : {
    mode               = lower(try(coalesce(pool.mode, ""), ""))
    os_sku             = lower(try(coalesce(pool.os_sku, ""), ""))
    workload_runtime   = try(coalesce(pool.workload_runtime, ""), "")
    node_count         = try(tonumber(pool.node_count), 0)
    node_image_version = try(coalesce(pool.node_image_version, ""), "")
    node_image_parts = try([for part in regex(
      "^AKSAzureLinux-V3katagen2-([0-9]+)\\.([0-9]+)\\.([0-9]+)$",
      try(coalesce(pool.node_image_version, ""), ""),
    ) : tonumber(part)], [])
    sandbox_label = try(coalesce(pool.node_labels["agents.ai.azure.com/sandbox-node"], ""), "")
  }]
  system_pools = [for pool in local.agent_pools : pool if pool.mode == "system"]
  user_pool_config_candidates = [for pool in local.agent_pools : pool if(
    pool.mode == "user" &&
    contains(["azurelinux", "azurelinux3"], pool.os_sku) &&
    pool.workload_runtime == "KataVmIsolation" &&
    pool.node_count >= 1
  )]
  user_pool_image_candidates = [for pool in local.user_pool_config_candidates : pool if(
    length(pool.node_image_parts) == 3 && try(
      pool.node_image_parts[0] > 202608 ||
      (pool.node_image_parts[0] == 202608 && pool.node_image_parts[1] > 14) ||
      (pool.node_image_parts[0] == 202608 && pool.node_image_parts[1] == 14 && pool.node_image_parts[2] >= 0),
      false,
    )
  )]
  eligible_user_pools = [
    for pool in local.user_pool_image_candidates : pool if pool.sandbox_label == "true"
  ]

  storage_zrs_unsupported_regions = toset([
    "australiacentral",
    "australiacentral2",
    "australiasoutheast",
    "brazilsoutheast",
    "canadaeast",
    "francesouth",
    "germanynorth",
    "koreasouth",
    "northcentralus",
    "norwaywest",
    "southafricawest",
    "southindia",
    "swedensouth",
    "switzerlandwest",
    "taiwannorth",
    "taiwannorthwest",
    "uaecentral",
    "ukwest",
    "westcentralus",
    "westindia",
    "westus",
  ])

  storage_account_name   = "st${local.resource_token}"
  hosting_identity_name  = "cog-${local.resource_token}-hosting-mi"
  workload_identity_name = "cog-${local.resource_token}-workload-mi"

  reader_role_definition_id                = "/subscriptions/${local.aks_subscription_id}/providers/Microsoft.Authorization/roleDefinitions/acdd72a7-3385-48ef-bd42-f606fba81ae7"
  extension_contributor_role_definition_id = "/subscriptions/${local.aks_subscription_id}/providers/Microsoft.Authorization/roleDefinitions/85cb6faf-e071-4c9b-8136-154b5a04f717"
  blob_contributor_role_definition_id      = "/subscriptions/${var.subscription_id}/providers/Microsoft.Authorization/roleDefinitions/ba92f5b4-2d11-453d-a403-e96b0029c9fe"
}

data "azurerm_subscription" "aks" {
  provider        = azurerm.aks
  subscription_id = local.aks_subscription_id
}

data "azurerm_subscription" "foundry" {
  subscription_id = var.subscription_id
}

data "azapi_resource" "aks_cluster" {
  provider    = azapi.aks
  type        = "Microsoft.ContainerService/managedClusters@2026-07-01"
  resource_id = var.agent_hosting.cluster_resource_id
  response_export_values = {
    sku_name            = "sku.name"
    identity_type       = "identity.type"
    kubernetes_version  = "properties.currentKubernetesVersion"
    network_plugin      = "properties.networkProfile.networkPlugin"
    network_plugin_mode = "properties.networkProfile.networkPluginMode"
    network_policy      = "properties.networkProfile.networkPolicy"
    network_dataplane   = "properties.networkProfile.networkDataplane"
    kubelet_object_id   = "properties.identityProfile.kubeletidentity.objectId"
    oidc_enabled        = "properties.oidcIssuerProfile.enabled"
    oidc_issuer_url     = "properties.oidcIssuerProfile.issuerURL"
    workload_enabled    = "properties.securityProfile.workloadIdentity.enabled"
    agent_pool_profiles = "properties.agentPoolProfiles[].{pod_subnet_id: podSubnetID}"
  }
}

data "azapi_resource_list" "aks_agent_pools" {
  provider  = azapi.aks
  type      = "Microsoft.ContainerService/managedClusters/agentPools@2026-07-01"
  parent_id = var.agent_hosting.cluster_resource_id
  response_export_values = {
    pools = "value[].{mode: properties.mode, os_sku: properties.osSKU, workload_runtime: properties.workloadRuntime, node_count: properties.count, node_image_version: properties.nodeImageVersion, node_labels: properties.nodeLabels}"
  }
}

resource "terraform_data" "aks_prerequisites" {
  input = var.agent_hosting.cluster_resource_id

  lifecycle {
    precondition {
      condition     = lower(try(coalesce(local.aks_cluster.sku_name, ""), "")) == "base"
      error_message = "AKS must use the Base SKU name. Review https://aka.ms/byo-aks-onboarding-prerequisites."
    }
    precondition {
      condition     = local.kubernetes_supported
      error_message = "AKS Kubernetes version must be at least 1.31. Review https://aka.ms/byo-aks-onboarding-prerequisites."
    }
    precondition {
      condition = local.network_plugin == "azure" && (
        local.network_plugin_mode == "overlay" || local.cluster_uses_pod_subnets
      )
      error_message = "AKS must use Azure CNI Overlay or a pod subnet on every cluster agent pool profile. Review https://aka.ms/byo-aks-onboarding-prerequisites."
    }
    precondition {
      condition = (
        contains(["azure", "calico"], local.network_policy) ||
        local.network_dataplane == "cilium" && contains(["", "cilium"], local.network_policy)
      )
      error_message = "AKS must use a supported Azure, Calico, or Cilium network policy. Review https://aka.ms/byo-aks-onboarding-prerequisites."
    }
    precondition {
      condition = (
        contains(
          ["systemassigned", "userassigned", "systemassigned, userassigned"],
          lower(try(coalesce(local.aks_cluster.identity_type, ""), "")),
        ) &&
        local.kubelet_object_id != ""
      )
      error_message = "AKS must use managed identity and expose a kubelet identity object ID. Review https://aka.ms/byo-aks-onboarding-prerequisites."
    }
    precondition {
      condition = (
        try(local.aks_cluster.oidc_enabled, false) == true &&
        length(trimspace(try(coalesce(local.aks_cluster.oidc_issuer_url, ""), ""))) > 0
      )
      error_message = "AKS must enable OIDC and expose a nonempty issuer URL. Review https://aka.ms/byo-aks-onboarding-prerequisites."
    }
    precondition {
      condition     = try(local.aks_cluster.workload_enabled, false) == true
      error_message = "AKS must enable workload identity. Review https://aka.ms/byo-aks-onboarding-prerequisites."
    }
    precondition {
      condition     = length(local.system_pools) > 0
      error_message = "AKS must contain a System node pool. Review https://aka.ms/byo-aks-onboarding-prerequisites."
    }
    precondition {
      condition     = length(local.user_pool_config_candidates) > 0
      error_message = "AKS must contain one User pool with Azure Linux, KataVmIsolation, and at least one node. Review https://aka.ms/byo-aks-onboarding-prerequisites."
    }
    precondition {
      condition     = length(local.user_pool_image_candidates) > 0
      error_message = "The qualifying AKS User pool image must be at least AKSAzureLinux-V3katagen2-202608.14.0. Review https://aka.ms/byo-aks-onboarding-prerequisites."
    }
    precondition {
      condition     = length(local.eligible_user_pools) > 0
      error_message = "The same qualifying AKS User pool must set agents.ai.azure.com/sandbox-node=true. Review https://aka.ms/byo-aks-onboarding-prerequisites."
    }
    precondition {
      condition     = lower(data.azurerm_subscription.aks.tenant_id) == lower(data.azurerm_subscription.foundry.tenant_id)
      error_message = "The AKS and Foundry subscriptions must belong to the same Microsoft Entra tenant."
    }
    precondition {
      condition = !(
        lower(local.aks_subscription_id) == lower(var.subscription_id) &&
        lower(local.aks_resource_group) == lower(local.resource_group_name)
      )
      error_message = "The external AKS cluster cannot share the Terraform-managed Foundry resource group."
    }
  }
}

resource "azurerm_user_assigned_identity" "hosting" {
  name                = local.hosting_identity_name
  resource_group_name = azurerm_resource_group.this.name
  location            = azurerm_resource_group.this.location
  tags                = var.tags
}

resource "azurerm_user_assigned_identity" "workload" {
  name                = local.workload_identity_name
  resource_group_name = azurerm_resource_group.this.name
  location            = azurerm_resource_group.this.location
  tags                = var.tags
}

resource "azapi_resource" "hosting_storage" {
  type      = "Microsoft.Storage/storageAccounts@2023-05-01"
  name      = local.storage_account_name
  parent_id = azurerm_resource_group.this.id
  location  = azurerm_resource_group.this.location
  tags      = var.tags
  body = {
    kind = "StorageV2"
    sku = {
      name = contains(local.storage_zrs_unsupported_regions, lower(var.location)) ? "Standard_LRS" : "Standard_ZRS"
    }
    properties = {
      accessTier               = "Hot"
      isHnsEnabled             = false
      publicNetworkAccess      = "Enabled"
      networkAcls              = { defaultAction = "Allow" }
      minimumTlsVersion        = "TLS1_2"
      supportsHttpsTrafficOnly = true
      allowBlobPublicAccess    = false
      allowSharedKeyAccess     = false
    }
  }
}

data "azurerm_role_definition" "federation" {
  name  = "Managed Identity Federated Identity Credential Contributor"
  scope = "/subscriptions/${var.subscription_id}"
}

resource "azurerm_role_assignment" "hosting_aks_reader" {
  provider           = azurerm.aks
  name               = uuidv5("url", lower(join("|", [var.agent_hosting.cluster_resource_id, azurerm_user_assigned_identity.hosting.principal_id, local.reader_role_definition_id])))
  scope              = var.agent_hosting.cluster_resource_id
  role_definition_id = local.reader_role_definition_id
  principal_id       = azurerm_user_assigned_identity.hosting.principal_id
  principal_type     = "ServicePrincipal"
}

resource "azurerm_role_assignment" "hosting_aks_extension_contributor" {
  provider           = azurerm.aks
  name               = uuidv5("url", lower(join("|", [var.agent_hosting.cluster_resource_id, azurerm_user_assigned_identity.hosting.principal_id, local.extension_contributor_role_definition_id])))
  scope              = var.agent_hosting.cluster_resource_id
  role_definition_id = local.extension_contributor_role_definition_id
  principal_id       = azurerm_user_assigned_identity.hosting.principal_id
  principal_type     = "ServicePrincipal"
}

resource "azurerm_role_assignment" "hosting_federation" {
  name               = uuidv5("url", lower(join("|", [azurerm_user_assigned_identity.workload.id, azurerm_user_assigned_identity.hosting.principal_id, data.azurerm_role_definition.federation.id])))
  scope              = azurerm_user_assigned_identity.workload.id
  role_definition_id = data.azurerm_role_definition.federation.id
  principal_id       = azurerm_user_assigned_identity.hosting.principal_id
  principal_type     = "ServicePrincipal"
}

resource "azurerm_role_assignment" "workload_storage_blob" {
  name               = uuidv5("url", lower(join("|", [azapi_resource.hosting_storage.id, azurerm_user_assigned_identity.workload.principal_id, local.blob_contributor_role_definition_id])))
  scope              = azapi_resource.hosting_storage.id
  role_definition_id = local.blob_contributor_role_definition_id
  principal_id       = azurerm_user_assigned_identity.workload.principal_id
  principal_type     = "ServicePrincipal"
}
