// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Package envfile writes environment values in the dotenv format.
package envfile

import (
	"fmt"
	"strings"

	"github.com/joho/godotenv"
)

// Marshal returns values in the dotenv format. Unlike godotenv.Marshal, it keeps numeric like values such as
// "01" and "+1" as they are.
func Marshal(values map[string]string) (string, error) {
	marshalled, err := godotenv.Marshal(values)
	if err != nil {
		return "", err
	}

	return fixupUnquotedDotenv(values, marshalled), nil
}

// fixupUnquotedDotenv is a workaround for behavior in how godotenv.Marshal handles numeric like values.  Marshaling
// a map[string]string to a dotenv file, if a value can be successfully parsed with strconv.Atoi, it will be written in
// the dotenv file without quotes and the value written will be the value returned by strconv.Atoi. This can lead to dropping
// leading zeros from the value that we persist.
//
// For example, given a map with the key value pair ("FOO", "01"), the value returned by godotenv.Marshal will have a line
// that looks like FOO=1 instead of FOO=01 or FOO="01".
//
// This function takes the value returned by godotenv.Marshal and for any unquoted value replaces it with the value from
// the values map if they differ.  This means that a key value pair ("FOO", "1") remains as FOO=1.
//
// When replacing a key in this manner, we ensure the value is wrapped in quotes, on the assumption that the leading zero
// is of significance to the value and wrapping it quotes means it is more likely to be treated as a string instead of a
// number by any downstream systems. We do not need to worry about escaping quotes in the value, because we know that
// godotenv.Marshal only did this translation for numeric values and so we know the original value did not contain quotes.
func fixupUnquotedDotenv(values map[string]string, dotenv string) string {
	entries := strings.Split(dotenv, "\n")
	for idx, line := range entries {
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		envKey := parts[0]
		envValue := parts[1]

		if len(envValue) > 0 && envValue[0] != '"' {
			if values[envKey] != envValue {
				entries[idx] = fmt.Sprintf("%s=\"%s\"", envKey, values[envKey])
			}
		}
	}

	return strings.Join(entries, "\n")
}
