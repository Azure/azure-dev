// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Package envfile reads environment values in the dotenv format.
package envfile

import (
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/joho/godotenv"
)

// endMarker is a character that an environment variable cannot contain.
const endMarker = "\x00"

// escapedEndRegex matches a double quoted value that ends with an escaped quote or an escaped backslash. The closing quote
// must be the last thing on its line, apart from a comment that starts after a space or a tab.
var escapedEndRegex = regexp.MustCompile(
	`(?m)^([^=:\n]*[=:][ \t]*"(?:[^"\\]|\\(?s:.))*\\["\\])("(?:[ \t]+#.*|[ \t\r]*))$`)

// Read reads the dotenv file at path. See [Parse].
func Read(path string) (map[string]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	return Parse(file)
}

// Parse reads values in the dotenv format. Unlike godotenv.Parse, it keeps an escaped quote or an escaped backslash at the
// end of a double quoted value, if only spaces, tabs or a comment follow the closing quote on its line.
//
// godotenv.Marshal writes the value `say "hi"` as "say \"hi\"" and the value `C:\dir\` as "C:\\dir\\". Both are correct,
// but godotenv.Parse trims every quote from the end of the first one, and takes the closing quote of the second one for an
// escaped quote. To avoid both, put a marker in front of the closing quote and remove it from the parsed values.
func Parse(r io.Reader) (map[string]string, error) {
	contents, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}

	dotenv := string(contents)
	if strings.Contains(dotenv, endMarker) || !escapedEndRegex.MatchString(dotenv) {
		return godotenv.Unmarshal(dotenv)
	}

	values, err := godotenv.Unmarshal(escapedEndRegex.ReplaceAllString(dotenv, "${1}"+endMarker+"${2}"))
	if err != nil {
		// Fall back to the original text, so that the result or the error is the one of godotenv.
		return godotenv.Unmarshal(dotenv)
	}

	for key, value := range values {
		values[key] = strings.ReplaceAll(value, endMarker, "")
	}

	return values, nil
}
