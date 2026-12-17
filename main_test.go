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
	"time"

	"github.com/stretchr/testify/require"

	"github.com/arduino/arduino-router/internal/msgpackrouter"
)

func TestCPULatencyLimitIsOnTheCPUServingTheIRQ(t *testing.T) {
	root := t.TempDir()
	for name, value := range map[string]string{
		"sys/class/tty/ttyHS1/irq":                                   "91\n",
		"proc/irq/91/effective_affinity_list":                        "2\n",
		"sys/devices/system/cpu/cpu2/power/pm_qos_resume_latency_us": "0\n",
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(value), 0o600))
	}
	qos := func() string {
		data, err := os.ReadFile(filepath.Join(root, "sys/devices/system/cpu/cpu2/power/pm_qos_resume_latency_us"))
		require.NoError(t, err)
		return string(data)
	}

	limit := cpuLatencyLimit(root, "/dev/ttyHS1", 100)
	limit(true)
	require.Equal(t, "100", qos())
	limit(false)
	require.Equal(t, "0", qos())
	// In this attribute "0" is no limit at all: a zero limit is written as "n/a".
	cpuLatencyLimit(root, "/dev/ttyHS1", 0)(true)
	require.Equal(t, "n/a", qos())
}

func TestClientGateLimitsWhileAnyClientIsConnected(t *testing.T) {
	var calls []bool
	gate := &clientGate{limit: func(on bool) { calls = append(calls, on) }}
	router := msgpackrouter.New()

	app1, conn1 := net.Pipe()
	app2, conn2 := net.Pipe()
	gate.accept(router, conn1)
	gate.accept(router, conn2)
	require.NoError(t, app1.Close())
	time.Sleep(50 * time.Millisecond)
	gate.mu.Lock()
	require.Equal(t, []bool{true}, calls)
	gate.mu.Unlock()

	require.NoError(t, app2.Close())
	require.Eventually(t, func() bool {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return len(calls) == 2 && !calls[1]
	}, time.Second, 5*time.Millisecond)
}
