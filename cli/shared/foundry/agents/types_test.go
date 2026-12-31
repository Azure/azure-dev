// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package agents

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAgentEffectiveKindAndDigitalWorker(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		agent  Agent
		kind   string
		worker bool
	}{
		{name: "no metadata"},
		{name: "top level", agent: Agent{Kind: KindHosted}, kind: KindHosted},
		{name: "latest", agent: Agent{Versions: Versions{Latest: Version{Definition: Definition{Kind: KindVoice}}}},
			kind: KindVoice},
		{name: "latest wins", agent: Agent{Kind: KindHosted,
			Versions: Versions{Latest: Version{Definition: Definition{Kind: KindWorkflow}}}}, kind: KindWorkflow},
		{name: "agent Digital Worker", agent: Agent{DigitalWorkerType: DigitalWorkerTypeM365}, worker: true},
		{name: "version Digital Worker", agent: Agent{
			Versions: Versions{Latest: Version{DigitalWorkerType: DigitalWorkerTypeM365}}}, worker: true},
		{name: "future Digital Worker", agent: Agent{DigitalWorkerType: "future"}, worker: true},
		{name: "whitespace is absent", agent: Agent{Kind: " ", DigitalWorkerType: " ",
			Versions: Versions{Latest: Version{DigitalWorkerType: " "}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.kind, tc.agent.EffectiveKind())
			require.Equal(t, tc.worker, tc.agent.IsDigitalWorker())
		})
	}
}

func TestDeletionOrderPlacesVoiceFirstWithoutMutatingInput(t *testing.T) {
	t.Parallel()

	agents := []Agent{
		{Name: "hosted", Kind: KindHosted},
		{Name: "voice-latest", Versions: Versions{Latest: Version{Definition: Definition{Kind: KindVoice}}}},
		{Name: "prompt", Kind: KindPrompt},
		{Name: "voice-top", Kind: KindVoice},
		{Name: "workflow", Kind: KindWorkflow},
		{Name: "unknown"},
	}
	original := append([]Agent(nil), agents...)
	ordered := DeletionOrder(agents)
	require.Equal(t, []string{"voice-latest", "voice-top", "hosted", "prompt", "workflow", "unknown"},
		[]string{ordered[0].Name, ordered[1].Name, ordered[2].Name, ordered[3].Name, ordered[4].Name, ordered[5].Name})
	require.Equal(t, original, agents)
	ordered[0].Name = "changed"
	require.Equal(t, "voice-latest", agents[1].Name)
	require.Nil(t, DeletionOrder(nil))
	require.Empty(t, DeletionOrder([]Agent{}))
}
