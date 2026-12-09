// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build unix

package filerefs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestUnix_FIFORejectedWithoutHanging(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "pipe.yaml")
	require.NoError(t, unix.Mkfifo(fifoPath, 0o600))

	root, err := Open(dir)
	require.NoError(t, err)
	defer root.Close()

	runWithTimeout := func(name string, fn func() error) {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			done <- fn()
		}()
		select {
		case err := <-done:
			requireInvalidFileRef(t, err, "")
			assert.NotContains(t, err.Error(), dir)
		case <-time.After(2 * time.Second):
			t.Fatalf("%s hung opening FIFO instead of failing promptly", name)
		}
	}

	// FIFO passed as projectRoot to Open must also fail promptly as not a directory.
	runWithTimeout("Open(FIFO)", func() error {
		r, openErr := Open(fifoPath)
		if r != nil {
			_ = r.Close()
		}
		if openErr != nil {
			assert.Contains(t, openErr.Error(), "not a directory")
		}
		return openErr
	})

	runWithTimeout("ReadFile", func() error {
		_, _, readErr := root.ReadFile("./pipe.yaml")
		if readErr != nil {
			assert.Contains(t, readErr.Error(), "regular file")
		}
		return readErr
	})
	runWithTimeout("LoadDocument", func() error {
		_, loadErr := root.LoadDocument("./pipe.yaml")
		if loadErr != nil {
			assert.Contains(t, loadErr.Error(), "regular file")
		}
		return loadErr
	})
	runWithTimeout("Resolve", func() error {
		_, resErr := root.Resolve(map[string]any{"$ref": "./pipe.yaml"})
		if resErr != nil {
			assert.Contains(t, resErr.Error(), "regular file")
		}
		return resErr
	})
}

func TestUnix_OpenRegularHandleClearsNonblockFlag(t *testing.T) {
	dir := t.TempDir()
	writeTextFixture(t, dir, "agents/a.yaml", "name: a\n")

	root, err := Open(dir)
	require.NoError(t, err)
	defer root.Close()

	target, err := root.containPath("agents/a.yaml", "", "file path")
	require.NoError(t, err)

	file, _, err := openRegularHandle(root.osRoot, target)
	require.NoError(t, err)
	defer file.Close()

	rawConn, err := file.SyscallConn()
	require.NoError(t, err)

	var (
		flags    int
		fcntlErr error
	)
	require.NoError(t, rawConn.Control(func(fd uintptr) {
		flags, fcntlErr = unix.FcntlInt(fd, unix.F_GETFL, 0)
	}))
	require.NoError(t, fcntlErr)
	assert.Zero(t, flags&unix.O_NONBLOCK, "O_NONBLOCK must be cleared after regular-file verification")
}

func TestUnix_PermissionDeniedPreservesSentinelWithoutHostPath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses chmod 0o000 permission checks")
	}

	dir := t.TempDir()
	secretFile := filepath.Join(dir, "agents", "unreadable.yaml")
	writeTextFixture(t, dir, "agents/unreadable.yaml", "name: secret\n")
	require.NoError(t, os.Chmod(secretFile, 0o000))
	t.Cleanup(func() { _ = os.Chmod(secretFile, 0o600) })

	root, err := Open(dir)
	require.NoError(t, err)
	defer root.Close()

	_, _, err = root.ReadFile("./agents/unreadable.yaml")
	ferr := requireInvalidFileRef(t, err, "permission denied")
	assert.ErrorIs(t, err, fs.ErrPermission)
	assert.Equal(t, fs.ErrPermission, errors.Unwrap(ferr))
	assert.NotContains(t, err.Error(), dir)
}

func TestUnix_LiteralBackslashPreserved(t *testing.T) {
	dir := t.TempDir()
	// On Unix, backslash is an ordinary filename character, not a path separator.
	writeTextFixture(t, dir, `agents/sub\agent.yaml`, "name: backslash\ninstructions: prompt\\p.md\n")

	root, err := Open(dir)
	require.NoError(t, err)
	defer root.Close()

	data, rel, err := root.ReadFile(`agents/sub\agent.yaml`)
	require.NoError(t, err)
	assert.Equal(t, `agents/sub\agent.yaml`, rel)
	assert.Contains(t, string(data), "name: backslash")

	got, err := root.Resolve(map[string]any{"$ref": `agents/sub\agent.yaml`})
	require.NoError(t, err)
	assert.Equal(t, "backslash", got["name"])
	assert.Equal(t, `agents/prompt\p.md`, got["instructions"])
}
