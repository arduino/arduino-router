// This file is part of arduino-router.
//
// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package cpulatency

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	ttyIRQ    = "sys/class/tty/ttyHS1/irq"
	effective = "proc/irq/91/effective_affinity_list"
	affinity  = "proc/irq/91/smp_affinity_list"
	cpu0QoS   = "sys/devices/system/cpu/cpu0/power/pm_qos_resume_latency_us"
)

// fakeSystem builds a sysfs/procfs tree where the IRQ 91 of ttyHS1 is served by CPU0.
func fakeSystem(t *testing.T) {
	Root = t.TempDir()
	t.Cleanup(func() { Root = "/" })
	writeFake(t, ttyIRQ, "91\n")
	writeFake(t, effective, "0\n")
	writeFake(t, affinity, "0-3\n")
	writeFake(t, cpu0QoS, "0\n")
	require.NoError(t, os.MkdirAll(filepath.Join(Root, "run"), 0o755))
}

func writeFake(t *testing.T, name, value string) {
	p := filepath.Join(Root, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(value), 0o600))
}

func readFake(t *testing.T, name string) string {
	data, err := os.ReadFile(filepath.Join(Root, name))
	require.NoError(t, err)
	return strings.TrimSpace(string(data))
}

func requireNoState(t *testing.T) {
	_, err := os.Stat(filepath.Join(Root, statePath))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestHoldCPUPinsTheIRQAndLimitsItsCPU(t *testing.T) {
	fakeSystem(t)

	release, cpu, err := HoldCPU("ttyHS1", 100)
	require.NoError(t, err)
	require.Equal(t, 0, cpu)
	require.Equal(t, "0", readFake(t, affinity))
	require.Equal(t, "100", readFake(t, cpu0QoS))

	require.NoError(t, release())
	require.Equal(t, "0-3", readFake(t, affinity))
	require.Equal(t, "0", readFake(t, cpu0QoS))
	requireNoState(t)
}

func TestHoldCPUWritesZeroAsNoLatencyAtAll(t *testing.T) {
	fakeSystem(t)

	release, _, err := HoldCPU("ttyHS1", 0)
	require.NoError(t, err)
	require.Equal(t, "n/a", readFake(t, cpu0QoS))
	require.NoError(t, release())
	require.Equal(t, "0", readFake(t, cpu0QoS))
}

func TestHoldCPURestoresThePreviousValues(t *testing.T) {
	fakeSystem(t)
	writeFake(t, affinity, "2\n")
	writeFake(t, effective, "2\n")
	cpu2QoS := "sys/devices/system/cpu/cpu2/power/pm_qos_resume_latency_us"
	writeFake(t, cpu2QoS, "n/a\n")

	release, cpu, err := HoldCPU("ttyHS1", 100)
	require.NoError(t, err)
	require.Equal(t, 2, cpu)
	require.Equal(t, "100", readFake(t, cpu2QoS))
	require.NoError(t, release())
	require.Equal(t, "2", readFake(t, affinity))
	require.Equal(t, "n/a", readFake(t, cpu2QoS))
}

func TestHoldCPUFailsWithoutTheTTYIRQ(t *testing.T) {
	fakeSystem(t)
	require.NoError(t, os.Remove(filepath.Join(Root, ttyIRQ)))

	_, _, err := HoldCPU("ttyHS1", 100)
	require.Error(t, err)
	require.Equal(t, "0-3", readFake(t, affinity))
	requireNoState(t)
}

func TestHoldCPUFailsUnlessOneCPUServesTheIRQ(t *testing.T) {
	for _, served := range []string{"\n", "0-3\n"} {
		fakeSystem(t)
		writeFake(t, effective, served)

		_, _, err := HoldCPU("ttyHS1", 100)
		require.Error(t, err, "effective affinity %q", served)
		require.Equal(t, "0-3", readFake(t, affinity))
		require.Equal(t, "0", readFake(t, cpu0QoS))
		requireNoState(t)
	}
}

func TestHoldCPUUndoesThePinWhenTheQoSWriteFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes read-only files")
	}
	fakeSystem(t)
	qos := filepath.Join(Root, cpu0QoS)
	require.NoError(t, os.Chmod(qos, 0o400))
	t.Cleanup(func() { _ = os.Chmod(qos, 0o600) })

	_, _, err := HoldCPU("ttyHS1", 100)
	require.Error(t, err)
	require.Equal(t, "0-3", readFake(t, affinity))
	require.Equal(t, "0", readFake(t, cpu0QoS))
	requireNoState(t)
}

func TestHoldCPUKeepsTheOriginalsOfAHoldNotReleased(t *testing.T) {
	fakeSystem(t)

	_, _, err := HoldCPU("ttyHS1", 100)
	require.NoError(t, err)
	// A second hold would save the first one's values as the originals.
	_, _, err = HoldCPU("ttyHS1", 50)
	require.Error(t, err)
	require.Equal(t, "100", readFake(t, cpu0QoS))
}

func TestRecoverRestoresAHoldLeftByADeadProcess(t *testing.T) {
	fakeSystem(t)

	_, _, err := HoldCPU("ttyHS1", 100)
	require.NoError(t, err)
	// The process dies here without releasing.

	restored, err := Recover()
	require.NoError(t, err)
	require.True(t, restored)
	require.Equal(t, "0-3", readFake(t, affinity))
	require.Equal(t, "0", readFake(t, cpu0QoS))
	requireNoState(t)

	restored, err = Recover()
	require.NoError(t, err)
	require.False(t, restored)
}

func TestRecoverDropsAnUnreadableState(t *testing.T) {
	fakeSystem(t)
	writeFake(t, statePath, "{")

	_, err := Recover()
	require.Error(t, err)
	requireNoState(t)
	// The next hold is not refused because of it.
	release, _, err := HoldCPU("ttyHS1", 100)
	require.NoError(t, err)
	require.NoError(t, release())
}
