// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Package foundryendpoint defines which origins may receive Foundry credentials.
package foundryendpoint

import (
	"errors"
	"net/url"
	"strings"
	"unicode/utf8"
)

// HostSuffix is the DNS suffix of supported Foundry project endpoints.
const HostSuffix = ".services.ai.azure.com"

// IsHost reports whether hostname is a DNS name under the Foundry suffix.
func IsHost(hostname string) bool {
	if len(hostname) > 253 {
		return false
	}
	// Compare ASCII DNS names only. Unicode case folding can change the name
	// checked here without changing the name used by the HTTP transport.
	for i := range len(hostname) {
		if hostname[i] >= utf8.RuneSelf {
			return false
		}
	}
	prefix, ok := strings.CutSuffix(strings.ToLower(hostname), HostSuffix)
	if !ok || prefix == "" {
		return false
	}
	for label := range strings.SplitSeq(prefix, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if c != '-' && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
				return false
			}
		}
	}
	return true
}

// ValidateOrigin verifies that u is an absolute HTTPS Foundry URL with no
// userinfo or explicit port. It does not interpret the path or query.
func ValidateOrigin(u *url.URL) error {
	if !strings.EqualFold(u.Scheme, "https") || u.Opaque != "" {
		return errors.New("scheme must be https")
	}
	host := u.Hostname()
	if host == "" {
		return errors.New("URL has no host")
	}
	if !IsHost(host) {
		return errors.New("host must be a Foundry hostname ending in " + HostSuffix)
	}
	if u.Host != host {
		return errors.New("URL must not contain an explicit port")
	}
	if u.User != nil {
		return errors.New("URL must not contain userinfo")
	}
	return nil
}
