// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"azureaiagent/internal/pkg/agents/agent_api"
	"github.com/stretchr/testify/require"
)

func TestConversationDoesNotFollowRedirect(t *testing.T) {
	var forwarded atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forwarded.Add(1) }))
	defer target.Close()
	var initial atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		initial.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-token" || r.Header.Get("x-ms-user-identity") != "test-user" {
			t.Error("missing initial request credentials")
		}
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer origin.Close()
	_, err := createConversation(t.Context(), origin.URL, "agent", "test-token", "v1",
		&agent_api.SessionRequestOptions{UserIdentity: "test-user"})
	require.Error(t, err)
	require.EqualValues(t, 1, initial.Load())
	require.Zero(t, forwarded.Load())
}

func TestCancellationRedirectDoesNotConfirmOrReportSuccess(t *testing.T) {
	for _, protocol := range []string{"responses", "invocations"} {
		t.Run(protocol, func(t *testing.T) {
			var forwarded, initial atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forwarded.Add(1) }))
			defer target.Close()
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				initial.Add(1)
				http.Redirect(w, r, target.URL, http.StatusFound)
			}))
			defer origin.Close()
			action := &InvokeAction{flags: &invokeFlags{}, credential: responseTestCredential{}}
			rc := &remoteContext{projectEndpoint: origin.URL, name: "agent", apiVersion: "v1"}
			var output bytes.Buffer
			var err error
			if protocol == "responses" {
				err = action.cancelResponse(t.Context(), rc, "response", &output)
			} else {
				err = action.cancelInvocation(t.Context(), rc, "invocation", &output)
			}
			require.Error(t, err)
			require.Empty(t, output.String())
			require.EqualValues(t, 1, initial.Load(), "redirect must not trigger a confirmation request")
			require.Zero(t, forwarded.Load())
		})
	}
}
