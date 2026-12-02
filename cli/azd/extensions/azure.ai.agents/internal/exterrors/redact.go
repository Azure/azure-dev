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
	"unicode/utf8"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
)

const (
	redactedURLPlaceholder              = "[redacted-url]"
	redactedConnectionStringPlaceholder = "[redacted-connection-string]"
	redactedFieldValue                  = "REDACTED"
	trailingURLPunctuation              = ".,;:)]}\\'"
	maxJSONRedactDepth                  = 128
	responseErrorSeparator              = "--------------------------------------------------------------------------------"
	httpURLSchemePrefixExpr             = `(?:[hH]|\\{1,2}u00[46]8)` +
		`(?:[tT]|\\{1,2}u00[57]4){2}` +
		`(?:[pP]|\\{1,2}u00[57]0)` +
		`(?:[sS]|\\{1,2}u00[57]3)?` +
		`(?::|\\{1,2}u003[aA])` +
		`(?:/|\\{1,2}/|\\{1,2}u002[fF]){2}`
	connectionStringKeyPattern     = `[A-Za-z][A-Za-z0-9_.-]*`
	connectionStringValuePattern   = `(?:"[^"\\;,}\]\r\n]*"|(?:\\/|[^\s;"'<>\\])*)`
	connectionStringSegmentPattern = `(?:(?i:SharedAccessSignature)=(?:(?i:SharedAccessSignature)[ \t]+)?` +
		connectionStringValuePattern + `|` +
		connectionStringKeyPattern + `=` + connectionStringValuePattern + `)`
)

