terraform {
  required_version = ">= 1.11.0, < 2.0.0"

  required_providers {
    azurerm = {
      source  = "hashicorp/azurerm"
      version = "~> 4.0"
    }
    azapi = {
      source  = "Azure/azapi"
      version = "~> 2.7"
    }
  }
}

locals {
  provider_tenant_id = var.tenant_id == "" ? null : var.tenant_id
}

provider "azurerm" {
  subscription_id = var.subscription_id
  tenant_id       = local.provider_tenant_id
  features {}
}

provider "azapi" {
  subscription_id = var.subscription_id
  tenant_id       = local.provider_tenant_id
}

provider "azurerm" {
  alias                           = "aks"
  subscription_id                 = local.aks_subscription_id
  tenant_id                       = local.provider_tenant_id
  resource_provider_registrations = "none"
  features {}
}

provider "azapi" {
  alias           = "aks"
  subscription_id = local.aks_subscription_id
  tenant_id       = local.provider_tenant_id
}
