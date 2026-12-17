// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package preflight

import (
	"encoding/json"
	"regexp"
)

const (
	// Target and WeightType are the only supported preflight offering and weight type.
	Target     = "managed-compute"
	WeightType = "FullWeight"

	fullCapture   = "full"
	headerCapture = "prefixAndHeader"
)

var registryModelID = regexp.MustCompile(`^azureml://registries/[^/?#%\\\s]+/models/[^/?#%\\\s]+/(versions|labels)/[^/?#%\\\s]+$`)

// IsRegistryModelID checks the shape of a registry model version or label reference.
func IsRegistryModelID(value string, concrete bool) bool {
	match := registryModelID.FindStringSubmatch(value)
	return match != nil && (!concrete || match[1] == "versions")
}

// PrepareRequest identifies the claimed base and available tokenizer filenames.
type PrepareRequest struct {
	Target                  string   `json:"target"`
	WeightType              string   `json:"weightType"`
	BaseModel               string   `json:"baseModel"`
	AvailableTokenizerFiles []string `json:"availableTokenizerFiles"`
}

// PrepareResponse identifies the pinned base and requested tokenizer evidence.
type PrepareResponse struct {
	Ready             *bool                 `json:"ready"`
	ResolvedBase      string                `json:"resolvedBase"`
	Reason            string                `json:"reason"`
	TokenizerEvidence []EvidenceInstruction `json:"tokenizerEvidence"`
}

// EvidenceInstruction identifies a tokenizer file and its capture mode.
type EvidenceInstruction struct {
	Path    string `json:"path"`
	Capture string `json:"capture"`
}

// AssessResponse reports the assessment or why it could not be made.
type AssessResponse struct {
	Assessed        *bool            `json:"assessed"`
	Reason          string           `json:"reason"`
	Result          json.RawMessage  `json:"result"`
	ArtifactProfile *ArtifactProfile `json:"artifactProfile,omitempty"`
}

// ArtifactProfile describes the artifact classification returned by the service.
type ArtifactProfile struct {
	Category string   `json:"category"`
	Signals  []string `json:"signals"`
}

type inventoryItem struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"sizeBytes"`
}

type evidenceItem struct {
	Path    string `json:"path"`
	Part    string `json:"part"`
	Capture string `json:"capture"`
}

type manifest struct {
	Target       string          `json:"target"`
	WeightType   string          `json:"weightType"`
	ResolvedBase string          `json:"resolvedBase"`
	Inventory    []inventoryItem `json:"inventory"`
	Evidence     []evidenceItem  `json:"evidence"`
}
