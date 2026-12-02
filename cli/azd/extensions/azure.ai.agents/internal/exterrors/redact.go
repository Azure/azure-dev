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
	connectionStringMultiWordKeyExpr = `(?i:Data[ \t]+Source|Initial[ \t]+Catalog|` +
		`User[ \t]+ID|Integrated[ \t]+Security|Persist[ \t]+Security[ \t]+Info|` +
		`Trust[ \t]+Server[ \t]+Certificate|Application[ \t]+Intent|` +
		`Connect[ \t]+Timeout|Command[ \t]+Timeout|Account[ \t]+Name|` +
		`Account[ \t]+Key|Access[ \t]+Key|` +
		`Shared[ \t]+Access[ \t]+Key(?:[ \t]+Name)?|` +
		`Shared[ \t]+Access[ \t]+Signature|Client[ \t]+Secret|Api[ \t]+Key|` +
		`Primary[ \t]+Key|Secondary[ \t]+Key|Master[ \t]+Key)`
	connectionStringKeyPattern = `(?:` + connectionStringMultiWordKeyExpr +
		`|[A-Za-z][A-Za-z0-9_.-]*)`
	connectionStringValuePattern = `(?:(?:'(?:\\.|[^'\\\r\n])*')+` +
		`|(?:"(?:\\.|[^"\\\r\n])*")+` +
		`|(?:\\"(?:\\[^"]|[^"\\\r\n])*\\")+` +
		`|(?:\\/|[^\s;"'<>\\])*)`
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
	connectionStringKeyNormalizer = strings.NewReplacer("_", "", "-", "", " ", "", "\t", "")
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
	segments, ok := splitConnectionStringSegments(span)
	if !ok {
		return false
	}
	pairs := 0
	hasSecret := false
	for _, part := range segments {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		key, val, ok := strings.Cut(part, "=")
		if !ok {
			return false
		}
		key = strings.TrimSpace(key)
		if key == "" {
			return false
		}
		pairs++
		if unquoteConnectionStringValue(val) != "" && isConnectionStringSecretKey(key) {
			hasSecret = true
		}
	}
	return pairs >= 2 && hasSecret
}

func splitConnectionStringSegments(span string) ([]string, bool) {
	var segments []string
	var quoteMode byte
	segStart := 0
	for i := 0; i < len(span); {
		switch quoteMode {
		case 0:
			switch {
			case span[i] == ';':
				segments = append(segments, span[segStart:i])
				segStart = i + 1
				i++
			case span[i] == '\'':
				quoteMode = '\''
				i++
			case span[i] == '"':
				quoteMode = '"'
				i++
			case span[i] == '\\' && i+1 < len(span) && span[i+1] == '"':
				quoteMode = 'j'
				i += 2
			default:
				i++
			}
		case '\'':
			if span[i] == '\\' && i+1 < len(span) {
				i += 2
				continue
			}
			if span[i] == '\'' {
				if i+1 < len(span) && span[i+1] == '\'' {
					i += 2
					continue
				}
				quoteMode = 0
			}
			i++
		case '"':
			if span[i] == '\\' && i+1 < len(span) {
				i += 2
				continue
			}
			if span[i] == '"' {
				if i+1 < len(span) && span[i+1] == '"' {
					i += 2
					continue
				}
				quoteMode = 0
			}
			i++
		case 'j':
			if span[i] == '\\' && i+1 < len(span) {
				if span[i+1] == '"' {
					quoteMode = 0
				}
				i += 2
				continue
			}
			i++
		}
	}
	if quoteMode != 0 {
		return nil, false
	}
	segments = append(segments, span[segStart:])
	return segments, true
}

