// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"azureaiagent/internal/exterrors"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

// validateInitProjectLocation prevents the host's cached parent project from
// being used after a workflow scaffolds a project in a child directory.
func validateInitProjectLocation() error {
	if os.Getenv("AZD_EXEC_PROJECT_DIR") != "" || projectManifestExists(".") {
		return nil
	}
	cwd, err := filepath.Abs(".")
	if err != nil {
		return fmt.Errorf("resolve current directory: %w", err)
	}
	for dir := filepath.Dir(cwd); dir != cwd; dir = filepath.Dir(dir) {
		if projectManifestExists(dir) {
			return exterrors.Validation(
				exterrors.CodeInvalidParameter,
				fmt.Sprintf("cannot initialize in a subdirectory of existing azd project %q", dir),
				fmt.Sprintf("run `cd %q`, then `azd ai agent init` or `azd ai agent add <name> --file <path>`; "+
					"alternatively, initialize in a directory outside %q", dir, dir),
			)
		}
		cwd = dir
	}
	return nil
}

// initProjectRoot checks only the explicitly selected project directory or cwd.
// In particular, it must not initialize the host's lazy project from a parent.
func initProjectRoot() (string, error) {
	dir := os.Getenv("AZD_EXEC_PROJECT_DIR")
	if dir == "" {
		dir = "."
	}
	for _, name := range []string{"azure.yaml", "azure.yml"} {
		path := filepath.Join(dir, name)
		info, err := fs.Stat(os.DirFS(dir), name)
		switch {
		case errors.Is(err, os.ErrNotExist):
			continue
		case err != nil:
			return "", fmt.Errorf("inspect project manifest: %w", err)
		case info.Mode().IsRegular():
			return filepath.Abs(dir)
		case !info.IsDir():
			return "", fmt.Errorf("project manifest %q is not a regular file", path)
		}
	}
	return "", azdext.ErrProjectNotFound
}

// validateInitScaffoldTarget checks the directory the workflow will write to,
// which can differ from the directory selected for project discovery.
func validateInitScaffoldTarget(dir string) error {
	for _, name := range []string{"azure.yaml", "azure.yml"} {
		_, err := fs.Lstat(os.DirFS(dir), name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect scaffold target: %w", err)
		}
		path := filepath.Join(dir, name)
		return exterrors.Validation(
			exterrors.CodeInvalidParameter,
			fmt.Sprintf("cannot scaffold over existing project manifest %q", path),
			"fix the existing manifest and run init from its project directory, or choose a different target",
		)
	}
	return nil
}

func getInitProject(ctx context.Context, client *azdext.AzdClient) (*azdext.GetProjectResponse, error) {
	root, err := initProjectRoot()
	if err != nil {
		return nil, err
	}
	response, err := client.Project().Get(ctx, &azdext.EmptyRequest{})
	if err != nil {
		return nil, err
	}
	if response.GetProject() == nil || !sameInitSourceDirectory(response.GetProject().GetPath(), root) {
		return nil, azdext.ErrProjectNotFound
	}
	return response, nil
}
