// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package exec

import (
	"bytes"
	"log"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLogBuilder_WriteStderrOnly(t *testing.T) {
	var output bytes.Buffer
	previousLogger := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previousLogger) })

	result := NewRunResult(0, "sensitive compiled parameters", "warning BCP037: property is not allowed")
	logMsg := logBuilder{
		args:   []string{"bicep", "build-params", "main.bicepparam", "--stdout"},
		env:    []string{"CUSTOM_SECRET=do-not-log"},
		result: &result,
	}

	logMsg.Write(true, nil, true)

	logged := output.String()
	require.Contains(t, logged, "warning BCP037")
	require.NotContains(t, logged, "sensitive compiled parameters")
	require.NotContains(t, logged, "CUSTOM_SECRET")
	require.NotContains(t, logged, "do-not-log")
}
