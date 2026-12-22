// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package dataset_api

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBlobUploadDoesNotFollowRedirectOrExposeSAS(t *testing.T) {
	var forwarded atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forwarded.Add(1) }))
	defer target.Close()
	var initial atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		initial.Add(1)
		if r.URL.Query().Get("sig") != "test-sas" {
			t.Error("missing SAS from initial request")
		}
		http.Redirect(w, r, target.URL+"/?sig=test-sas", http.StatusFound)
	}))
	defer origin.Close()
	client := &DatasetClient{}
	err := client.UploadBlob(t.Context(), origin.URL+"/container?sig=test-sas", "data.jsonl", []byte("{}"))
	require.Error(t, err)
	require.NotContains(t, err.Error(), "test-sas")
	require.EqualValues(t, 1, initial.Load())
	require.Zero(t, forwarded.Load())
}
