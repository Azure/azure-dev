variable "subscription_id" {
  description = "Azure subscription id for the Foundry resources."
  type        = string
}

variable "tenant_id" {
  description = "Microsoft Entra tenant shared by the Foundry and AKS subscriptions."
  type        = string
}

variable "location" {
  description = "Azure region for all managed resources."
  type        = string
}

variable "resource_group_name" {
  description = "Name of the dedicated resource group to create for Foundry resources."
  type        = string
}

variable "environment_name" {
  description = "azd environment name. Used to tag resources and derive default names."
  type        = string
}

variable "tags" {
  description = "Tags applied to all managed resources."
  type        = map(string)
  default     = {}
}

variable "resource_token_salt" {
  description = "Optional salt to vary resource names across re-provisions."
  type        = string
  default     = ""
}

variable "foundry_project_name" {
  description = "Foundry project name (3-32 alphanumeric/hyphen chars). When empty, derived from environment_name."
  type        = string
  default     = ""

  validation {
    condition     = var.foundry_project_name == "" || can(regex("^[a-zA-Z0-9-]{3,32}$", var.foundry_project_name))
    error_message = "foundry_project_name must be empty or 3-32 alphanumeric/hyphen characters."
  }
}

variable "agent_hosting" {
  description = "Existing AKS cluster used to host Foundry agents."
  type = object({
    cluster_resource_id = string
  })

  validation {
    condition = can(regex(
      "(?i)^/subscriptions/[^/]+/resourceGroups/[^/]+/providers/Microsoft\\.ContainerService/managedClusters/[^/]+$",
      var.agent_hosting.cluster_resource_id,
    ))
    error_message = "agent_hosting.cluster_resource_id must be a complete Microsoft.ContainerService/managedClusters resource ID."
  }
}

variable "deployments" {
  description = "Model deployments to provision on the Foundry account."
  type = list(object({
    name = string
    model = object({
      name    = string
      format  = string
      version = string
    })
    sku = object({
      name     = string
      capacity = number
    })
  }))
  default = []
}
