// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Acquires exclusive locks on private files to coordinate local operations across processes.

package localio

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Lock acquires an exclusive cross-process lock on a stable, private lock file.
// Callers release it by closing the handle; the file must not be deleted.
func Lock(ctx context.Context, path string) (_ *os.File, err error) {
	defer protectError(&err)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	exists, err := Check(path)
	if err != nil {
		return nil, err
	}
	if !exists {
		if err := Write(path, nil, false); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	parent, err := openDirectory(filepath.Dir(path), false)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	name := filepath.Base(path)
	expected, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !expected.Mode().IsRegular() {
		return nil, fmt.Errorf("lock must be a regular file")
	}
	if err := guardFile(parent.Root, name); err != nil {
		return nil, err
	}
	file, err := parent.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, file.Close())
		}
	}()
	actual, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(expected, actual) {
		return nil, fmt.Errorf("lock file changed while opening")
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		locked, err := tryLock(file)
		if err != nil {
			return nil, err
		}
		if locked {
			return file, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}
