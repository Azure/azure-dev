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
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
)

const (
	redactedURLPlaceholder              = "[redacted-url]"
	redactedConnectionStringPlaceholder = "[redacted-connection-string]"
	redactedLimitPlaceholder            = "[redacted: exceeds redaction limit]"
	redactedFieldValue                  = "REDACTED"
	trailingURLPunctuation              = ".,;:)]}\\'"
	maxJSONRedactDepth                  = 128
	maxRedactJSONBodyBytes              = 256 * 1024
	maxRedactTextBytes                  = 256 * 1024
	maxRedactedURLs                     = 64
	maxURLSpans                         = 256
	maxURLQueryParams                   = 128
	maxSecretCandidates                 = 512
	maxScrubEvaluations                 = 250_000
	responseErrorSeparator              = "--------------------------------------------------------------------------------"
	httpURLSchemePrefixExpr             = `(?:[hH]|\\{1,2}u00[46]8)` +
		`(?:[tT]|\\{1,2}u00[57]4){2}` +
		`(?:[pP]|\\{1,2}u00[57]0)` +
		`(?:[sS]|\\{1,2}u00[57]3)?` +
		`(?::|\\{1,2}u003[aA])` +
		`(?:/|\\{1,2}/|\\{1,2}u002[fF]){2}`
)

