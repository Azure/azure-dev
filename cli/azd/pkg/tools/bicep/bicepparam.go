// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"errors"
	"fmt"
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
	return strings.HasPrefix(lower, "br:") || strings.HasPrefix(lower, "br/") ||
		strings.HasPrefix(lower, "ts:")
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

func isBicepFileLoadFunction(name string) bool {
	switch name {
	case "loadJsonContent", "loadTextContent", "loadFileAsBase64", "loadYamlContent":
		return true
	default:
		return false
	}
}
