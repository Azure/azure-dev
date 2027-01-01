// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package output

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEnvVarsFormatterStringMap(t *testing.T) {
	formatter := &EnvVarsFormatter{}

	m := make(map[string]string, 3)
	m["Alpha"] = "1"
	m["Bravo"] = "2"
	m["Charlie"] = "3"

	buffer := &bytes.Buffer{}
	err := formatter.Format(m, buffer, nil)
	require.NoError(t, err)

	expected := "Alpha=1\nBravo=2\nCharlie=3\n"
	require.Equal(t, expected, buffer.String())
}

func TestEnvVarsFormatter_KeepsNumericStrings(t *testing.T) {
	t.Parallel()

	values := map[string]string{
		"LEADING_ZERO": "01234",
		"MINUS_ZERO":   "-0",
		"NEGATIVE":     "-5",
		"NUMBER":       "1234",
		"PLUS_SIGN":    "+15551234",
		"TEXT":         "a=\"01\" $b",
	}

	buffer := &bytes.Buffer{}
	err := (&EnvVarsFormatter{}).Format(values, buffer, nil)
	require.NoError(t, err)

	expected := `LEADING_ZERO="01234"
MINUS_ZERO="-0"
NEGATIVE=-5
NUMBER=1234
PLUS_SIGN="+15551234"
TEXT="a=\"01\" \$b"
`
	require.Equal(t, expected, buffer.String())
}

func TestEnvVarsFormatter_RejectsWrongType(t *testing.T) {
	t.Parallel()
	f := &EnvVarsFormatter{}
	err := f.Format(123, io.Discard, nil)
	require.Error(t, err)
}
