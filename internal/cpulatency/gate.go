// This file is part of arduino-router.
//
// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package cpulatency

import "sync"

// Gate keeps a limit held while at least one user is in: the first Enter
// takes it and the last Leave releases it. Close releases it for good.
type Gate struct {
	mu      sync.Mutex
	hold    func() (release func())
	release func()
	users   int
	closed  bool
}

// NewGate returns a Gate that takes the limit with hold.
func NewGate(hold func() (release func())) *Gate {
	return &Gate{hold: hold}
}

// Enter adds a user, taking the limit if it is the first.
func (g *Gate) Enter() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	g.users++
	if g.users == 1 {
		g.release = g.hold()
	}
}

// Leave removes a user, releasing the limit if it was the last.
func (g *Gate) Leave() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.users == 0 {
		return
	}
	g.users--
	if g.users == 0 {
		g.release()
	}
}

// Close releases the limit if held; later calls do nothing.
func (g *Gate) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.closed && g.users > 0 {
		g.release()
	}
	g.closed = true
}
