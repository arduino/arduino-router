// This file is part of arduino-router.
//
// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package cpulatency

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// statePath keeps the values a per-CPU hold replaced. Unlike the fd of Hold,
// sysfs values outlive the process, so they are saved before being changed and
// Recover puts them back after a process that died while holding. /run is a
// tmpfs: the file goes away on reboot together with the values it restores.
const statePath = "run/arduino-router-cpulatency.json"

type saved struct {
	Path  string `json:"path"`
	Value string `json:"value"`
}

// HoldCPU keeps the wake-up latency of the CPU serving the interrupt of the
// tty device named tty (such as ttyHS1) at or below maxUs microseconds, and
// pins the interrupt to that CPU so that the limit stays where the interrupt
// is served. The other CPUs keep their deep idle states. It reports the CPU;
// release restores the previous affinity and limit.
func HoldCPU(tty string, maxUs int32) (release func() error, cpu int, err error) {
	irq, err := readValue(at(filepath.Join("sys/class/tty", tty, "irq")))
	if err != nil {
		return nil, -1, err
	}
	if n, err := strconv.Atoi(irq); err != nil || n <= 0 {
		return nil, -1, fmt.Errorf("%s has no interrupt: %q", tty, irq)
	}
	irqDir := at(filepath.Join("proc/irq", irq))
	served, err := readValue(filepath.Join(irqDir, "effective_affinity_list"))
	if err != nil {
		return nil, -1, err
	}
	// A CPU list such as "0-3" or "" does not tell which CPU takes the interrupt.
	if cpu, err = strconv.Atoi(served); err != nil {
		return nil, -1, fmt.Errorf("IRQ %s is not served by a single CPU: %q", irq, served)
	}

	prev := []saved{
		{Path: filepath.Join(irqDir, "smp_affinity_list")},
		{Path: at(fmt.Sprintf("sys/devices/system/cpu/cpu%d/power/pm_qos_resume_latency_us", cpu))},
	}
	for i := range prev {
		if prev[i].Value, err = readValue(prev[i].Path); err != nil {
			return nil, -1, err
		}
	}
	// In pm_qos_resume_latency_us "0" means no limit and "n/a" means no latency.
	limit := strconv.Itoa(int(maxUs))
	if maxUs == 0 {
		limit = "n/a"
	}

	if err := saveState(prev); err != nil {
		return nil, -1, err
	}
	for i, value := range []string{strconv.Itoa(cpu), limit} {
		if err := writeValue(prev[i].Path, value); err != nil {
			return nil, -1, errors.Join(err, restore(prev[:i]))
		}
	}
	return func() error { return restore(prev) }, cpu, nil
}

// Recover restores the values saved by a hold that was never released, and
// reports whether there was one. An unreadable record is dropped: it is
// written before any value changes, so it cannot stand for a change made.
func Recover() (restored bool, err error) {
	data, err := os.ReadFile(at(statePath))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	var prev []saved
	if err := json.Unmarshal(data, &prev); err != nil {
		return false, errors.Join(fmt.Errorf("reading %s: %w", at(statePath), err), os.Remove(at(statePath)))
	}
	return true, restore(prev)
}

// saveState records prev, refusing to replace the record of a hold not yet
// restored, whose values are the real originals.
func saveState(prev []saved) error {
	data, err := json.Marshal(prev)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(at(statePath), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(at(statePath))
		return err
	}
	return f.Close()
}

// restore writes back prev and drops the state file once all of it is back.
func restore(prev []saved) error {
	errs := make([]error, 0, len(prev))
	for _, s := range prev {
		errs = append(errs, writeValue(s.Path, s.Value))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return os.Remove(at(statePath))
}

func readValue(path string) (string, error) {
	data, err := os.ReadFile(path)
	return strings.TrimSpace(string(data)), err
}

// writeValue writes value to an existing kernel attribute.
func writeValue(path, value string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(value); err != nil {
		_ = f.Close()
		return fmt.Errorf("writing %q to %s: %w", value, path, err)
	}
	return f.Close()
}
