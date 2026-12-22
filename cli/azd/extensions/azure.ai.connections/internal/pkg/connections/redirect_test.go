// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package connections

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/stretchr/testify/require"
)

type redirectCredential struct{}

func (redirectCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "test-token", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

func TestDataClientDoesNotFollowRedirect(t *testing.T) {
	var forwarded atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forwarded.Add(1) }))
	defer target.Close()
	var initial atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		initial.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("initial request missing bearer token")
		}
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer origin.Close()
	transport := origin.Client()
	client := NewDataClient(origin.URL, redirectCredential{}, &policy.ClientOptions{Transport: transport})
	_, err := client.ListConnections(t.Context())
	require.Error(t, err)
	require.EqualValues(t, 1, initial.Load())
	require.Zero(t, forwarded.Load())
	require.Nil(t, transport.CheckRedirect, "caller-owned client must not be modified")
}
