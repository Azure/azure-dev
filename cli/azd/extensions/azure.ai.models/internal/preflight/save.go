// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package preflight

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// PayloadDestination validates an optional new, non-source path for the sensitive request body.
func (p *Package) PayloadDestination(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve --save-payload: %w", err)
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(absolute))
	if err != nil {
		return "", fmt.Errorf("resolve --save-payload directory: %w", err)
	}
	name := filepath.Base(absolute)
	if !filepath.IsLocal(name) || !safePackagePath(name) {
		return "", errors.New("--save-payload must name a local file")
	}
	target := filepath.Join(parent, name)
	relative, err := filepath.Rel(p.root.Name(), target)
	if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("--save-payload must be outside --source")
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return "", fmt.Errorf("check --save-payload: %w", err)
		}
		return "", errors.New("--save-payload will not overwrite an existing file")
	}
	return target, nil
}

// SavePayload creates a private file containing only the multipart body, not request headers.
func (p *Package) SavePayload(path string, body []byte) error {
	target, err := p.PayloadDestination(path)
	if err != nil {
		return err
	}
	dir, err := os.OpenRoot(filepath.Dir(target))
	if err != nil {
		return fmt.Errorf("open --save-payload directory: %w", err)
	}
	defer dir.Close()
	name := filepath.Base(target)
	file, err := createPrivateFile(dir, name)
	if err != nil {
		return fmt.Errorf("create --save-payload file: %w", err)
	}
	_, writeErr := file.Write(body)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return fmt.Errorf("save Assess body: %w", errors.Join(err, dir.Remove(name)))
	}
	return nil
}
