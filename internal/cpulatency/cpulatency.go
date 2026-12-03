// This file is part of arduino-router.
//
// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

// Package cpulatency holds a CPU wake-up latency limit through the kernel's
// PM QoS interface.
//
// On the UNO Q the serial link to the MCU is a qcom geni UART whose receive
// DMA is re-armed by its interrupt after every message. While a CPU wakes from
// a deep idle state (cpu-sleep-0: 666 us) the incoming bytes can only wait in
// the UART's FIFO, which overflows at 1 Mbit/s. A limit below that exit
// latency keeps the CPUs in shallow idle states while the port is open.
package cpulatency

import (
	"encoding/binary"
	"fmt"
	"os"
)

// DevicePath is the kernel's PM QoS device for the CPU latency limit.
var DevicePath = "/dev/cpu_dma_latency"

// Hold asks the kernel to keep every CPU's wake-up latency at or below maxUs
// microseconds, for as long as the returned release function has not been
// called. The kernel drops the limit by itself if the process exits.
func Hold(maxUs int32) (release func() error, err error) {
	f, err := os.OpenFile(DevicePath, os.O_WRONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", DevicePath, err)
	}
	// The device takes a raw 32-bit value; the limit lasts while the file is open.
	if err := binary.Write(f, binary.NativeEndian, maxUs); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("writing %s: %w", DevicePath, err)
	}
	return f.Close, nil
}
