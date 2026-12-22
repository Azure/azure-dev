// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"

	"azure.ai.models/internal/preflight"
)

type validationCredential struct{}

func (validationCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "test-token"}, nil
}

func TestValidationClientContracts(t *testing.T) {
	const base = "azureml://registries/azureml/models/base/versions/4"
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Query().Get("api-version") != "2099-01-01-preview" ||
			r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("validation request is missing POST, API version, or project authorization")
		}
		switch r.URL.Path {
		case "/api/projects/test/models/validation/resolve":
			var got preflight.PrepareRequest
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil || got.BaseModel != base ||
				got.Target != preflight.Target || got.WeightType != preflight.WeightType ||
				len(got.AvailableTokenizerFiles) != 1 || got.AvailableTokenizerFiles[0] != "tokenizer.json" ||
				r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("unexpected Prepare request: %+v (%v)", got, err)
			}
			_ = json.NewEncoder(w).Encode(preflight.PrepareResponse{Ready: new(true), ResolvedBase: base})
		case "/api/projects/test/models/validation/compare":
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != "test multipart content" || r.ContentLength != int64(len(body)) ||
				r.Header.Get("Content-Type") != "multipart/form-data; boundary=test" {
				t.Errorf("unexpected Assess request content: %v", err)
			}
			_ = json.NewEncoder(w).Encode(preflight.AssessResponse{Assessed: new(false), Reason: "BaseExcluded"})
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer s.Close()
	c, err := NewValidationClient(s.URL+"/api/projects/test", "2099-01-01-preview", validationCredential{})
	if err != nil {
		t.Fatal(err)
	}
	c.httpClient.Transport = s.Client().Transport
	before := c.httpClient.Timeout
	prepared, err := c.PrepareModelValidation(t.Context(), preflight.PrepareRequest{
		Target: preflight.Target, WeightType: preflight.WeightType, BaseModel: base,
		AvailableTokenizerFiles: []string{"tokenizer.json"},
	})
	if err != nil || prepared.Ready == nil || !*prepared.Ready || prepared.ResolvedBase != base {
		t.Fatalf("unexpected Prepare response: %+v (%v)", prepared, err)
	}
	outcome, err := c.AssessModelValidation(t.Context(), preflight.Payload{
		Body: []byte("test multipart content"), ContentType: "multipart/form-data; boundary=test",
	})
	if err != nil || outcome.Assessed == nil || *outcome.Assessed || outcome.Reason != "BaseExcluded" {
		t.Fatalf("unexpected Assess response: %+v (%v)", outcome, err)
	}
	if c.httpClient.Timeout != before {
		t.Fatal("Assess changed the common client timeout")
	}
}

func TestValidationClientDoesNotFollowRedirectsOrEchoErrorBody(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/projects/test/models/validation/resolve":
			http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
		case "/api/projects/test/models/validation/compare":
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = io.WriteString(w, "private response details")
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
		}
	}))
	defer s.Close()
	c, err := NewValidationClient(s.URL+"/api/projects/test", "2099-01-01-preview", validationCredential{})
	if err != nil {
		t.Fatal(err)
	}
	c.httpClient.Transport = s.Client().Transport
	if _, err := c.PrepareModelValidation(t.Context(), preflight.PrepareRequest{}); err == nil ||
		!strings.Contains(err.Error(), "HTTP 307") {
		t.Fatalf("expected redirect error, got %v", err)
	}
	_, err = c.AssessModelValidation(t.Context(), preflight.Payload{})
	if err == nil || !strings.Contains(err.Error(), "HTTP 413") || strings.Contains(err.Error(), "private response details") {
		t.Fatalf("expected sanitized body-size error, got %v", err)
	}
}
