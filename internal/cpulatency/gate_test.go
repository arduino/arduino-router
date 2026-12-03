// This file is part of arduino-router.
//
// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package cpulatency

import (
	"testing"

	"github.com/stretchr/testify/require"
)

type countingHold struct{ holds, releases int }

func (c *countingHold) hold() func() {
	c.holds++
	return func() { c.releases++ }
}

func TestGateHoldsWhileAnyUserIsIn(t *testing.T) {
	var c countingHold
	g := NewGate(c.hold)

	g.Enter()
	g.Enter()
	require.Equal(t, countingHold{holds: 1}, c)
	g.Leave()
	require.Equal(t, countingHold{holds: 1}, c)
	g.Leave()
	require.Equal(t, countingHold{holds: 1, releases: 1}, c)

	g.Enter()
	require.Equal(t, countingHold{holds: 2, releases: 1}, c)
}

func TestGateCloseReleasesForGood(t *testing.T) {
	var c countingHold
	g := NewGate(c.hold)

	g.Enter()
	g.Close()
	require.Equal(t, countingHold{holds: 1, releases: 1}, c)
	g.Leave()
	g.Enter()
	require.Equal(t, countingHold{holds: 1, releases: 1}, c)
}
