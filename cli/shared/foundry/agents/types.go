// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package agents

import "strings"

const (
	// KindHosted is a hosted agent.
	KindHosted = "hosted"
	// KindPrompt is a prompt agent.
	KindPrompt = "prompt"
	// KindVoice is a voice agent.
	KindVoice = "voice"
	// KindWorkflow is a workflow agent.
	KindWorkflow = "workflow"
	// DigitalWorkerTypeM365 identifies a Microsoft 365 Digital Worker.
	DigitalWorkerTypeM365 = "m365"
)

// Agent is the agent metadata needed for safe teardown. Other response fields
// are ignored so customer-authored instructions and definitions are not retained.
type Agent struct {
	ID                 string              `json:"id"`
	Name               string              `json:"name"`
	State              string              `json:"state,omitempty"`
	Kind               string              `json:"kind,omitempty"`
	DigitalWorkerType  string              `json:"digital_worker_type,omitempty"`
	InstanceIdentity   *Identity           `json:"instance_identity,omitempty"`
	Blueprint          *Identity           `json:"blueprint,omitempty"`
	BlueprintReference *BlueprintReference `json:"blueprint_reference,omitempty"`
	Versions           Versions            `json:"versions"`
}

// Versions contains the latest version metadata returned with an agent.
type Versions struct {
	Latest Version `json:"latest"`
}

// Version holds only the fields used to classify an agent for teardown.
type Version struct {
	Definition         Definition          `json:"definition"`
	DigitalWorkerType  string              `json:"digital_worker_type,omitempty"`
	InstanceIdentity   *Identity           `json:"instance_identity,omitempty"`
	Blueprint          *Identity           `json:"blueprint,omitempty"`
	BlueprintReference *BlueprintReference `json:"blueprint_reference,omitempty"`
}

// Definition holds the agent kind; other definition fields are ignored.
type Definition struct {
	Kind string `json:"kind,omitempty"`
}

// Identity identifies an Entra instance identity or blueprint.
type Identity struct {
	ClientID    string `json:"client_id,omitempty"`
	PrincipalID string `json:"principal_id,omitempty"`
}

// BlueprintReference describes the blueprint backing an agent.
type BlueprintReference struct {
	Type        string `json:"type,omitempty"`
	BlueprintID string `json:"blueprint_id,omitempty"`
}

// EffectiveKind returns the latest definition kind, falling back to the
// top-level kind when the service does not return a latest definition.
func (a Agent) EffectiveKind() string {
	if kind := strings.TrimSpace(a.Versions.Latest.Definition.Kind); kind != "" {
		return kind
	}
	return strings.TrimSpace(a.Kind)
}

// IsDigitalWorker reports whether either agent or latest-version metadata
// identifies a Digital Worker. An empty field on a list response is not proof
// that an agent is not a Digital Worker; use Get with IncludeDigitalWorker.
func (a Agent) IsDigitalWorker() bool {
	return strings.TrimSpace(a.DigitalWorkerType) != "" || strings.TrimSpace(a.Versions.Latest.DigitalWorkerType) != ""
}

// GetOptions controls which optional agent metadata is requested.
type GetOptions struct {
	IncludeDigitalWorker bool
}

// ListOptions selects one page of agents. After is an opaque value from LastID.
// Limit accepts 1 to 100; zero uses the service default.
type ListOptions struct {
	Kind  string
	Limit int
	After string
}

// Page is one service page. HasMore must be checked before using LastID.
type Page struct {
	Data    []Agent
	FirstID string
	LastID  string
	HasMore bool
}

// DeleteResult is the service's acknowledgement that an agent was deleted.
type DeleteResult struct {
	Object  string `json:"object"`
	Name    string `json:"name"`
	Deleted bool   `json:"deleted"`
}

// DeletionOrder returns a new slice with voice agents first, preserving the
// original order within each group. It does not delete anything.
func DeletionOrder(agents []Agent) []Agent {
	if agents == nil {
		return nil
	}
	ordered := make([]Agent, 0, len(agents))
	for _, agent := range agents {
		if strings.EqualFold(agent.EffectiveKind(), KindVoice) {
			ordered = append(ordered, agent)
		}
	}
	for _, agent := range agents {
		if !strings.EqualFold(agent.EffectiveKind(), KindVoice) {
			ordered = append(ordered, agent)
		}
	}
	return ordered
}
