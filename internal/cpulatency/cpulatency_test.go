// This file is part of arduino-router.
//
// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package cpulatency

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHoldWritesTheLimitAsOneRawValue(t *testing.T) {
	DevicePath = filepath.Join(t.TempDir(), "cpu_dma_latency")
	require.NoError(t, os.WriteFile(DevicePath, nil, 0o600))

	release, err := Hold(100)
	require.NoError(t, err)
	require.NoError(t, release())

	data, err := os.ReadFile(DevicePath)
	require.NoError(t, err)
	require.Len(t, data, 4)
	require.Equal(t, uint32(100), binary.NativeEndian.Uint32(data))
}

func TestHoldFailsWithoutTheDevice(t *testing.T) {
	DevicePath = filepath.Join(t.TempDir(), "missing")
	_, err := Hold(100)
	require.Error(t, err)
}
