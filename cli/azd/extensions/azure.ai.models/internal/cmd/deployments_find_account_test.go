// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

const (
	findTestSub  = "00000000-0000-0000-0000-000000000001"
	findTestHost = "contoso.services.ai.azure.com"
)

// accountsTransport serves account list pages and account reads keyed by request path.
type accountsTransport struct {
	pages [][]string        // account JSON objects per list page
	gets  map[string]string // account name to full account JSON, or "" for a failed read
	calls []string
}

func (f *accountsTransport) Do(req *http.Request) (*http.Response, error) {
	f.calls = append(f.calls, req.Method+" "+req.URL.Path+"?"+req.URL.RawQuery)
	path := req.URL.Path
	if strings.HasSuffix(path, "/providers/Microsoft.CognitiveServices/accounts") {
		page := 0
		if p := req.URL.Query().Get("page"); p != "" {
			_, _ = fmt.Sscan(p, &page)
		}
		next := ""
		if page+1 < len(f.pages) {
			next = fmt.Sprintf(`,"nextLink":"https://%s%s?api-version=x&page=%d"`, req.URL.Host, path, page+1)
		}
		return jsonResponse(req, http.StatusOK, `{"value":[`+strings.Join(f.pages[page], ",")+`]`+next+`}`), nil
	}
	name := path[strings.LastIndex(path, "/")+1:]
	body, ok := f.gets[name]
	if !ok || body == "" {
		return jsonResponse(req, http.StatusInternalServerError, `{"error":{"code":"InternalError","message":"read failed"}}`), nil
	}
	return jsonResponse(req, http.StatusOK, body), nil
}

func jsonResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func accountJSON(rg, name, props string) string {
	id := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.CognitiveServices/accounts/%s", findTestSub, rg, name)
	if props == "" {
		return fmt.Sprintf(`{"id":%q,"name":%q}`, id, name)
	}
	return fmt.Sprintf(`{"id":%q,"name":%q,"properties":%s}`, id, name, props)
}

func runFind(t *testing.T, f *accountsTransport) (string, string, error) {
	t.Helper()
	opts := &arm.ClientOptions{
		Transport: f,
		Retry:     policy.RetryOptions{MaxRetries: -1}}
	return findAccountByEndpointHostWithOptions(t.Context(), findTestSub, findTestHost, &fake.TokenCredential{}, opts)
}

func TestFindAccountByEndpointHost(t *testing.T) {
	verifiedProps := `{"customSubDomainName":"contoso","endpoint":"https://contoso.services.ai.azure.com/"}`
	otherProps := `{"customSubDomainName":"other","endpoint":"https://other.services.ai.azure.com/"}`

	tests := []struct {
		name      string
		transport *accountsTransport
		wantGroup string
		wantName  string
		wantErr   string
	}{
		{
			name: "verified match on a later page wins over an earlier name-only match",
			transport: &accountsTransport{
				pages: [][]string{
					{accountJSON("rg-a", "contoso", "")},
					{accountJSON("rg-b", "prod", verifiedProps)},
				},
				gets: map[string]string{"contoso": accountJSON("rg-a", "contoso", otherProps)},
			},
			wantGroup: "rg-b", wantName: "prod",
		},
		{
			name: "name-only candidate confirmed alongside a verified match is ambiguous",
			transport: &accountsTransport{
				pages: [][]string{
					{accountJSON("rg-a", "contoso", "")},
					{accountJSON("rg-b", "prod", verifiedProps)},
				},
				gets: map[string]string{"contoso": accountJSON("rg-a", "contoso", verifiedProps)},
			},
			wantErr: "more than one Foundry account",
		},
		{
			name: "name-only candidate confirmed by a full read",
			transport: &accountsTransport{
				pages: [][]string{{accountJSON("rg-a", "contoso", "")}},
				gets:  map[string]string{"contoso": accountJSON("rg-a", "contoso", verifiedProps)},
			},
			wantGroup: "rg-a", wantName: "contoso",
		},
		{
			name: "name-only candidate rejected by a full read",
			transport: &accountsTransport{
				pages: [][]string{{accountJSON("rg-a", "contoso", "")}},
				gets:  map[string]string{"contoso": accountJSON("rg-a", "contoso", otherProps)},
			},
			wantErr: "no Foundry account",
		},
		{
			name: "full read failure fails closed",
			transport: &accountsTransport{
				pages: [][]string{{accountJSON("rg-a", "contoso", "")}},
				gets:  map[string]string{"contoso": ""},
			},
			wantErr: "failed to read account 'contoso'",
		},
		{
			name: "two verified matches are ambiguous",
			transport: &accountsTransport{pages: [][]string{
				{accountJSON("rg-a", "one", verifiedProps)},
				{accountJSON("rg-b", "two", verifiedProps)},
			}},
			wantErr: "more than one Foundry account",
		},
		{
			name:      "no candidates",
			transport: &accountsTransport{pages: [][]string{{accountJSON("rg-a", "other", otherProps)}}},
			wantErr:   "pass --subscription",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, group, err := runFind(t, tt.transport)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("error = %v (calls %v)", err, tt.transport.calls)
			}
			if name != tt.wantName || group != tt.wantGroup {
				t.Errorf("got (%q, %q), want (%q, %q)", name, group, tt.wantName, tt.wantGroup)
			}
		})
	}
}
