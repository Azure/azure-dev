// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore BYOAKSV
package synthesis

import "bytes"

const (
	// FoundryTerraformMarker is the generated Terraform module marker file.
	FoundryTerraformMarker = ".azd-foundry"
	// FoundryTerraformV1 identifies the ordinary Foundry Terraform module.
	FoundryTerraformV1 = "terraform-v1\n"
	// FoundryTerraformBYOAKSV1 identifies the existing-AKS Terraform module.
	FoundryTerraformBYOAKSV1 = "terraform-byo-aks-v1\n"
	// FoundryBicepV1 identifies generated Foundry Bicep infrastructure.
	FoundryBicepV1 = "bicep-v1\n"
)

// IsFoundryTerraformMarker reports whether marker exactly matches one of the
// supported versions after normalizing Windows line endings.
func IsFoundryTerraformMarker(marker []byte, versions ...string) bool {
	marker = bytes.ReplaceAll(marker, []byte("\r\n"), []byte("\n"))
	for _, version := range versions {
		if bytes.Equal(marker, []byte(version)) {
			return true
		}
	}
	return false
}
