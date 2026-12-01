// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package exterrors

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
)

const (
	redactedURLPlaceholder = "[redacted-url]"
	maxJSONRedactDepth     = 128
	responseErrorSeparator = "--------------------------------------------------------------------------------"
)

var (
	httpURLPattern = regexp.MustCompile(
		`(?i)https?(?::|\\u003[aA])(?:/|\\/|\\u002[fF]){2}[^\s"'<>]+`,
	)
	safeRequestIDHeaders = []string{
		"X-Ms-Request-Id",
		"X-Request-Id",
		"Request-Id",
		"Apim-Request-Id",
	}
)

// RedactURL strips userinfo, query parameters, and fragments so
// credentials, SAS signatures, and tokens are never surfaced.
func RedactURL(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return redactedURLPlaceholder
	}
	if parsed.Opaque != "" {
		if strings.EqualFold(parsed.Scheme, "http") ||
			strings.EqualFold(parsed.Scheme, "https") ||
			strings.ContainsAny(rawURL, "@?#") {
			return redactedURLPlaceholder
		}
		return rawURL
	}
	if (strings.EqualFold(parsed.Scheme, "http") ||
		strings.EqualFold(parsed.Scheme, "https")) && parsed.Host == "" {
		return redactedURLPlaceholder
	}
	if parsed.Scheme == "" && parsed.Host == "" &&
		parsed.User == nil && parsed.RawQuery == "" && parsed.Fragment == "" {
		return rawURL
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

// RedactText redacts embedded HTTP(S) URLs in place without mutating
// surrounding text or later URLs before they are redacted.
func RedactText(text string) string {
	redacted, _ := redactHTTPURLSpans(text)
	return redacted
}

func redactHTTPURLSpans(text string) (string, []string) {
	var redactedURLs []string
	out := httpURLPattern.ReplaceAllStringFunc(text, func(match string) string {
		head, tail := splitAtJSONDelimiterEscape(match)
		trimmed := strings.TrimRight(head, `.,;:)]}\`)
		suffix := head[len(trimmed):]

		candidate := trimmed
		escaped := strings.ContainsRune(trimmed, '\\')
		if escaped {
			decoded, ok := decodeJSONEscapedURL(trimmed)
			if !ok {
				if tail != "" {
					var tailURLs []string
					tail, tailURLs = redactHTTPURLSpans(tail)
					redactedURLs = append(redactedURLs, tailURLs...)
				}
				return redactedURLPlaceholder + suffix + tail
			}
			candidate = decoded
		}

		redacted := RedactURL(candidate)
		if redacted != candidate {
			redactedURLs = append(redactedURLs, candidate)
		}

		if tail != "" {
			var tailURLs []string
			tail, tailURLs = redactHTTPURLSpans(tail)
			redactedURLs = append(redactedURLs, tailURLs...)
		}

		if escaped || redacted != candidate {
			return redacted + suffix + tail
		}
		return match
	})
	return out, redactedURLs
}

// splitAtJSONDelimiterEscape stops a raw URL match before a JSON
// escape that decodes to whitespace or a URL boundary delimiter.
func splitAtJSONDelimiterEscape(s string) (string, string) {
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			continue
		}
		switch s[i+1] {
		case '\\':
			i++
		case 'n', 'r', 't', 'b', 'f', '"':
			return s[:i], s[i:]
		case 'u':
			if i+6 <= len(s) {
				code, err := strconv.ParseUint(s[i+2:i+6], 16, 16)
				if err == nil && isURLBoundaryRune(rune(code)) {
					return s[:i], s[i:]
				}
				i += 5
			}
		}
	}
	return s, ""
}

func isURLBoundaryRune(r rune) bool {
	return unicode.IsSpace(r) || r == '"' || r == '\'' || r == '<' || r == '>'
}

// decodeJSONEscapedURL decodes JSON string escapes in a URL token.
// Fails closed on decode errors or leftover backslashes/delimiters.
func decodeJSONEscapedURL(raw string) (string, bool) {
	current := raw
	for range 2 {
		if !strings.ContainsRune(current, '\\') {
			break
		}
		var decoded string
		if err := json.Unmarshal([]byte(`"`+current+`"`), &decoded); err != nil {
			return "", false
		}
		current = decoded
	}
	if strings.ContainsRune(current, '\\') ||
		strings.IndexFunc(current, isURLBoundaryRune) >= 0 {
		return "", false
	}
	return current, true
}

func scrubURLSecrets(text, rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return text
	}
	if parsed.User != nil {
		if password, ok := parsed.User.Password(); ok && password != "" {
			text = strings.ReplaceAll(text, password, "[redacted]")
		}
		if username := parsed.User.Username(); username != "" {
			text = strings.ReplaceAll(text, username, "[redacted]")
		}
	}
	for _, values := range parsed.Query() {
		for _, value := range values {
			if len(value) >= 8 {
				text = strings.ReplaceAll(text, value, "[redacted]")
			}
		}
	}
	if len(parsed.Fragment) >= 8 {
		text = strings.ReplaceAll(text, parsed.Fragment, "[redacted]")
	}
	return text
}

// scrubOutsideURLSpans scrubs residual secrets outside already
// sanitized HTTP(S) URL spans so hostnames and schemes stay intact.
func scrubOutsideURLSpans(text string, redactedURLs []string) string {
	if len(redactedURLs) == 0 {
		return text
	}
	scrub := func(segment string) string {
		for _, rawURL := range redactedURLs {
			segment = scrubURLSecrets(segment, rawURL)
		}
		return segment
	}
	matches := httpURLPattern.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return scrub(text)
	}
	var b strings.Builder
	b.Grow(len(text))
	pos := 0
	for _, m := range matches {
		b.WriteString(scrub(text[pos:m[0]]))
		raw := text[m[0]:m[1]]
		trimmed := strings.TrimRight(raw, `.,;:)]}\`)
		b.WriteString(trimmed)
		if len(trimmed) < len(raw) {
			b.WriteString(scrub(raw[len(trimmed):]))
		}
		pos = m[1]
	}
	b.WriteString(scrub(text[pos:]))
	return b.String()
}

func redactJSONPayload(body []byte) (string, bool) {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) == 0 {
		return "", false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return "", false
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return "", false
	}

	var redactedURLs []string
	sanitized, ok := redactJSONValue(decoded, 0, &redactedURLs)
	if !ok {
		return "", false
	}
	if len(redactedURLs) > 0 {
		sanitized, ok = scrubJSONValue(sanitized, 0, redactedURLs)
		if !ok {
			return "", false
		}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(sanitized); err != nil {
		return "", false
	}
	return strings.TrimRight(buf.String(), "\n"), true
}

func redactJSONValue(v any, depth int, redactedURLs *[]string) (any, bool) {
	if depth > maxJSONRedactDepth {
		return nil, false
	}
	switch val := v.(type) {
	case string:
		redacted, urls := redactHTTPURLSpans(val)
		*redactedURLs = append(*redactedURLs, urls...)
		return redacted, true
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			sanitized, ok := redactJSONValue(item, depth+1, redactedURLs)
			if !ok {
				return nil, false
			}
			out[i] = sanitized
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(val))
		for _, k := range slices.Sorted(maps.Keys(val)) {
			rk, kURLs := redactHTTPURLSpans(k)
			*redactedURLs = append(*redactedURLs, kURLs...)
			sv, ok := redactJSONValue(val[k], depth+1, redactedURLs)
			if !ok {
				return nil, false
			}
			out[rk] = sv
		}
		return out, true
	default:
		return v, true
	}
}

func scrubJSONValue(v any, depth int, redactedURLs []string) (any, bool) {
	if depth > maxJSONRedactDepth {
		return nil, false
	}
	switch val := v.(type) {
	case string:
		return scrubOutsideURLSpans(val, redactedURLs), true
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			sanitized, ok := scrubJSONValue(item, depth+1, redactedURLs)
			if !ok {
				return nil, false
			}
			out[i] = sanitized
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(val))
		for _, k := range slices.Sorted(maps.Keys(val)) {
			sk := scrubOutsideURLSpans(k, redactedURLs)
			sv, ok := scrubJSONValue(val[k], depth+1, redactedURLs)
			if !ok {
				return nil, false
			}
			out[sk] = sv
		}
		return out, true
	default:
		return v, true
	}
}

func writeSafeErrorCode(buf *strings.Builder, code string) {
	if sanitized := RedactText(code); sanitized != "" {
		fmt.Fprintf(buf, "ERROR CODE: %s\n", sanitized)
		return
	}
	buf.WriteString("ERROR CODE UNAVAILABLE\n")
}

func extractSafeRequestID(headers http.Header) string {
	for _, name := range safeRequestIDHeaders {
		if val := strings.TrimSpace(headers.Get(name)); val != "" {
			val = strings.NewReplacer("\r", "", "\n", "").Replace(val)
			return RedactText(val)
		}
	}
	return ""
}

// safeResponseErrorMessage formats an [azcore.ResponseError] after
// decoding JSON bodies so escaped URLs are redacted. Non-JSON bodies
// are omitted in favor of safe status, error code, and request ID.
func safeResponseErrorMessage(respErr *azcore.ResponseError) string {
	if respErr == nil {
		return ""
	}
	var buf strings.Builder
	if respErr.RawResponse == nil {
		if respErr.StatusCode != 0 {
			fmt.Fprintf(&buf, "RESPONSE %d\n", respErr.StatusCode)
		}
		writeSafeErrorCode(&buf, respErr.ErrorCode)
		return strings.TrimRight(buf.String(), "\n")
	}

	if respErr.RawResponse.Request != nil && respErr.RawResponse.Request.URL != nil {
		fmt.Fprintf(
			&buf,
			"%s %s\n",
			respErr.RawResponse.Request.Method,
			RedactURL(respErr.RawResponse.Request.URL.String()),
		)
	} else {
		buf.WriteString("Request information not available\n")
	}
	buf.WriteString(responseErrorSeparator + "\n")
	if respErr.RawResponse.Status != "" {
		fmt.Fprintf(
			&buf,
			"RESPONSE %d: %s\n",
			respErr.RawResponse.StatusCode,
			RedactText(respErr.RawResponse.Status),
		)
	} else {
		fmt.Fprintf(&buf, "RESPONSE %d\n", respErr.RawResponse.StatusCode)
	}
	writeSafeErrorCode(&buf, respErr.ErrorCode)
	if reqID := extractSafeRequestID(respErr.RawResponse.Header); reqID != "" {
		fmt.Fprintf(&buf, "REQUEST ID: %s\n", reqID)
	}
	buf.WriteString(responseErrorSeparator + "\n")

	var body []byte
	var bodyErr error
	if respErr.RawResponse.Body != nil {
		body, bodyErr = runtime.Payload(respErr.RawResponse)
	}
	switch {
	case bodyErr != nil:
		buf.WriteString("Error reading response body\n")
	case len(bytes.TrimSpace(body)) == 0:
		buf.WriteString("Response contained no body\n")
	default:
		if formatted, ok := redactJSONPayload(body); ok {
			buf.WriteString(formatted + "\n")
		} else {
			buf.WriteString("Response body omitted (non-JSON)\n")
		}
	}
	buf.WriteString(responseErrorSeparator)
	return buf.String()
}

func collectNestedErrorURLs(err error, depth int, out *[]string) {
	if err == nil || depth > 64 {
		return
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok && urlErr.URL != "" {
		*out = append(*out, urlErr.URL)
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, nested := range multi.Unwrap() {
			collectNestedErrorURLs(nested, depth+1, out)
		}
		return
	}
	collectNestedErrorURLs(errors.Unwrap(err), depth+1, out)
}

func safeErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()

	var nestedURLs []string
	collectNestedErrorURLs(err, 0, &nestedURLs)
	// Sort longest first so a shorter URL never alters a longer one.
	slices.SortFunc(nestedURLs, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	nestedURLs = slices.Compact(nestedURLs)

	var redactedURLs []string
	// Phase 1a: replace Go-quoted nested *url.Error URLs in place.
	for _, rawURL := range nestedURLs {
		redacted := RedactURL(rawURL)
		if redacted == rawURL {
			continue
		}
		text = strings.ReplaceAll(
			text, strconv.Quote(rawURL), strconv.Quote(redacted),
		)
		redactedURLs = append(redactedURLs, rawURL)
	}

	// Phase 1b: redact remaining HTTP(S) URLs strictly by span.
	text, httpURLs := redactHTTPURLSpans(text)
	redactedURLs = append(redactedURLs, httpURLs...)

	// Phase 1c: catch unquoted nested URLs (e.g. relative paths).
	for _, rawURL := range nestedURLs {
		redacted := RedactURL(rawURL)
		if redacted == rawURL {
			continue
		}
		text = strings.ReplaceAll(text, rawURL, redacted)
	}

	// Phase 2: scrub residual secrets echoed outside URLs.
	return scrubOutsideURLSpans(text, redactedURLs)
}