func unquoteConnectionStringValue(val string) string {
	val = strings.TrimSpace(val)
	if len(val) >= 2 && val[0] == '\'' && val[len(val)-1] == '\'' {
		return val[1 : len(val)-1]
	}
	if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
		return val[1 : len(val)-1]
	}
	if len(val) >= 4 && strings.HasPrefix(val, `\"`) && strings.HasSuffix(val, `\"`) {
		return val[2 : len(val)-2]
	}
	return val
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
	redacted, urls := redactHTTPURLSpans(text)
	if len(urls) == 0 {
		return redacted
	}
	scrubbed, ok := scrubOutsideURLSpans(redacted, urls)
	if !ok {
		return redactedLimitPlaceholder
	}
	return scrubbed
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
	enqueueEmbeddedURLs := func(val string) {
		if budgetExceeded || val == "" || !httpURLSchemePrefixPattern.MatchString(val) {
			return
		}
		_, embedded := redactHTTPURLSpans(val)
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
// sanitized HTTP(S) URL spans so hostnames and schemes stay intact.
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
	return scrubOutsideURLSpansWithCandidates(text, &set, &budget)
}

func scrubOutsideURLSpansWithCandidates(
	text string,
	set *candidateSet,
	evalBudget *int,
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
		head, tail := splitURLSpan(raw)
		trimmed := strings.TrimRight(head, trailingURLPunctuation)
		b.WriteString(trimmed)
		if len(trimmed) < len(head) {
			punct, ok := scrubSegmentWithCandidates(head[len(trimmed):], set, evalBudget)
			if !ok {
				return "", false
			}
			b.WriteString(punct)
		}
		if tail != "" {
			tailScrubbed, ok := scrubOutsideURLSpansWithCandidates(tail, set, evalBudget)
			if !ok {
				return "", false
			}
			b.WriteString(tailScrubbed)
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
	sanitized, status := redactJSONValue(decoded, 0, &redactedURLs)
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
			sanitized, ok = scrubJSONValue(sanitized, 0, &set, &budget)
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

func redactJSONValue(v any, depth int, redactedURLs *[]string) (any, redactPayloadStatus) {
	if depth > maxJSONRedactDepth {
		return nil, redactPayloadNotJSON
	}
	switch val := v.(type) {
	case string:
		redacted := RedactConnectionStrings(val)
		redacted, urls := redactHTTPURLSpans(redacted)
		*redactedURLs = append(*redactedURLs, urls...)
		return redacted, redactPayloadOK
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			sanitized, status := redactJSONValue(item, depth+1, redactedURLs)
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
			sv, status := redactJSONValue(val[k], depth+1, redactedURLs)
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
) (any, bool) {
	if depth > maxJSONRedactDepth {
		return nil, false
	}
	switch val := v.(type) {
	case string:
		return scrubOutsideURLSpansWithCandidates(val, set, evalBudget)
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			sanitized, ok := scrubJSONValue(item, depth+1, set, evalBudget)
			if !ok {
				return nil, false
			}
			out[i] = sanitized
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(val))
		for _, k := range slices.Sorted(maps.Keys(val)) {
			sk, ok := scrubOutsideURLSpansWithCandidates(k, set, evalBudget)
			if !ok {
				return nil, false
			}
			sv, ok := scrubJSONValue(val[k], depth+1, set, evalBudget)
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
	return buf.String()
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
		msg := safeResponseErrorMessage(respErr)
		if prefix, found := strings.CutSuffix(err.Error(), respErr.Error()); found && prefix != "" {
			return RedactText(prefix) + msg
		}
		return msg
	}
	if authErr, ok := errors.AsType[*azidentity.AuthenticationFailedError](err); ok &&
		authErr.RawResponse != nil {
		msg := safeHTTPResponseMessage(authErr.RawResponse, "", false)
		if prefix, found := strings.CutSuffix(err.Error(), authErr.Error()); found && prefix != "" {
			return RedactText(prefix) + msg
		}
		return msg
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
	scrubbed, ok := scrubOutsideURLSpans(text, redactedURLs)
	if !ok {
		return redactedLimitPlaceholder
	}
	return scrubbed
}
