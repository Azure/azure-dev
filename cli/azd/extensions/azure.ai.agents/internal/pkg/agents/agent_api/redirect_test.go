// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package agent_api

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"azureaiagent/internal/pkg/recordproxy"
	"github.com/stretchr/testify/require"
)

func TestAgentPipelineDoesNotFollowRedirectWithRecordProxy(t *testing.T) {
	var forwarded atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forwarded.Add(1) }))
	defer target.Close()
	var initial atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		initial.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing initial bearer token")
		}
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer origin.Close()
	original := recordproxy.Transport
	recordproxy.Transport = origin.Client().Transport
	t.Cleanup(func() { recordproxy.Transport = original })
	client := NewAgentClient(origin.URL, fakeCredential{})
	_, err := client.GetAgent(t.Context(), "agent", "v1", false)
	require.Error(t, err)
	require.EqualValues(t, 1, initial.Load())
	require.Zero(t, forwarded.Load())
}

func TestSessionLogStreamDoesNotFollowRedirect(t *testing.T) {
	var forwarded atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forwarded.Add(1) }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-ms-user-identity") != "test-user" {
			t.Error("missing initial user identity")
		}
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer origin.Close()
	client := &AgentClient{endpoint: origin.URL, credential: fakeCredential{}}
	_, err := client.GetAgentSessionLogStream(t.Context(), "agent", "session", "v1", "console", 1, false,
		&SessionRequestOptions{UserIdentity: "test-user"})
	require.Error(t, err)
	require.Zero(t, forwarded.Load())
}