var (
	httpURLSchemePrefixPattern     = regexp.MustCompile(httpURLSchemePrefixExpr)
	httpURLPattern                 = regexp.MustCompile(httpURLSchemePrefixExpr + `[^\s"<>]+`)
	connectionStringFieldRegex     = regexp.MustCompile(`^(?i:[\w-]*connection[_-]?strings?)$`)
	connectionStringJSONRegex      = regexp.MustCompile(`("(?i:[\w-]*connection[_-]?strings?)"\s*:\s*)"(?:\\.|[^"\\])*"`)
	credentialFieldRegex           = regexp.MustCompile(`^(?i:[\w-]*credentials?)$`)
	credentialFieldJSONPrefixRegex = regexp.MustCompile(`"(?i:[\w-]*credentials?)"[ \t]*:[ \t]*`)
	connectionStringKeyNormalizer  = strings.NewReplacer("_", "", "-", "", " ", "", "\t", "")
	// Ordered longest-first when names share a prefix.
	connectionStringMultiWordKeys = [][]string{
		{"Shared", "Access", "Key", "Name"},
		{"Shared", "Access", "Key"},
		{"Shared", "Access", "Signature"},
		{"Persist", "Security", "Info"},
		{"Trust", "Server", "Certificate"},
		{"Data", "Source"},
		{"Initial", "Catalog"},
		{"User", "ID"},
		{"Integrated", "Security"},
		{"Application", "Name"},
		{"Application", "Intent"},
		{"Connect", "Timeout"},
		{"Command", "Timeout"},
		{"Account", "Name"},
		{"Account", "Key"},
		{"Access", "Key"},
		{"Client", "Secret"},
		{"Api", "Key"},
		{"Primary", "Key"},
		{"Secondary", "Key"},
		{"Master", "Key"},
	}
	connectionStringSecretKeys = []string{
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
	freeformConnectionSecretKeys = []string{
		"Password",
		"Pwd",
		"Secret",
		"ClientSecret",
		"ApiKey",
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
	return redactRawConnectionStrings(text)
}

func isConnectionStringFieldName(name string) bool {
	return connectionStringFieldRegex.MatchString(name)
}

func isCredentialFieldName(name string) bool {
	return credentialFieldRegex.MatchString(name)
}

// redactJSONCredentialFields masks raw JSON credential values.
func redactJSONCredentialFields(text string) string {
	if !strings.Contains(strings.ToLower(text), "credential") {
		return text
	}
	var b strings.Builder
	pos := 0
	changed := false
	for pos < len(text) {
		loc := credentialFieldJSONPrefixRegex.FindStringIndex(text[pos:])
		if loc == nil {
			break
		}
		valStart := pos + loc[1]
		if valStart >= len(text) {
			break
		}
		if hasJSONNullPrefix(text[valStart:]) {
			if changed {
				b.WriteString(text[pos : valStart+4])
			}
			pos = valStart + 4
			continue
		}
		valEnd, ok := scanJSONValueEnd(text, valStart)
		if !ok {
			if changed {
				b.WriteString(text[pos:valStart])
			}
			pos = valStart
			continue
		}
		if !changed {
			b.Grow(len(text))
			b.WriteString(text[:pos])
			changed = true
		}
		b.WriteString(text[pos:valStart])
		b.WriteByte('"')
		b.WriteString(redactedFieldValue)
		b.WriteByte('"')
		pos = valEnd
	}
	if !changed {
		return text
	}
	b.WriteString(text[pos:])
	return b.String()
}

func hasJSONNullPrefix(s string) bool {
	if !strings.HasPrefix(s, "null") {
		return false
	}
	if len(s) == 4 {
		return true
	}
	next := s[4]
	return !(isASCIILetter(next) || (next >= '0' && next <= '9') || next == '_')
}

// scanJSONValueEnd finds the end of a JSON string, object, or array.
// Unterminated values fail closed to the line end or EOF.
func scanJSONValueEnd(s string, start int) (int, bool) {
	if start >= len(s) {
		return start, false
	}
	switch s[start] {
	case '"':
		return scanJSONStringValueEnd(s, start), true
	case '{', '[':
		return scanJSONCompositeValueEnd(s, start), true
	default:
		return start, false
	}
}

func scanJSONStringValueEnd(s string, start int) int {
	for i := start + 1; i < len(s); i++ {
		if s[i] == '\r' || s[i] == '\n' {
			return i
		}
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == '"' {
			return i + 1
		}
	}
	return len(s)
}

func scanJSONCompositeValueEnd(s string, start int) int {
	depth := 0
	inString := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inString {
			if c == '\r' || c == '\n' {
				return i
			}
			if c == '\\' {
				i++
				continue
			}
			if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(s)
}

// redactRawConnectionStrings scans text linearly for connection
// strings containing secret keys.
func redactRawConnectionStrings(text string) string {
	if !strings.ContainsRune(text, ';') || !strings.ContainsRune(text, '=') {
		return text
	}
	var b strings.Builder
	changed := false
	pos := 0
	for pos < len(text) {
		if (pos == 0 || !isConnKeyChar(text[pos-1])) && isASCIILetter(text[pos]) {
			spanEnd, redact, failClosed := scanConnectionStringSpan(text, pos)
			if spanEnd > pos {
				if redact {
					if !changed {
						b.Grow(len(text))
						b.WriteString(text[:pos])
						changed = true
					}
					span := text[pos:spanEnd]
					suffix := ""
					if !failClosed {
						trimmed := strings.TrimRight(span, ".,)]}")
						suffix = span[len(trimmed):]
					}
					b.WriteString(redactedConnectionStringPlaceholder)
					b.WriteString(suffix)
				} else if changed {
					b.WriteString(text[pos:spanEnd])
				}
				pos = spanEnd
				continue
			}
		}
		next := pos + 1
		if isConnKeyChar(text[pos]) {
			for next < len(text) && isConnKeyChar(text[next]) {
				next++
			}
		}
		if changed {
			b.WriteString(text[pos:next])
		}
		pos = next
	}
	if !changed {
		return text
	}
	return b.String()
}

func scanConnectionStringSpan(text string, start int) (int, bool, bool) {
	pos := start
	spanEnd := start
	pairs := 0
	hasSecret := false
	failClosed := false

	for pos < len(text) {
		key, eqIdx, ok := matchConnectionStringKey(text, pos, pairs > 0)
		if !ok {
			break
		}
		valStart := skipHorizontalSpace(text, eqIdx+1)
		valEnd, nonEmpty, hasSemi, segFailClosed := scanConnectionStringValue(
			text, valStart, key, pairs,
		)
		if valEnd < valStart {
			break
		}
		pairs++
		if nonEmpty && isConnectionStringSecretKey(key) {
			hasSecret = true
		}
		if segFailClosed {
			failClosed = true
		}
		if hasSemi {
			spanEnd = valEnd + 1
			pos = skipHorizontalSpace(text, spanEnd)
			continue
		}
		spanEnd = valEnd
		break
	}
	if pairs < 2 {
		return spanEnd, false, false
	}
	if hasSecret && !failClosed {
		// Verify trimming trailing punctuation still leaves a value.
		trimmed := strings.TrimRight(text[start:spanEnd], ".,)]}")
		if !hasNonEmptyTrimmedSecret(trimmed) {
			return spanEnd, false, false
		}
	}
	return spanEnd, hasSecret, failClosed
}

// hasNonEmptyTrimmedSecret checks whether the trimmed final segment
// still holds a non-empty secret when the trailing pair was a secret.
func hasNonEmptyTrimmedSecret(trimmed string) bool {
	if trimmed == "" {
		return false
	}
	// If any earlier segment already had a non-empty secret, keep it.
	// Re-checking via scan on the trimmed span handles trailing dots.
	pos := 0
	pairs := 0
	hasSecret := false
	for pos < len(trimmed) {
		key, eqIdx, ok := matchConnectionStringKey(trimmed, pos, pairs > 0)
		if !ok {
			break
		}
		valStart := skipHorizontalSpace(trimmed, eqIdx+1)
		valEnd, nonEmpty, hasSemi, _ := scanConnectionStringValue(
			trimmed, valStart, key, pairs,
		)
		if valEnd < valStart {
			break
		}
		pairs++
		if nonEmpty && isConnectionStringSecretKey(key) {
			hasSecret = true
		}
		if hasSemi {
			pos = skipHorizontalSpace(trimmed, valEnd+1)
			continue
		}
		break
	}
	return pairs >= 2 && hasSecret
}

func matchConnectionStringKey(
	text string,
	start int,
	allowGenericMultiWord bool,
) (string, int, bool) {
	if start >= len(text) || !isASCIILetter(text[start]) {
		return "", -1, false
	}
	for _, words := range connectionStringMultiWordKeys {
		if end, ok := matchWordSequence(text, start, words); ok {
			eqIdx := skipHorizontalSpace(text, end)
			if eqIdx < len(text) && text[eqIdx] == '=' {
				return text[start:end], eqIdx, true
			}
		}
	}
	// Single-word key (or up to 4 words after a semicolon).
	end := start + 1
	for end < len(text) && isConnKeyChar(text[end]) {
		end++
	}
	eqIdx := skipHorizontalSpace(text, end)
	if eqIdx < len(text) && text[eqIdx] == '=' {
		return text[start:end], eqIdx, true
	}
	if !allowGenericMultiWord {
		return "", -1, false
	}
	wordEnd := end
	for range 3 {
		nextWord := skipHorizontalSpace(text, wordEnd)
		if nextWord == wordEnd || nextWord >= len(text) || !isASCIILetter(text[nextWord]) {
			break
		}
		wordEnd = nextWord + 1
		for wordEnd < len(text) && isConnKeyChar(text[wordEnd]) {
			wordEnd++
		}
		eqIdx = skipHorizontalSpace(text, wordEnd)
		if eqIdx < len(text) && text[eqIdx] == '=' {
			return text[start:wordEnd], eqIdx, true
		}
	}
	return "", -1, false
}

func matchWordSequence(text string, start int, words []string) (int, bool) {
	pos := start
	for i, w := range words {
		if i > 0 {
			next := skipHorizontalSpace(text, pos)
			if next == pos {
				return -1, false
			}
			pos = next
		}
		if pos+len(w) > len(text) || !strings.EqualFold(text[pos:pos+len(w)], w) {
			return -1, false
		}
		pos += len(w)
		if pos < len(text) && isConnKeyChar(text[pos]) {
			return -1, false
		}
	}
	return pos, true
}

func scanConnectionStringValue(
	text string,
	valStart int,
	key string,
	priorPairs int,
) (int, bool, bool, bool) {
	if valStart >= len(text) {
		return valStart, false, false, false
	}
	// Quoted values: '...', "...", or \"...\".
	if text[valStart] == '\'' || text[valStart] == '"' {
		return scanQuotedConnectionValue(text, valStart, text[valStart], key)
	}
	if text[valStart] == '\\' && valStart+1 < len(text) && text[valStart+1] == '"' {
		return scanJSONQuotedConnectionValue(text, valStart, key)
	}
	normalized := connectionStringKeyNormalizer.Replace(key)
	if strings.EqualFold(normalized, "SharedAccessSignature") {
		return scanSASConnectionValue(text, valStart)
	}
	return scanUnquotedConnectionValue(text, valStart, key, priorPairs)
}

func scanQuotedConnectionValue(
	text string,
	valStart int,
	quote byte,
	key string,
) (int, bool, bool, bool) {
	i := valStart + 1
	for i < len(text) {
		if text[i] == '\r' || text[i] == '\n' {
			break
		}
		if text[i] == '\\' && i+1 < len(text) {
			i += 2
			continue
		}
		if text[i] == quote {
			if i+1 < len(text) && text[i+1] == quote {
				i += 2
				continue
			}
			end := i + 1
			nonEmpty := i > valStart+1
			afterSpace := skipHorizontalSpace(text, end)
			if afterSpace < len(text) && text[afterSpace] == ';' {
				return afterSpace, nonEmpty, true, false
			}
			return end, nonEmpty, false, false
		}
		i++
	}
	if isConnectionStringSecretKey(key) {
		return i, i > valStart+1, false, true
	}
	return -1, false, false, false
}

func scanJSONQuotedConnectionValue(
	text string,
	valStart int,
	key string,
) (int, bool, bool, bool) {
	i := valStart + 2
	for i < len(text) {
		if text[i] == '\r' || text[i] == '\n' {
			break
		}
		if text[i] == '\\' {
			if i+3 < len(text) &&
				text[i+1] == '\\' && text[i+2] == '\\' && text[i+3] == '"' {
				i += 4
				continue
			}
			if i+1 < len(text) && text[i+1] == '"' {
				if i > valStart+2 && i+3 < len(text) &&
					text[i+2] == '\\' && text[i+3] == '"' {
					i += 4
					continue
				}
				end := i + 2
				nonEmpty := i > valStart+2
				afterSpace := skipHorizontalSpace(text, end)
				if afterSpace < len(text) && text[afterSpace] == ';' {
					return afterSpace, nonEmpty, true, false
				}
				return end, nonEmpty, false, false
			}
			if i+1 < len(text) {
				i += 2
				continue
			}
		}
		i++
	}
	if isConnectionStringSecretKey(key) {
		return i, i > valStart+2, false, true
	}
	return -1, false, false, false
}

func scanSASConnectionValue(text string, valStart int) (int, bool, bool, bool) {
	i := valStart
	const prefix = "SharedAccessSignature"
	if i+len(prefix) < len(text) &&
		strings.EqualFold(text[i:i+len(prefix)], prefix) &&
		(text[i+len(prefix)] == ' ' || text[i+len(prefix)] == '\t') {
		i = skipHorizontalSpace(text, i+len(prefix))
	}
	tokenStart := i
	for i < len(text) {
		c := text[i]
		if c == ';' || c == ' ' || c == '\t' || c == '\r' || c == '\n' ||
			c == '"' || c == '\'' || c == '<' || c == '>' {
			break
		}
		if c == '\\' && isJSONBoundaryEscapeAt(text, i) {
			break
		}
		i++
	}
	nonEmpty := i > tokenStart
	afterSpace := skipHorizontalSpace(text, i)
	if afterSpace < len(text) && text[afterSpace] == ';' {
		return afterSpace, nonEmpty, true, false
	}
	return i, nonEmpty, false, false
}

func scanUnquotedConnectionValue(
	text string,
	valStart int,
	key string,
	priorPairs int,
) (int, bool, bool, bool) {
	semiIdx := -1
	firstSpaceIdx := -1
	hasEqAfterSpaceBeforeSemi := false
	i := valStart
	for i < len(text) {
		c := text[i]
		if c == '\r' || c == '\n' || c == '"' || c == '\'' || c == '<' || c == '>' {
			break
		}
		if c == '\\' && isJSONBoundaryEscapeAt(text, i) {
			break
		}
		if c == ';' {
			semiIdx = i
			break
		}
		if c == ' ' || c == '\t' {
			if firstSpaceIdx < 0 {
				firstSpaceIdx = i
			}
		} else if c == '=' && firstSpaceIdx >= 0 {
			hasEqAfterSpaceBeforeSemi = true
		}
		i++
	}
	hardEnd := i
	freeform := isFreeformSecretKey(key)

	if semiIdx >= 0 {
		if firstSpaceIdx >= 0 && hasEqAfterSpaceBeforeSemi && !freeform {
			val := strings.TrimSpace(text[valStart:firstSpaceIdx])
			return firstSpaceIdx, val != "", false, false
		}
		val := strings.TrimSpace(text[valStart:semiIdx])
		return semiIdx, val != "", true, false
	}

	// Trailing unquoted freeform secret fails closed to boundaries.
	if freeform && priorPairs >= 1 {
		val := strings.TrimSpace(text[valStart:hardEnd])
		return hardEnd, val != "", false, val != ""
	}
	valEnd := hardEnd
	if firstSpaceIdx >= 0 {
		valEnd = firstSpaceIdx
	}
	val := strings.TrimSpace(text[valStart:valEnd])
	return valEnd, val != "", false, false
}

func isJSONBoundaryEscapeAt(s string, i int) bool {
	if i+1 >= len(s) || s[i] != '\\' {
		return false
	}
	switch s[i+1] {
	case '"', 'n', 'r', 't', 'b', 'f':
		return true
	case 'u':
		if i+6 <= len(s) {
			_, err := strconv.ParseUint(s[i+2:i+6], 16, 16)
			return err == nil
		}
		return false
	case '\\':
		if i+2 < len(s) {
			switch s[i+2] {
			case '"', 'n', 'r', 't', 'b', 'f':
				return true
			case 'u':
				if i+7 <= len(s) {
					_, err := strconv.ParseUint(s[i+3:i+7], 16, 16)
					return err == nil
				}
			}
		}
		return false
	default:
		return false
	}
}

func skipHorizontalSpace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return i
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isConnKeyChar(b byte) bool {
	return isASCIILetter(b) || (b >= '0' && b <= '9') || b == '_' || b == '.' || b == '-'
}

func isFreeformSecretKey(key string) bool {
	normalized := connectionStringKeyNormalizer.Replace(key)
	for _, secretKey := range freeformConnectionSecretKeys {
		if strings.EqualFold(normalized, secretKey) {
			return true
		}
	}
	return false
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

// RedactText redacts connection strings, embedded HTTP(S) URLs, and
// residual URL secrets echoed elsewhere in text.
func RedactText(text string) string {
	if len(text) > maxRedactTextBytes {
		return redactedLimitPlaceholder
	}
	text = RedactConnectionStrings(text)
	text = redactJSONCredentialFields(text)
	spanBudget := maxURLSpans
	redacted, urls, ok := redactHTTPURLSpansWithBudget(text, &spanBudget)
	if !ok {
		return redactedLimitPlaceholder
	}
	if len(urls) == 0 {
		return redacted
	}
	scrubbed, ok := scrubOutsideURLSpans(redacted, urls)
	if !ok {
		return redactedLimitPlaceholder
	}
	return scrubbed
}

func redactHTTPURLSpansWithBudget(
	text string,
	spanBudget *int,
) (string, []string, bool) {
	matches := httpURLPattern.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return text, nil, true
	}
	var b strings.Builder
	b.Grow(len(text))
	var redactedURLs []string
	pos := 0
	for _, m := range matches {
		b.WriteString(text[pos:m[0]])
		raw := text[m[0]:m[1]]
		if !redactRawURLToken(raw, &b, &redactedURLs, spanBudget) {
			return "", nil, false
		}
		pos = m[1]
	}
	b.WriteString(text[pos:])
	return b.String(), redactedURLs, true
}

func redactRawURLToken(
	raw string,
	out *strings.Builder,
	redactedURLs *[]string,
	spanBudget *int,
) bool {
	offset := 0
	delimIdx := -2
	for offset < len(raw) {
		urlStart, schemeEnd, found := nextURLPrefixInToken(raw, offset)
		if !found {
			out.WriteString(raw[offset:])
			return true
		}
		if urlStart > offset {
			out.WriteString(raw[offset:urlStart])
		}
		*spanBudget--
		if *spanBudget < 0 {
			return false
		}
		spanEnd := nextURLSpanEnd(raw, urlStart, schemeEnd, &delimIdx)
		head := raw[urlStart:spanEnd]
		trimmed := strings.TrimRight(head, trailingURLPunctuation)
		suffix := head[len(trimmed):]

		candidate := trimmed
		if strings.ContainsRune(trimmed, '\\') {
			decoded, ok := decodeJSONEscapedURL(trimmed)
			if !ok {
				out.WriteString(redactedURLPlaceholder)
				out.WriteString(suffix)
				offset = spanEnd
				continue
			}
			candidate = decoded
		}

		redacted := RedactURL(candidate)
		if redacted != candidate {
			*redactedURLs = append(*redactedURLs, candidate)
		}
		out.WriteString(redacted)
		out.WriteString(suffix)
		offset = spanEnd
	}
	return true
}

func nextURLPrefixInToken(raw string, offset int) (int, int, bool) {
	loc := httpURLSchemePrefixPattern.FindStringIndex(raw[offset:])
	if loc == nil {
		return -1, -1, false
	}
	return offset + loc[0], offset + loc[1], true
}

// nextURLSpanEnd finds the end of one URL span in raw starting at
// urlStart without scanning earlier bytes or delimiters again.
func nextURLSpanEnd(
	raw string,
	urlStart, schemeEnd int,
	delimIdx *int,
) int {
	if *delimIdx == -2 || (*delimIdx >= 0 && *delimIdx < urlStart) {
		*delimIdx = findJSONDelimiterEscapeIndex(raw, urlStart)
	}
	limit := len(raw)
	if *delimIdx >= 0 && *delimIdx < limit {
		limit = *delimIdx
	}
	hasQueryOrFrag := false
	prevPos := schemeEnd
	searchPos := schemeEnd
	for searchPos < limit {
		next := httpURLSchemePrefixPattern.FindStringIndex(raw[searchPos:limit])
		if next == nil {
			break
		}
		idx := searchPos + next[0]
		if !hasQueryOrFrag && strings.ContainsAny(raw[prevPos:idx], "?#") {
			hasQueryOrFrag = true
		}
		prevPos = idx
		if !hasQueryOrFrag {
			return idx
		}
		prev := raw[idx-1]
		if prev != '=' && prev != '?' && prev != '&' && prev != '#' {
			return idx
		}
		searchPos += next[1]
	}
	return limit
}

// findJSONDelimiterEscapeIndex finds the earliest JSON escape at or
// after start that decodes to whitespace or a URL boundary delimiter.
func findJSONDelimiterEscapeIndex(s string, start int) int {
	for i := start; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			continue
		}
		switch s[i+1] {
		case '\\':
			if i+2 < len(s) {
				switch s[i+2] {
				case 'n', 'r', 't', 'b', 'f', '"':
					return i
				case 'u':
					if i+7 <= len(s) {
						code, err := strconv.ParseUint(s[i+3:i+7], 16, 16)
						if err == nil && isURLBoundaryRune(rune(code)) {
							return i
						}
						i += 6
						continue
					}
				}
			}
			i++
		case 'n', 'r', 't', 'b', 'f', '"':
			return i
		case 'u':
			if i+6 <= len(s) {
				code, err := strconv.ParseUint(s[i+2:i+6], 16, 16)
				if err == nil && isURLBoundaryRune(rune(code)) {
					return i
				}
				i += 5
			}
		}
	}
	return -1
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
		decoded, ok := decodeJSONStringEscapes(current)
		if !ok {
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

// decodeJSONStringEscapes decodes a JSON string body without outer
// quotes, failing closed on unescaped quotes or invalid escapes.
func decodeJSONStringEscapes(raw string) (string, bool) {
	var out strings.Builder
	out.Grow(len(raw))
	for i := 0; i < len(raw); {
		b := raw[i]
		if b < 0x20 || b == '"' {
			return "", false
		}
		if b != '\\' {
			out.WriteByte(b)
			i++
			continue
		}
		if i+1 >= len(raw) {
			return "", false
		}
		switch raw[i+1] {
		case '"', '\\', '/':
			out.WriteByte(raw[i+1])
			i += 2
		case 'b':
			out.WriteByte('\b')
			i += 2
		case 'f':
			out.WriteByte('\f')
			i += 2
		case 'n':
			out.WriteByte('\n')
			i += 2
		case 'r':
			out.WriteByte('\r')
			i += 2
		case 't':
			out.WriteByte('\t')
			i += 2
		case 'u':
			r, ok := parseJSONHex4(raw, i+2)
			if !ok {
				return "", false
			}
			i += 6
			if utf16.IsSurrogate(r) {
				if r >= 0xDC00 || i+6 > len(raw) || raw[i] != '\\' || raw[i+1] != 'u' {
					return "", false
				}
				r2, ok := parseJSONHex4(raw, i+2)
				if !ok || r2 < 0xDC00 || r2 > 0xDFFF {
					return "", false
				}
				r = utf16.DecodeRune(r, r2)
				i += 6
			}
			out.WriteRune(r)
		default:
			return "", false
		}
	}
	return out.String(), true
}

func parseJSONHex4(s string, start int) (rune, bool) {
	if start+4 > len(s) {
		return 0, false
	}
	var val rune
	for i := range 4 {
		c := s[start+i]
		val <<= 4
		switch {
		case c >= '0' && c <= '9':
			val |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			val |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			val |= rune(c-'A') + 10
		default:
			return 0, false
		}
	}
	return val, true
}

type secretCandidate struct {
	value   string
	bounded bool
}

type candidateSet struct {
	byFirstByte [256][]secretCandidate
	count       int
}

func collectURLSecretCandidates(redactedURLs []string) (candidateSet, bool) {
	byValue := make(map[string]bool)
	budgetExceeded := false
	add := func(val string, bounded bool) {
		if budgetExceeded || val == "" || isNonSecretToken(val) {
			return
		}
		if bounded && (len(val) < 2 || !containsAlphaNum(val)) {
			return
		}
		prevBounded, exists := byValue[val]
		if !exists && len(byValue) >= maxSecretCandidates {
			budgetExceeded = true
			return
		}
		if !exists || (prevBounded && !bounded) {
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
	seen := make(map[string]struct{}, min(len(queue), maxRedactedURLs))
	embeddedSpanBudget := maxURLSpans
	enqueueEmbeddedURLs := func(val string) {
		if budgetExceeded || val == "" || !httpURLSchemePrefixPattern.MatchString(val) {
			return
		}
		_, embedded, ok := redactHTTPURLSpansWithBudget(val, &embeddedSpanBudget)
		if !ok {
			budgetExceeded = true
			return
		}
		for _, nested := range embedded {
			if _, exists := seen[nested]; !exists {
				queue = append(queue, nested)
			}
		}
	}

	totalParams := 0
	for len(queue) > 0 {
		rawURL := queue[0]
		queue = queue[1:]
		if _, exists := seen[rawURL]; exists {
			continue
		}
		if len(seen) >= maxRedactedURLs {
			return candidateSet{}, false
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
			totalParams++
			if totalParams > maxURLQueryParams {
				return candidateSet{}, false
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
			if budgetExceeded {
				return candidateSet{}, false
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
		if budgetExceeded {
			return candidateSet{}, false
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

	var set candidateSet
	set.count = len(candidates)
	for _, c := range candidates {
		if c.value != "" {
			b := c.value[0]
			set.byFirstByte[b] = append(set.byFirstByte[b], c)
		}
	}
	return set, true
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

func scrubSegmentWithCandidates(
	segment string,
	set *candidateSet,
	evalBudget *int,
) (string, bool) {
	if segment == "" || set.count == 0 {
		return segment, true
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
		for _, candidate := range set.byFirstByte[segment[i]] {
			*evalBudget--
			if *evalBudget < 0 {
				return "", false
			}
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
	return b.String(), true
}

// scrubOutsideURLSpans scrubs residual secrets outside already
// sanitized HTTP(S) URL authorities while still scrubbing URL paths.
func scrubOutsideURLSpans(text string, redactedURLs []string) (string, bool) {
	if len(redactedURLs) == 0 {
		return text, true
	}
	set, ok := collectURLSecretCandidates(redactedURLs)
	if !ok {
		return "", false
	}
	if set.count == 0 {
		return text, true
	}
	budget := maxScrubEvaluations
	spanBudget := maxURLSpans
	return scrubOutsideURLSpansWithCandidates(text, &set, &budget, &spanBudget)
}

func scrubOutsideURLSpansWithCandidates(
	text string,
	set *candidateSet,
	evalBudget *int,
	spanBudget *int,
) (string, bool) {
	matches := httpURLPattern.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return scrubSegmentWithCandidates(text, set, evalBudget)
	}
	var b strings.Builder
	b.Grow(len(text))
	pos := 0
	for _, m := range matches {
		before, ok := scrubSegmentWithCandidates(text[pos:m[0]], set, evalBudget)
		if !ok {
			return "", false
		}
		b.WriteString(before)
		raw := text[m[0]:m[1]]
		if !scrubRawURLToken(raw, set, evalBudget, spanBudget, &b) {
			return "", false
		}
		pos = m[1]
	}
	after, ok := scrubSegmentWithCandidates(text[pos:], set, evalBudget)
	if !ok {
		return "", false
	}
	b.WriteString(after)
	return b.String(), true
}

func scrubRawURLToken(
	raw string,
	set *candidateSet,
	evalBudget *int,
	spanBudget *int,
	out *strings.Builder,
) bool {
	offset := 0
	delimIdx := -2
	for offset < len(raw) {
		urlStart, schemeEnd, found := nextURLPrefixInToken(raw, offset)
		if !found {
			tail, ok := scrubSegmentWithCandidates(raw[offset:], set, evalBudget)
			if !ok {
				return false
			}
			out.WriteString(tail)
			return true
		}
		if urlStart > offset {
			gap, ok := scrubSegmentWithCandidates(raw[offset:urlStart], set, evalBudget)
			if !ok {
				return false
			}
			out.WriteString(gap)
		}
		*spanBudget--
		if *spanBudget < 0 {
			return false
		}
		spanEnd := nextURLSpanEnd(raw, urlStart, schemeEnd, &delimIdx)
		head := raw[urlStart:spanEnd]
		trimmed := strings.TrimRight(head, trailingURLPunctuation)
		scrubbedURL, ok := scrubURLPathWithCandidates(trimmed, set, evalBudget)
		if !ok {
			return false
		}
		out.WriteString(scrubbedURL)
		if len(trimmed) < len(head) {
			punct, ok := scrubSegmentWithCandidates(head[len(trimmed):], set, evalBudget)
			if !ok {
				return false
			}
			out.WriteString(punct)
		}
		offset = spanEnd
	}
	return true
}

// scrubURLPathWithCandidates preserves scheme and hostname while
// scrubbing echoed secret candidates from the URL path component.
func scrubURLPathWithCandidates(
	rawURL string,
	set *candidateSet,
	evalBudget *int,
) (string, bool) {
	schemeSep := strings.Index(rawURL, "://")
	if schemeSep < 0 {
		return rawURL, true
	}
	afterScheme := rawURL[schemeSep+3:]
	pathRel := strings.IndexAny(afterScheme, "/?#")
	if pathRel < 0 {
		return rawURL, true
	}
	splitIdx := schemeSep + 3 + pathRel
	prefix := rawURL[:splitIdx]
	pathPart := rawURL[splitIdx:]

	scrubbedPath, ok := scrubSegmentWithCandidates(pathPart, set, evalBudget)
	if !ok {
		return "", false
	}
	if decoded, err := url.PathUnescape(scrubbedPath); err == nil && decoded != scrubbedPath {
		scrubbedDecoded, ok := scrubSegmentWithCandidates(decoded, set, evalBudget)
		if !ok {
			return "", false
		}
		if scrubbedDecoded != decoded {
			return redactedURLPlaceholder, true
		}
	}
	return prefix + scrubbedPath, true
}

type redactPayloadStatus int

const (
	redactPayloadOK redactPayloadStatus = iota
	redactPayloadNotJSON
	redactPayloadBudgetExceeded
)

func redactJSONPayloadWithStatus(
	body []byte,
	extraRedactedURLs ...string,
) (string, redactPayloadStatus) {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) == 0 {
		return "", redactPayloadNotJSON
	}
	if len(trimmed) > maxRedactJSONBodyBytes {
		return "", redactPayloadBudgetExceeded
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return "", redactPayloadNotJSON
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return "", redactPayloadNotJSON
	}

	redactedURLs := slices.Clone(extraRedactedURLs)
	spanBudget := maxURLSpans
	sanitized, status := redactJSONValue(decoded, 0, &redactedURLs, &spanBudget)
	if status != redactPayloadOK {
		return "", status
	}
	if len(redactedURLs) > 0 {
		set, ok := collectURLSecretCandidates(redactedURLs)
		if !ok {
			return "", redactPayloadBudgetExceeded
		}
		if set.count > 0 {
			budget := maxScrubEvaluations
			scrubSpanBudget := maxURLSpans
			sanitized, ok = scrubJSONValue(sanitized, 0, &set, &budget, &scrubSpanBudget)
			if !ok {
				return "", redactPayloadBudgetExceeded
			}
		}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(sanitized); err != nil {
		return "", redactPayloadNotJSON
	}
	return strings.TrimRight(buf.String(), "\n"), redactPayloadOK
}

func redactJSONValue(
	v any,
	depth int,
	redactedURLs *[]string,
	spanBudget *int,
) (any, redactPayloadStatus) {
	if depth > maxJSONRedactDepth {
		return nil, redactPayloadNotJSON
	}
	switch val := v.(type) {
	case string:
		redacted := RedactConnectionStrings(val)
		redacted = redactJSONCredentialFields(redacted)
		redacted, urls, ok := redactHTTPURLSpansWithBudget(redacted, spanBudget)
		if !ok {
			return nil, redactPayloadBudgetExceeded
		}
		*redactedURLs = append(*redactedURLs, urls...)
		return redacted, redactPayloadOK
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			sanitized, status := redactJSONValue(item, depth+1, redactedURLs, spanBudget)
			if status != redactPayloadOK {
				return nil, status
			}
			out[i] = sanitized
		}
		return out, redactPayloadOK
	case map[string]any:
		out := make(map[string]any, len(val))
		for _, k := range slices.Sorted(maps.Keys(val)) {
			rk := RedactConnectionStrings(k)
			rk = redactJSONCredentialFields(rk)
			rk, kURLs, ok := redactHTTPURLSpansWithBudget(rk, spanBudget)
			if !ok {
				return nil, redactPayloadBudgetExceeded
			}
			*redactedURLs = append(*redactedURLs, kURLs...)
			if isConnectionStringFieldName(k) || isCredentialFieldName(k) {
				if val[k] == nil {
					out[rk] = nil
				} else {
					if _, status := redactJSONValue(val[k], depth+1, redactedURLs, spanBudget); status != redactPayloadOK {
						return nil, status
					}
					out[rk] = redactedFieldValue
				}
				continue
			}
			sv, status := redactJSONValue(val[k], depth+1, redactedURLs, spanBudget)
			if status != redactPayloadOK {
				return nil, status
			}
			out[rk] = sv
		}
		return out, redactPayloadOK
	default:
		return v, redactPayloadOK
	}
}

func scrubJSONValue(
	v any,
	depth int,
	set *candidateSet,
	evalBudget *int,
	spanBudget *int,
) (any, bool) {
	if depth > maxJSONRedactDepth {
		return nil, false
	}
	switch val := v.(type) {
	case string:
		return scrubOutsideURLSpansWithCandidates(val, set, evalBudget, spanBudget)
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			sanitized, ok := scrubJSONValue(item, depth+1, set, evalBudget, spanBudget)
			if !ok {
				return nil, false
			}
			out[i] = sanitized
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(val))
		for _, k := range slices.Sorted(maps.Keys(val)) {
			sk, ok := scrubOutsideURLSpansWithCandidates(k, set, evalBudget, spanBudget)
			if !ok {
				return nil, false
			}
			sv, ok := scrubJSONValue(val[k], depth+1, set, evalBudget, spanBudget)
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
	msg, _ := safeResponseErrorMessageWithBodyState(respErr)
	return msg
}

func safeResponseErrorMessageWithBodyState(
	respErr *azcore.ResponseError,
) (string, bool) {
	if respErr == nil {
		return "", true
	}
	if respErr.RawResponse == nil {
		var buf strings.Builder
		if respErr.StatusCode != 0 {
			fmt.Fprintf(&buf, "RESPONSE %d\n", respErr.StatusCode)
		}
		writeSafeErrorCode(&buf, respErr.ErrorCode)
		return strings.TrimRight(buf.String(), "\n"), true
	}
	return safeHTTPResponseMessageWithBodyState(respErr.RawResponse, respErr.ErrorCode, true)
}

// safeHTTPResponseMessage formats an HTTP error response after
// decoding JSON bodies so escaped URLs and echoed secrets are
// redacted. Non-JSON bodies are omitted.
func safeHTTPResponseMessage(resp *http.Response, errorCode string, includeErrorCode bool) string {
	msg, _ := safeHTTPResponseMessageWithBodyState(resp, errorCode, includeErrorCode)
	return msg
}

func safeHTTPResponseMessageWithBodyState(
	resp *http.Response,
	errorCode string,
	includeErrorCode bool,
) (string, bool) {
	if resp == nil {
		return "", true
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
	var bodyExceeded bool
	var bodyErr error
	if resp.Body != nil {
		body, bodyExceeded, bodyErr = readBoundedResponseBody(resp, maxRedactJSONBodyBytes)
	}
	switch {
	case bodyErr != nil:
		buf.WriteString("Error reading response body\n")
	case bodyExceeded:
		buf.WriteString("Response body omitted (exceeds redaction limit)\n")
	case len(bytes.TrimSpace(body)) == 0:
		buf.WriteString("Response contained no body\n")
	default:
		formatted, status := redactJSONPayloadWithStatus(body, extraRedactedURLs...)
		switch status {
		case redactPayloadOK:
			buf.WriteString(formatted + "\n")
		case redactPayloadBudgetExceeded:
			buf.WriteString("Response body omitted (exceeds redaction limit)\n")
		default:
			buf.WriteString("Response body omitted (non-JSON)\n")
		}
	}
	buf.WriteString(responseErrorSeparator)
	return buf.String(), bodyErr == nil && !bodyExceeded
}

type restoredReadCloser struct {
	io.Reader
	io.Closer
}

func readBoundedResponseBody(
	resp *http.Response,
	limit int,
) ([]byte, bool, error) {
	origBody := resp.Body
	chunk, err := io.ReadAll(io.LimitReader(origBody, int64(limit)+1))
	if err != nil {
		_ = origBody.Close()
		return nil, false, err
	}
	if len(chunk) > limit {
		resp.Body = restoredReadCloser{
			Reader: io.MultiReader(bytes.NewReader(chunk), origBody),
			Closer: origBody,
		}
		return nil, true, nil
	}
	_ = origBody.Close()
	resp.Body = io.NopCloser(bytes.NewReader(chunk))
	return chunk, false, nil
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

// SafeErrorMessage renders err for logs or user-facing diagnostics
// without exposing raw non-JSON bodies, URL secrets, or credentials.
func SafeErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	if respErr, ok := errors.AsType[*azcore.ResponseError](err); ok {
		if respErr == nil {
			return ""
		}
		msg, bodyBounded := safeResponseErrorMessageWithBodyState(respErr)
		//nolint:errorlint // Direct identity, not errors.Is.
		if err == respErr || !bodyBounded {
			return msg
		}
		if prefix, found := strings.CutSuffix(err.Error(), respErr.Error()); found && prefix != "" {
			return RedactText(prefix) + msg
		}
		return msg
	}
	if authErr, ok := errors.AsType[*azidentity.AuthenticationFailedError](err); ok {
		if authErr == nil {
			return ""
		}
		if authErr.RawResponse != nil {
			msg, bodyBounded := safeHTTPResponseMessageWithBodyState(authErr.RawResponse, "", false)
			//nolint:errorlint // Direct identity, not errors.Is.
			if err == authErr || !bodyBounded {
				return msg
			}
			if prefix, found := strings.CutSuffix(err.Error(), authErr.Error()); found && prefix != "" {
				return RedactText(prefix) + msg
			}
			return msg
		}
	}
	return safeErrorMessage(err)
}

func safeErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	if len(text) > maxRedactTextBytes {
		return redactedLimitPlaceholder
	}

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

	// Phase 1b: redact connection strings and HTTP(S) URLs by span.
	text = RedactConnectionStrings(text)
	text = redactJSONCredentialFields(text)
	spanBudget := maxURLSpans
	text, httpURLs, ok := redactHTTPURLSpansWithBudget(text, &spanBudget)
	if !ok {
		return redactedLimitPlaceholder
	}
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
	scrubbed, ok := scrubOutsideURLSpans(text, redactedURLs)
	if !ok {
		return redactedLimitPlaceholder
	}
	return scrubbed
}
