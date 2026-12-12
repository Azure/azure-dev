// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

var errBicepUsingNotFound = errors.New("no top-level using declaration found")

// BicepParamUsingPath returns the decoded path from the top-level using declaration.
func BicepParamUsingPath(content []byte) (string, error) {
	path, _, _, _, err := parseBicepUsing(content)
	return path, err
}

// IsBicepRegistryReference reports whether a using target is a registry or template-spec reference.
func IsBicepRegistryReference(path string) bool {
	lower := strings.ToLower(path)
	if strings.HasPrefix(lower, "br:") || strings.HasPrefix(lower, "ts:") {
		return true
	}
	// Template-spec aliases use ts/<alias>:<name>:<version>. A slash alone
	// is not sufficient: br/main.bicep is a valid local relative path.
	return (strings.HasPrefix(lower, "br/") || strings.HasPrefix(lower, "ts/")) &&
		strings.Contains(strings.TrimPrefix(strings.TrimPrefix(lower, "br/"), "ts/"), ":")
}

// parseBicepUsing finds the top-level using string literal and returns its decoded value and byte range.
// The scanner skips comments and complete string tokens, so keywords inside comments or multiline strings
// cannot be mistaken for declarations.
func parseBicepUsing(content []byte) (string, int, int, byte, error) {
	source := string(content)
	if !utf8.ValidString(source) {
		return "", 0, 0, 0, fmt.Errorf("Bicep parameter file is not valid UTF-8")
	}
	i := 0
	if strings.HasPrefix(source, "\uFEFF") {
		i = len("\uFEFF")
	}
	depth := 0
	for i < len(source) {
		if next, ok := skipBicepTrivia(source, i); ok {
			i = next
			continue
		}
		if end, _, _, ok := scanBicepString(source, i); ok {
			i = end
			continue
		}
		if isBicepIdentifierStart(source[i]) {
			start := i
			i++
			for i < len(source) && isBicepIdentifierContinue(source[i]) {
				i++
			}
			if depth != 0 || source[start:i] != "using" {
				continue
			}
			valueStart, ok := skipBicepTriviaAt(source, i)
			if !ok || valueStart >= len(source) {
				return "", 0, 0, 0, fmt.Errorf("invalid Bicep using declaration")
			}
			if strings.HasPrefix(source[valueStart:], "none") &&
				(valueStart+4 == len(source) || !isBicepIdentifierContinue(source[valueStart+4])) {
				return "", 0, 0, 0, fmt.Errorf("Bicep parameter file does not declare a template")
			}
			end, value, quote, ok := scanBicepString(source, valueStart)
			if !ok {
				return "", 0, 0, 0, fmt.Errorf("invalid Bicep using string literal")
			}
			return value, valueStart, end, quote, nil
		}
		switch source[i] {
		case '{', '[', '(':
			depth++
		case '}', ']', ')':
			if depth > 0 {
				depth--
			}
		}
		i++
	}
	return "", 0, 0, 0, errBicepUsingNotFound
}

func skipBicepTrivia(source string, i int) (int, bool) {
	if i >= len(source) {
		return i, false
	}
	if source[i] == ' ' || source[i] == '\t' || source[i] == '\r' || source[i] == '\n' {
		return i + 1, true
	}
	if i+1 < len(source) && source[i:i+2] == "//" {
		if end := strings.IndexByte(source[i+2:], '\n'); end >= 0 {
			return i + 2 + end + 1, true
		}
		return len(source), true
	}
	if i+1 < len(source) && source[i:i+2] == "/*" {
		if end := strings.Index(source[i+2:], "*/"); end >= 0 {
			return i + 2 + end + 2, true
		}
		return len(source), true
	}
	return i, false
}

func skipBicepTriviaAt(source string, i int) (int, bool) {
	for i < len(source) {
		next, skipped := skipBicepTrivia(source, i)
		if !skipped {
			return i, true
		}
		i = next
	}
	return i, false
}

