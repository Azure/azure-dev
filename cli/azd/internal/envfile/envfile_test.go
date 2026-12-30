// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package envfile

import (
	"testing"

	"github.com/joho/godotenv"
	"github.com/stretchr/testify/require"
)

func Test_fixupUnquotedDotenv(t *testing.T) {
	test := map[string]string{
		"TEST_SHOULD_NOT_QUOTE": "1",
		"TEST_SHOULD_QUOTE":     "01",
	}

	dotenv, err := godotenv.Marshal(test)
	require.NoError(t, err)
	require.Equal(t, "TEST_SHOULD_NOT_QUOTE=1\nTEST_SHOULD_QUOTE=1", dotenv)

	fixed := fixupUnquotedDotenv(test, dotenv)
	require.Equal(t, "TEST_SHOULD_NOT_QUOTE=1\nTEST_SHOULD_QUOTE=\"01\"", fixed)
}
