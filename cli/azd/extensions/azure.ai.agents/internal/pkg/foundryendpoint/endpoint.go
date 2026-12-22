// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package foundryendpoint

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var accountLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// Parse validates the origin of a Foundry URL without exposing its contents in errors.
func Parse(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Opaque != "" || !strings.EqualFold(u.Scheme, "https") ||
		u.User != nil || u.Host == "" || u.Host != u.Hostname() {
		return nil, fmt.Errorf("endpoint must use https without user information or an explicit port")
	}
	const suffix = ".services.ai.azure.com"
	host := strings.ToLower(u.Hostname())
	if !strings.HasSuffix(host, suffix) || !accountLabel.MatchString(strings.TrimSuffix(host, suffix)) {
		return nil, fmt.Errorf("endpoint host must be <account>.services.ai.azure.com")
	}
	return u, nil
}
