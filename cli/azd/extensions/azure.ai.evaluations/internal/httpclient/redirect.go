// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package httpclient

import "net/http"

// NoRedirect prevents forwarding request credentials to redirect targets.
func NoRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}
