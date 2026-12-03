// This file is part of arduino-router.
//
// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/arduino/arduino-router/internal/cpulatency"
	"github.com/arduino/arduino-router/internal/msgpackrouter"
)

func TestAcceptClientHoldsTheLimitUntilTheLastClientLeaves(t *testing.T) {
	var holds, releases atomic.Int32
	gate := cpulatency.NewGate(func() func() {
		holds.Add(1)
		return func() { releases.Add(1) }
	})
	router := msgpackrouter.New()

	app1, conn1 := net.Pipe()
	app2, conn2 := net.Pipe()
	acceptClient(router, conn1, gate)
	acceptClient(router, conn2, gate)
	require.Equal(t, int32(1), holds.Load())

	require.NoError(t, app1.Close())
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int32(0), releases.Load())

	require.NoError(t, app2.Close())
	require.Eventually(t, func() bool { return releases.Load() == 1 }, time.Second, 5*time.Millisecond)
	require.Equal(t, int32(1), holds.Load())
}

// fakeRoot points cpulatency at an empty tree holding only the global PM QoS device.
func fakeRoot(t *testing.T) (dmaLatency string) {
	cpulatency.Root = t.TempDir()
	t.Cleanup(func() { cpulatency.Root = "/" })
	dmaLatency = filepath.Join(cpulatency.Root, "dev", "cpu_dma_latency")
	require.NoError(t, os.MkdirAll(filepath.Dir(dmaLatency), 0o755))
	require.NoError(t, os.WriteFile(dmaLatency, nil, 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(cpulatency.Root, "run"), 0o755))
	return dmaLatency
}

func writeUnder(t *testing.T, name, value string) {
	p := filepath.Join(cpulatency.Root, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(value), 0o600))
}

func TestHoldCPULatencyFallsBackToTheGlobalLimit(t *testing.T) {
	dmaLatency := fakeRoot(t)

	release := holdCPULatency("/dev/ttyHS1", 100)
	data, err := os.ReadFile(dmaLatency)
	require.NoError(t, err)
	require.Len(t, data, 4)
	require.Equal(t, uint32(100), binary.NativeEndian.Uint32(data))
	release()
}

func TestHoldCPULatencyPrefersTheIRQCPU(t *testing.T) {
	dmaLatency := fakeRoot(t)
	writeUnder(t, "sys/class/tty/ttyHS1/irq", "91\n")
	writeUnder(t, "proc/irq/91/effective_affinity_list", "0\n")
	writeUnder(t, "proc/irq/91/smp_affinity_list", "0-3\n")
	qos := "sys/devices/system/cpu/cpu0/power/pm_qos_resume_latency_us"
	writeUnder(t, qos, "0\n")

	release := holdCPULatency("/dev/ttyHS1", 100)
	data, err := os.ReadFile(filepath.Join(cpulatency.Root, qos))
	require.NoError(t, err)
	require.Equal(t, "100", string(data))
	data, err = os.ReadFile(dmaLatency)
	require.NoError(t, err)
	require.Empty(t, data)
	release()
}

func TestHoldCPULatencyIsOffForANegativeLimit(t *testing.T) {
	dmaLatency := fakeRoot(t)

	holdCPULatency("/dev/ttyHS1", -1)()
	data, err := os.ReadFile(dmaLatency)
	require.NoError(t, err)
	require.Empty(t, data)
}

func TestHoldCPULatencyIsOffWithoutASerialPort(t *testing.T) {
	dmaLatency := fakeRoot(t)

	holdCPULatency("", 100)()
	data, err := os.ReadFile(dmaLatency)
	require.NoError(t, err)
	require.Empty(t, data)
}