var (
	httpURLSchemePrefixPattern = regexp.MustCompile(httpURLSchemePrefixExpr)
	httpURLPattern             = regexp.MustCompile(httpURLSchemePrefixExpr + `[^\s"<>]+`)
	connectionStringFieldRegex = regexp.MustCompile(`^(?i:[\w-]*connection[_-]?strings?)$`)
	connectionStringJSONRegex  = regexp.MustCompile(`("(?i:[\w-]*connection[_-]?strings?)"\s*:\s*)"(?:\\.|[^"\\])*"`)
	rawConnectionStringRegex   = regexp.MustCompile(
		connectionStringSegmentPattern + `(?:;[ \t]*` + connectionStringSegmentPattern + `)+;?`,
	)
	connectionStringKeyNormalizer = strings.NewReplacer("_", "", "-", "")
	connectionStringSecretKeys    = []string{
		"SharedAccessKey",
		"SharedAccessSignature",
		"AccountKey",
		"AccessKey",
		"Password",
		"Pwd",
		"Secret",
		"ClientSecret",
		"ApiKey",
		"PrimaryKey",
		"SecondaryKey",
		"MasterKey",
	}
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

// RedactConnectionStrings masks JSON connection-string fields and
// semicolon-separated Azure-style connection strings containing secret keys.
func RedactConnectionStrings(text string) string {
	text = connectionStringJSONRegex.ReplaceAllString(text, `${1}"`+redactedFieldValue+`"`)
	return rawConnectionStringRegex.ReplaceAllStringFunc(text, func(match string) string {
		trimmed := strings.TrimRight(match, ".,)]}")
		suffix := match[len(trimmed):]
		if !hasConnectionStringSecretKey(trimmed) {
			return match
		}
		return redactedConnectionStringPlaceholder + suffix
	})
}

func isConnectionStringFieldName(name string) bool {
	return connectionStringFieldRegex.MatchString(name)
}

func hasConnectionStringSecretKey(span string) bool {
	pairs := 0
	hasSecret := false
	for part := range strings.SplitSeq(span, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		key, val, ok := strings.Cut(part, "=")
		if !ok || key == "" {
			return false
		}
		pairs++
		if val != "" && isConnectionStringSecretKey(key) {
			hasSecret = true
		}
	}
	return pairs >= 2 && hasSecret
}

func isConnectionStringSecretKey(key string) bool {
	normalized := connectionStringKeyNormalizer.Replace(key)
	for _, secretKey := range connectionStringSecretKeys {
		if strings.EqualFold(normalized, secretKey) {
			return true
		}
	}
	return false
}

// RedactText redacts connection strings and embedded HTTP(S) URLs in place
// without mutating surrounding text or later URLs before they are redacted.
func RedactText(text string) string {
	text = RedactConnectionStrings(text)
	redacted, _ := redactHTTPURLSpans(text)
	return redacted
}

func redactHTTPURLSpans(text string) (string, []string) {
	var redactedURLs []string
	out := httpURLPattern.ReplaceAllStringFunc(text, func(match string) string {
		head, tail := splitURLSpan(match)
		trimmed := strings.TrimRight(head, trailingURLPunctuation)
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

		return redacted + suffix + tail
	})
	return out, redactedURLs
}

// splitURLSpan stops a raw URL match at the earliest JSON delimiter escape
// or adjacent embedded HTTP(S) URL start so each URL is sanitized independently.
func splitURLSpan(s string) (string, string) {
	head, tail := splitAtJSONDelimiterEscape(s)
	if idx := findEmbeddedURLStart(head); idx > 0 {
		return head[:idx], s[idx:]
	}
	return head, tail
}

func findEmbeddedURLStart(s string) int {
	first := httpURLSchemePrefixPattern.FindStringIndex(s)
	if first == nil || first[1] >= len(s) {
		return -1
	}
	offset := first[1]
	for offset < len(s) {
		next := httpURLSchemePrefixPattern.FindStringIndex(s[offset:])
		if next == nil {
			return -1
		}
		idx := offset + next[0]
		if !strings.ContainsAny(s[:idx], "?#") {
			return idx
		}
		prev := s[idx-1]
		if prev != '=' && prev != '?' && prev != '&' && prev != '#' {
			return idx
		}
		offset += next[1]
	}
	return -1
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
			if i+2 < len(s) {
				switch s[i+2] {
				case 'n', 'r', 't', 'b', 'f', '"':
					return s[:i], s[i:]
				case 'u':
					if i+7 <= len(s) {
						code, err := strconv.ParseUint(s[i+3:i+7], 16, 16)
						if err == nil && isURLBoundaryRune(rune(code)) {
							return s[:i], s[i:]
						}
						i += 6
						continue
					}
				}
			}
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
	return unicode.IsSpace(r) || r == '"' || r == '<' || r == '>'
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

type secretCandidate struct {
	value   string
	bounded bool
}

func collectURLSecretCandidates(redactedURLs []string) []secretCandidate {
	byValue := make(map[string]bool)
	add := func(val string, bounded bool) {
		if val == "" || isNonSecretToken(val) {
			return
		}
		if bounded && (len(val) < 2 || !containsAlphaNum(val)) {
			return
		}
		if prevBounded, exists := byValue[val]; !exists || (prevBounded && !bounded) {
			byValue[val] = bounded
		}
	}
	addValueForms := func(rawVal, decodedVal, canonicalVal string) {
		for _, v := range []string{rawVal, decodedVal, canonicalVal} {
			if v != "" {
				add(v, len(v) < 8)
			}
		}
	}

	queue := slices.Clone(redactedURLs)
	seen := make(map[string]struct{}, len(queue))
	enqueueEmbeddedURLs := func(val string) {
		if val == "" || len(seen) >= 64 || !httpURLSchemePrefixPattern.MatchString(val) {
			return
		}
		_, embedded := redactHTTPURLSpans(val)
		for _, nested := range embedded {
			if _, exists := seen[nested]; !exists {
				queue = append(queue, nested)
			}
		}
	}

	for len(queue) > 0 && len(seen) < 64 {
		rawURL := queue[0]
		queue = queue[1:]
		if _, exists := seen[rawURL]; exists {
			continue
		}
		seen[rawURL] = struct{}{}

		withoutFrag, rawFrag, hasFrag := strings.Cut(rawURL, "#")
		withoutQuery, rawQuery, _ := strings.Cut(withoutFrag, "?")

		if _, afterScheme, ok := strings.Cut(withoutQuery, "://"); ok {
			authority := afterScheme
			if slash := strings.IndexByte(authority, '/'); slash >= 0 {
				authority = authority[:slash]
			}
			if at := strings.LastIndexByte(authority, '@'); at >= 0 {
				rawUserinfo := authority[:at]
				rawUser, rawPass, hasPass := strings.Cut(rawUserinfo, ":")
				decUser, userErr := url.PathUnescape(rawUser)
				if userErr != nil {
					decUser = rawUser
				}
				if hasPass {
					decPass, passErr := url.PathUnescape(rawPass)
					if passErr != nil {
						decPass = rawPass
					}
					add(rawUserinfo, false)
					add(decUser+":"+decPass, false)
					for _, p := range []string{rawPass, decPass, url.PathEscape(decPass)} {
						if p != "" {
							add(p, len(p) < 4)
						}
					}
				}
				for _, u := range []string{rawUser, decUser, url.PathEscape(decUser)} {
					if u != "" {
						add(u, len(u) < 4)
					}
				}
			}
		}

		for rawParam := range strings.SplitSeq(rawQuery, "&") {
			if rawParam == "" {
				continue
			}
			rawKey, rawVal, hasEq := strings.Cut(rawParam, "=")
			decKey, keyErr := url.QueryUnescape(rawKey)
			if keyErr != nil {
				decKey = rawKey
			}
			if strings.EqualFold(decKey, "api-version") {
				continue
			}
			if !hasEq {
				addValueForms(rawKey, decKey, url.QueryEscape(decKey))
				continue
			}
			if rawVal == "" {
				continue
			}
			decVal, valErr := url.QueryUnescape(rawVal)
			if valErr != nil {
				decVal = rawVal
			}
			add(rawParam, false)
			if decVal != "" {
				add(decKey+"="+decVal, false)
			}
			addValueForms(rawVal, decVal, url.QueryEscape(decVal))
			enqueueEmbeddedURLs(rawVal)
			if decVal != rawVal {
				enqueueEmbeddedURLs(decVal)
			}
		}

		if hasFrag && rawFrag != "" {
			decFrag, fragErr := url.PathUnescape(rawFrag)
			if fragErr != nil {
				decFrag = rawFrag
			}
			add("#"+rawFrag, false)
			if decFrag != "" {
				add("#"+decFrag, false)
			}
			addValueForms(rawFrag, decFrag, url.PathEscape(decFrag))
			enqueueEmbeddedURLs(rawFrag)
			if decFrag != rawFrag {
				enqueueEmbeddedURLs(decFrag)
			}
		}
	}

	candidates := make([]secretCandidate, 0, len(byValue))
	for val, bounded := range byValue {
		candidates = append(candidates, secretCandidate{
			value:   val,
			bounded: bounded,
		})
	}
	slices.SortFunc(candidates, func(a, b secretCandidate) int {
		if len(a.value) != len(b.value) {
			return len(b.value) - len(a.value)
		}
		if a.bounded != b.bounded {
			if !a.bounded {
				return -1
			}
			return 1
		}
		return strings.Compare(a.value, b.value)
	})
	return candidates
}

func isNonSecretToken(s string) bool {
	return strings.EqualFold(s, "redacted") ||
		strings.EqualFold(s, "http") ||
		strings.EqualFold(s, "https") ||
		s == "[redacted]" ||
		s == redactedURLPlaceholder
}

func containsAlphaNum(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

func hasTokenBoundaries(s string, start, end int) bool {
	if start > 0 {
		if s[start-1] == '%' && s[start] != '%' {
			return false
		}
		prev, _ := utf8.DecodeLastRuneInString(s[:start])
		if isWordRune(prev) {
			return false
		}
	}
	if end < len(s) {
		next, _ := utf8.DecodeRuneInString(s[end:])
		if isWordRune(next) {
			return false
		}
	}
	return true
}

func scrubSegmentWithCandidates(segment string, candidates []secretCandidate) string {
	if segment == "" || len(candidates) == 0 {
		return segment
	}
	var b strings.Builder
	b.Grow(len(segment))
	for i := 0; i < len(segment); {
		if strings.HasPrefix(segment[i:], redactedURLPlaceholder) {
			b.WriteString(redactedURLPlaceholder)
			i += len(redactedURLPlaceholder)
			continue
		}
		if strings.HasPrefix(segment[i:], redactedConnectionStringPlaceholder) {
			b.WriteString(redactedConnectionStringPlaceholder)
			i += len(redactedConnectionStringPlaceholder)
			continue
		}
		if strings.HasPrefix(segment[i:], "[redacted]") {
			b.WriteString("[redacted]")
			i += len("[redacted]")
			continue
		}
		matched := false
		for _, candidate := range candidates {
			end := i + len(candidate.value)
			if end <= len(segment) &&
				segment[i:end] == candidate.value &&
				(!candidate.bounded || hasTokenBoundaries(segment, i, end)) {
				b.WriteString("[redacted]")
				i = end
				matched = true
				break
			}
		}
		if !matched {
			b.WriteByte(segment[i])
			i++
		}
	}
	return b.String()
}

// scrubOutsideURLSpans scrubs residual secrets outside already
// sanitized HTTP(S) URL spans so hostnames and schemes stay intact.
func scrubOutsideURLSpans(text string, redactedURLs []string) string {
	candidates := collectURLSecretCandidates(redactedURLs)
	if len(candidates) == 0 {
		return text
	}
	return scrubOutsideURLSpansWithCandidates(text, candidates)
}

func scrubOutsideURLSpansWithCandidates(text string, candidates []secretCandidate) string {
	matches := httpURLPattern.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return scrubSegmentWithCandidates(text, candidates)
	}
	var b strings.Builder
	b.Grow(len(text))
	pos := 0
	for _, m := range matches {
		b.WriteString(scrubSegmentWithCandidates(text[pos:m[0]], candidates))
		raw := text[m[0]:m[1]]
		head, tail := splitURLSpan(raw)
		trimmed := strings.TrimRight(head, trailingURLPunctuation)
		b.WriteString(trimmed)
		if len(trimmed) < len(head) {
			b.WriteString(scrubSegmentWithCandidates(head[len(trimmed):], candidates))
		}
		if tail != "" {
			b.WriteString(scrubOutsideURLSpansWithCandidates(tail, candidates))
		}
		pos = m[1]
	}
	b.WriteString(scrubSegmentWithCandidates(text[pos:], candidates))
	return b.String()
}

func redactJSONPayload(body []byte, extraRedactedURLs ...string) (string, bool) {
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

	redactedURLs := slices.Clone(extraRedactedURLs)
	sanitized, ok := redactJSONValue(decoded, 0, &redactedURLs)
	if !ok {
		return "", false
	}
	if candidates := collectURLSecretCandidates(redactedURLs); len(candidates) > 0 {
		sanitized, ok = scrubJSONValue(sanitized, 0, candidates)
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
		redacted := RedactConnectionStrings(val)
		redacted, urls := redactHTTPURLSpans(redacted)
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
			rk := RedactConnectionStrings(k)
			rk, kURLs := redactHTTPURLSpans(rk)
			*redactedURLs = append(*redactedURLs, kURLs...)
			if isConnectionStringFieldName(k) {
				if val[k] == nil {
					out[rk] = nil
				} else {
					out[rk] = redactedFieldValue
				}
				continue
			}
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

func scrubJSONValue(v any, depth int, candidates []secretCandidate) (any, bool) {
	if depth > maxJSONRedactDepth {
		return nil, false
	}
	switch val := v.(type) {
	case string:
		return scrubOutsideURLSpansWithCandidates(val, candidates), true
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			sanitized, ok := scrubJSONValue(item, depth+1, candidates)
			if !ok {
				return nil, false
			}
			out[i] = sanitized
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(val))
		for _, k := range slices.Sorted(maps.Keys(val)) {
			sk := scrubOutsideURLSpansWithCandidates(k, candidates)
			sv, ok := scrubJSONValue(val[k], depth+1, candidates)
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
	if respErr.RawResponse == nil {
		var buf strings.Builder
		if respErr.StatusCode != 0 {
			fmt.Fprintf(&buf, "RESPONSE %d\n", respErr.StatusCode)
		}
		writeSafeErrorCode(&buf, respErr.ErrorCode)
		return strings.TrimRight(buf.String(), "\n")
	}
	return safeHTTPResponseMessage(respErr.RawResponse, respErr.ErrorCode, true)
}

// safeHTTPResponseMessage formats an HTTP error response after decoding JSON
// bodies so escaped URLs and residual URL secrets are redacted. Non-JSON bodies
// are omitted in favor of safe request, status, and request ID metadata.
func safeHTTPResponseMessage(resp *http.Response, errorCode string, includeErrorCode bool) string {
	if resp == nil {
		return ""
	}
	var buf strings.Builder
	var extraRedactedURLs []string
	if resp.Request != nil && resp.Request.URL != nil {
		rawReqURL := resp.Request.URL.String()
		redactedReqURL := RedactURL(rawReqURL)
		if redactedReqURL != rawReqURL {
			extraRedactedURLs = append(extraRedactedURLs, rawReqURL)
		}
		fmt.Fprintf(
			&buf,
			"%s %s\n",
			resp.Request.Method,
			redactedReqURL,
		)
	} else {
		buf.WriteString("Request information not available\n")
	}
	buf.WriteString(responseErrorSeparator + "\n")
	if resp.Status != "" {
		fmt.Fprintf(
			&buf,
			"RESPONSE %d: %s\n",
			resp.StatusCode,
			RedactText(resp.Status),
		)
	} else {
		fmt.Fprintf(&buf, "RESPONSE %d\n", resp.StatusCode)
	}
	if includeErrorCode {
		writeSafeErrorCode(&buf, errorCode)
	}
	if reqID := extractSafeRequestID(resp.Header); reqID != "" {
		fmt.Fprintf(&buf, "REQUEST ID: %s\n", reqID)
	}
	buf.WriteString(responseErrorSeparator + "\n")

	var body []byte
	var bodyErr error
	if resp.Body != nil {
		body, bodyErr = runtime.Payload(resp)
	}
	switch {
	case bodyErr != nil:
		buf.WriteString("Error reading response body\n")
	case len(bytes.TrimSpace(body)) == 0:
		buf.WriteString("Response contained no body\n")
	default:
		if formatted, ok := redactJSONPayload(body, extraRedactedURLs...); ok {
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

// SafeErrorMessage renders err for logs or user-facing diagnostics without
// exposing raw non-JSON response bodies, credentials, or connection strings.
func SafeErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	if respErr, ok := errors.AsType[*azcore.ResponseError](err); ok {
		return safeResponseErrorMessage(respErr)
	}
	if authErr, ok := errors.AsType[*azidentity.AuthenticationFailedError](err); ok &&
		authErr.RawResponse != nil {
		return safeHTTPResponseMessage(authErr.RawResponse, "", false)
	}
	return safeErrorMessage(err)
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

	// Phase 1b: redact connection strings and remaining HTTP(S) URLs strictly by span.
	text = RedactConnectionStrings(text)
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
