// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package agent_api

// HostedEgressPolicy configures credential delivery outside a hosted sandbox.
// Network permissions remain on the attached RAI policy.
type HostedEgressPolicy struct {
	CredentialRules []CredentialRule `json:"credential_rules,omitzero"`
}

const InlineEgressModeUnsupportedMessage = "egressPolicy.mode (egress_policy.mode) is no longer supported. " +
	"Remove it and configure enforcement in the RAI policy referenced by policies[].raiPolicyName " +
	"(rai_config.rai_policy_name)."

// CredentialRule selects an agent identity token and its permitted destinations.
type CredentialRule struct {
	Name         string                  `json:"name" yaml:"name"`
	Type         string                  `json:"type" yaml:"type"`
	Resource     string                  `json:"resource,omitempty" yaml:"resource,omitempty"`
	Identity     string                  `json:"identity" yaml:"identity"`
	Mode         string                  `json:"mode" yaml:"mode"`
	Destinations []CredentialDestination `json:"destinations,omitempty" yaml:"destinations,omitempty"`
}

// CredentialDestination describes where a credential may be attached.
type CredentialDestination struct {
	Match   []CredentialMatch  `json:"match" yaml:"match"`
	Headers []CredentialHeader `json:"headers,omitempty" yaml:"headers,omitempty"`
	Inject  *bool              `json:"inject,omitempty" yaml:"inject,omitempty"`
}

// CredentialMatch selects HTTPS destinations; the service validates matching semantics.
type CredentialMatch struct {
	Host    string   `json:"host" yaml:"host"`
	Path    string   `json:"path,omitempty" yaml:"path,omitempty"`
	Methods []string `json:"methods,omitempty" yaml:"methods,omitempty"`
}

// CredentialHeader describes how the platform formats the injected token.
type CredentialHeader struct {
	Name   string `json:"name,omitempty" yaml:"name,omitempty"`
	Type   string `json:"type,omitempty" yaml:"type,omitempty"`
	Format string `json:"format,omitempty" yaml:"format,omitempty"`
}
