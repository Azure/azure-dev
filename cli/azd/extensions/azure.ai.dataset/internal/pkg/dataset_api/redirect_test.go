// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package dataset_api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBlobUploadDoesNotFollowRedirect(t *testing.T) {
	var forwarded atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forwarded.Add(1) }))
	defer target.Close()
	var initial atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		initial.Add(1)
		if r.URL.Query().Get("sig") != "test-sas" {
			t.Error("initial request did not include the SAS")
		}
		http.Redirect(w, r, target.URL+"/?sig=test-sas", http.StatusFound)
	}))
	defer origin.Close()
	client := &DatasetClient{}
	err := client.UploadBlob(t.Context(), origin.URL+"/container?sig=test-sas", "data.jsonl", strings.NewReader("{}"))
	require.Error(t, err)
	require.NotContains(t, err.Error(), "test-sas")
	require.EqualValues(t, 1, initial.Load())
	require.Zero(t, forwarded.Load())
}

func TestDatasetTransportDoesNotFollowRedirect(t *testing.T) {
	var forwarded atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forwarded.Add(1) }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer origin.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, origin.URL, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer test-token")
	resp, err := (&http.Client{CheckRedirect: noRedirect}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusFound, resp.StatusCode)
	require.Zero(t, forwarded.Load())
}
