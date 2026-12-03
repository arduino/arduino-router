// This file is part of arduino-router.
//
// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

// Package cpulatency holds a CPU wake-up latency limit through the kernel's
// PM QoS interfaces.
//
// On the UNO Q the serial link to the MCU is a qcom geni UART whose receive
// DMA is re-armed by its interrupt after every message. While the CPU serving
// that interrupt wakes from a deep idle state (cpu-sleep-0: 666 us) the
// incoming bytes can only wait in the UART's FIFO, which overflows at 1 Mbit/s.
// A limit below that exit latency keeps the CPU in shallow idle states.
package cpulatency

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
)

// Root is the prefix of every kernel interface and of the state file.
var Root = "/"

// at returns the path of name under Root.
func at(name string) string {
	return filepath.Join(Root, name)
}

// Hold asks the kernel to keep every CPU's wake-up latency at or below maxUs
// microseconds, for as long as the returned release function has not been
// called. The kernel drops the limit by itself if the process exits.
func Hold(maxUs int32) (release func() error, err error) {
	device := at("dev/cpu_dma_latency")
	f, err := os.OpenFile(device, os.O_WRONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", device, err)
	}
	// The device takes a raw 32-bit value; the limit lasts while the file is open.
	if err := binary.Write(f, binary.NativeEndian, maxUs); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("writing %s: %w", device, err)
	}
	return f.Close, nil
}