func scanBicepString(source string, start int) (int, string, byte, bool) {
	if start >= len(source) || (source[start] != '\'' && source[start] != '"') {
		return 0, "", 0, false
	}
	quote := source[start]
	triple := quote == '\'' && strings.HasPrefix(source[start:], "'''")
	i := start + 1
	if triple {
		i = start + 3
	}
	var value strings.Builder
	for i < len(source) {
		if triple && strings.HasPrefix(source[i:], "'''") {
			return i + 3, value.String(), quote, true
		}
		ch := source[i]
		if !triple && ch == quote {
			return i + 1, value.String(), quote, true
		}
		if !triple && ch == '$' && i+1 < len(source) && source[i+1] == '{' {
			end, ok := scanBicepInterpolationExpression(source, i+2)
			if !ok {
				return 0, "", 0, false
			}
			value.WriteString(source[i:end])
			i = end
			continue
		}
		if !triple && ch == '\\' {
			if i+1 >= len(source) {
				return 0, "", 0, false
			}
			i++
			switch source[i] {
			case '\\', '\'', '"':
				value.WriteByte(source[i])
			case 'n':
				value.WriteByte('\n')
			case 'r':
				value.WriteByte('\r')
			case 't':
				value.WriteByte('\t')
			case '$':
				value.WriteByte('$')
			case 'u':
				if i+1 < len(source) && source[i+1] == '{' {
					end := strings.IndexByte(source[i+2:], '}')
					if end < 0 {
						return 0, "", 0, false
					}
					codepoint, parseErr := strconv.ParseUint(source[i+2:i+2+end], 16, 32)
					if parseErr != nil || !utf8.ValidRune(rune(codepoint)) {
						return 0, "", 0, false
					}
					value.WriteRune(rune(codepoint))
					i += end + 3
					continue
				}
				value.WriteByte('\\')
				value.WriteByte(source[i])
			default:
				value.WriteByte('\\')
				value.WriteByte(source[i])
			}
			i++
			continue
		}
		value.WriteByte(ch)
		i++
	}
	return 0, "", 0, false
}

func scanBicepInterpolationExpression(source string, start int) (int, bool) {
	depth := 0
	for i := start; i < len(source); {
		if next, ok := skipBicepTrivia(source, i); ok {
			i = next
			continue
		}
		if end, _, _, ok := scanBicepString(source, i); ok {
			i = end
			continue
		}
		switch source[i] {
		case '{':
			depth++
		case '}':
			if depth == 0 {
				return i + 1, true
			}
			depth--
		}
		i++
	}
	return 0, false
}

