// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore BYOAKSV
package synthesis

const (
	// FoundryTerraformMarker is the generated Terraform module marker file.
	FoundryTerraformMarker = ".azd-foundry"
	// FoundryTerraformV1 identifies the ordinary Foundry Terraform module.
	FoundryTerraformV1 = "terraform-v1\n"
	// FoundryTerraformBYOAKSV1 identifies the existing-AKS Terraform module.
	FoundryTerraformBYOAKSV1 = "terraform-byo-aks-v1\n"
)
