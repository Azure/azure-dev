// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package environment

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/azure/azure-dev/cli/azd/pkg/environment/azdcontext"
	"github.com/joho/godotenv"
)

const (
	// allowNonEmptyEnvVar is an azd init control variable that
	// must not be copied into the environment .env file.
	allowNonEmptyEnvVar = "AZD_ALLOW_NON_EMPTY_FOLDER"

	// projectDotEnvMaxSize caps the root .env file read (1 MiB).
	projectDotEnvMaxSize = 1 << 20
)

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// loadProjectDotEnv reads and parses <projectRoot>/.env without
// modifying it. Returns (nil, false, nil) when no project directory
// or root .env file exists.
func loadProjectDotEnv(
	azdCtx *azdcontext.AzdContext,
) (map[string]string, bool, error) {
	if azdCtx == nil || azdCtx.ProjectDirectory() == "" {
		return nil, false, nil
	}

	path, err := azdCtx.ProjectDotEnvPath()
	if err != nil {
		return nil, false, fmt.Errorf("resolving project %s: %w", DotEnvFileName, err)
	}

	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("reading project %s: %w", DotEnvFileName, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("inspecting project %s: %w", DotEnvFileName, err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf(
			"%w: %q must be a regular file",
			azdcontext.ErrUnsafeEnvironmentPath,
			path,
		)
	}
	if info.Size() > projectDotEnvMaxSize {
		return nil, false, fmt.Errorf(
			"project %s exceeds maximum size (%d bytes)",
			DotEnvFileName,
			projectDotEnvMaxSize,
		)
	}

	data, err := io.ReadAll(io.LimitReader(f, projectDotEnvMaxSize+1))
	if err != nil {
		return nil, false, fmt.Errorf("reading project %s: %w", DotEnvFileName, err)
	}
	if int64(len(data)) > projectDotEnvMaxSize {
		return nil, false, fmt.Errorf(
			"project %s exceeds maximum size (%d bytes)",
			DotEnvFileName,
			projectDotEnvMaxSize,
		)
	}

	data = bytes.TrimPrefix(data, utf8BOM)

	values, err := godotenv.Parse(bytes.NewReader(data))
	if err != nil {
		return nil, false, fmt.Errorf("parsing project %s: %w", DotEnvFileName, err)
	}

	delete(values, allowNonEmptyEnvVar)
	delete(values, EnvNameEnvVarName)

	return values, true, nil
}
