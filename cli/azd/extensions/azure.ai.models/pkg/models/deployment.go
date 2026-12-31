// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package models

// Deployment is the output view of a custom model deployment on Foundry managed compute.
type Deployment struct {
	Name                string `json:"name" table:"Name"`
	Model               string `json:"model,omitempty" table:"Model"`
	DeploymentTemplate  string `json:"deploymentTemplate,omitempty" table:"Template"`
	AcceleratorType     string `json:"acceleratorType,omitempty" table:"Accelerator"`
	SKU                 string `json:"sku,omitempty" table:"SKU"`
	Capacity            int32  `json:"capacity,omitempty" table:"Capacity"`
	ProvisioningState   string `json:"provisioningState,omitempty" table:"Status"`
	StatusMessage       string `json:"statusMessage,omitempty" table:"Status Message"`
	Endpoint            string `json:"endpoint,omitempty" table:"Endpoint"`
	ChatCompletionsPath string `json:"chatCompletionsPath,omitempty"`
	MessagesPath        string `json:"messagesPath,omitempty"`
	ID                  string `json:"id,omitempty"`
}

// DeploymentListView is the table-friendly view of a deployment in a list.
type DeploymentListView struct {
	Name              string `table:"Name"`
	Model             string `table:"Model"`
	AcceleratorType   string `table:"Accelerator"`
	SKU               string `table:"SKU"`
	Capacity          int32  `table:"Capacity"`
	ProvisioningState string `table:"Status"`
}

// ToListView converts a Deployment to its list view.
func (d *Deployment) ToListView() DeploymentListView {
	return DeploymentListView{
		Name:              d.Name,
		Model:             d.Model,
		AcceleratorType:   d.AcceleratorType,
		SKU:               d.SKU,
		Capacity:          d.Capacity,
		ProvisioningState: d.ProvisioningState,
	}
}
