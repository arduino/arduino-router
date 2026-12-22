// This file is part of arduino-router.
//
// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// socketPath returns the path of a socket in a folder that does not exist yet.
func socketPath(t *testing.T) string {
	dir, err := os.MkdirTemp("", "router") // Shorter than t.TempDir(): a socket path is at most 104 bytes on macOS
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "arduino-router", "arduino-router.sock")
}

func requireConnects(t *testing.T, path string) {
	conn, err := net.Dial("unix", path)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}

func TestListenUnixCreatesTheSocketAndItsFolder(t *testing.T) {
	path := socketPath(t)

	l, err := listenUnix(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0660), info.Mode().Perm())
	requireConnects(t, path)
}

func TestListenUnixKeepsTheFolderAcrossRestarts(t *testing.T) {
	path := socketPath(t)
	folder := filepath.Dir(path)

	l, err := listenUnix(path)
	require.NoError(t, err)
	created, err := os.Stat(folder)
	require.NoError(t, err)

	// A router that crashes leaves its socket file behind
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	require.NoError(t, l.Close())
	require.FileExists(t, path)

	l, err = listenUnix(path)
	require.NoError(t, err)
	requireConnects(t, path)

	// A router that stops removes its socket file, not the folder
	require.NoError(t, l.Close())
	require.NoFileExists(t, path)
	current, err := os.Stat(folder)
	require.NoError(t, err)
	require.True(t, os.SameFile(created, current), "the folder must not be replaced")
}