func isBicepIdentifierStart(ch byte) bool {
	return ch == '_' || (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
}

func isBicepIdentifierContinue(ch byte) bool {
	return isBicepIdentifierStart(ch) || (ch >= '0' && ch <= '9')
}

// EscapeBicepStringLiteral escapes characters with special meaning in Bicep strings.
func EscapeBicepStringLiteral(value string) string {
	return strings.NewReplacer(
		"\\", "\\\\",
		"'", "\\'",
		"\n", "\\n",
		"\r", "\\r",
		"\t", "\\t",
		"${", "\\${",
	).Replace(value)
}

type bicepFileLoadReference struct {
	path       string
	start, end int
	quote      byte
}

func parseBicepFileLoadReferences(content []byte) ([]bicepFileLoadReference, error) {
	source := string(content)
	if !utf8.ValidString(source) {
		return nil, fmt.Errorf("Bicep parameter file is not valid UTF-8")
	}
	i := 0
	if strings.HasPrefix(source, "\uFEFF") {
		i = len("\uFEFF")
	}
	var references []bicepFileLoadReference
	for i < len(source) {
		if next, ok := skipBicepTrivia(source, i); ok {
			i = next
			continue
		}
		if end, _, _, ok := scanBicepString(source, i); ok {
			for _, expression := range bicepInterpolationRanges(source, i, end) {
				nested, nestedErr := parseBicepFileLoadReferences([]byte(source[expression.start:expression.end]))
				if nestedErr != nil {
					return nil, nestedErr
				}
				for _, reference := range nested {
					reference.start += expression.start
					reference.end += expression.start
					references = append(references, reference)
				}
			}
			i = end
			continue
		}
		if !isBicepIdentifierStart(source[i]) {
			i++
			continue
		}
		start := i
		i++
		for i < len(source) && isBicepIdentifierContinue(source[i]) {
			i++
		}
		function := source[start:i]
		if !isBicepFileLoadFunction(function) {
			continue
		}
		openParen, ok := skipBicepTriviaAt(source, i)
		if !ok || openParen >= len(source) || source[openParen] != '(' {
			continue
		}
		argumentStart, ok := skipBicepTriviaAt(source, openParen+1)
		if !ok {
			return nil, fmt.Errorf("Bicep file-load function %s has no path argument", function)
		}
		end, path, quote, ok := scanBicepString(source, argumentStart)
		if !ok {
			return nil, fmt.Errorf("Bicep file-load function %s requires a literal path", function)
		}
		references = append(references, bicepFileLoadReference{
			path: path, start: argumentStart, end: end, quote: quote,
		})
	}
	return references, nil
}

type bicepSourceRange struct {
	start int
	end   int
}

// bicepInterpolationRanges returns expression bodies inside a string token.
// Nested string tokens and comments are skipped while balancing braces.
func bicepInterpolationRanges(source string, tokenStart, tokenEnd int) []bicepSourceRange {
	contentStart := tokenStart + 1
	contentEnd := tokenEnd - 1
	if strings.HasPrefix(source[tokenStart:], strings.Repeat("'", 3)) {
		// Bicep multiline strings treat interpolation markers as literal text.
		return nil
	}
	var ranges []bicepSourceRange
	for i := contentStart; i+1 < contentEnd; i++ {
		if source[i] == '\\' {
			i++
			continue
		}
		if source[i] != '$' || source[i+1] != '{' {
			continue
		}
		expressionStart := i + 2
		depth := 0
		for j := expressionStart; j < contentEnd; {
			if next, ok := skipBicepTrivia(source, j); ok {
				j = next
				continue
			}
			if end, _, _, ok := scanBicepString(source, j); ok {
				j = end
				continue
			}
			switch source[j] {
			case '{':
				depth++
			case '}':
				if depth == 0 {
					ranges = append(ranges, bicepSourceRange{start: expressionStart, end: j})
					i = j
					j = contentEnd
					continue
				}
				depth--
			}
			j++
		}
	}
	return ranges
}

func isBicepFileLoadFunction(name string) bool {
	switch name {
	case "loadJsonContent", "loadTextContent", "loadFileAsBase64", "loadYamlContent":
		return true
	default:
		return false
	}
}

type bicepModulePathReference struct {
	path       string
	start, end int
	quote      byte
}

// rewriteBicepParamModuleReferences preserves the original resolution context for
// import ... from and extends declarations after the parameter file is staged.
func rewriteBicepParamModuleReferences(content []byte, sourceFile, stagingDir string) ([]byte, error) {
	source := string(content)
	if !utf8.ValidString(source) {
		return nil, fmt.Errorf("Bicep parameter file is not valid UTF-8")
	}
	absoluteSource, err := filepath.Abs(sourceFile)
	if err != nil {
		return nil, fmt.Errorf("resolving Bicep parameter source: %w", err)
	}
	var references []bicepModulePathReference
	depth := 0
	for i := 0; i < len(source); {
		if next, ok := skipBicepTrivia(source, i); ok {
			i = next
			continue
		}
		if end, _, _, ok := scanBicepString(source, i); ok {
			i = end
			continue
		}
		if !isBicepIdentifierStart(source[i]) {
			switch source[i] {
			case '{', '[', '(':
				depth++
			case '}', ']', ')':
				if depth > 0 {
					depth--
				}
			}
			i++
			continue
		}
		start := i
		i++
		for i < len(source) && isBicepIdentifierContinue(source[i]) {
			i++
		}
		keyword := source[start:i]
		if depth != 0 || (keyword != "from" && keyword != "extends") {
			continue
		}
		valueStart, ok := skipBicepTriviaAt(source, i)
		if !ok || valueStart >= len(source) {
			continue
		}
		end, value, quote, ok := scanBicepString(source, valueStart)
		if !ok || IsBicepRegistryReference(value) {
			continue
		}
		target := value
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(absoluteSource), filepath.FromSlash(target))
		}
		target, err = filepath.Abs(target)
		if err != nil {
			return nil, fmt.Errorf("resolving Bicep %s target: %w", keyword, err)
		}
		target, err = filepath.Rel(stagingDir, target)
		if err != nil {
			return nil, fmt.Errorf("making Bicep %s target relative to private staging: %w", keyword, err)
		}
		references = append(references, bicepModulePathReference{
			path: target, start: valueStart, end: end, quote: quote,
		})
	}
	for i := len(references) - 1; i >= 0; i-- {
		ref := references[i]
		replacement := string(ref.quote) + EscapeBicepStringLiteral(filepath.ToSlash(ref.path)) + string(ref.quote)
		updated := make([]byte, 0, len(content)-ref.end+ref.start+len(replacement))
		updated = append(updated, content[:ref.start]...)
		updated = append(updated, replacement...)
		updated = append(updated, content[ref.end:]...)
		content = updated
	}
	return content, nil
}
