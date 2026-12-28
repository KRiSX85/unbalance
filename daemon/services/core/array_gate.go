package core

import (
	"fmt"
	"strings"
	"time"

	"unbalance/daemon/domain"
)

// autoGatherArrayGateHook replaces the full gate evaluation in tests.
var autoGatherArrayGateHook func(c *Core) domain.AutoGatherArrayGate

// arrayBusyReason returns "" when real Auto Gather work may proceed, or the
// first reason it must not. Policy (operator decision, Nov 2026): parity
// checks block while running OR paused, so either resync field being non-zero
// counts as busy, and missing/unparseable resync fields also count as busy.
// mdResyncAction is deliberately ignored: Unraid leaves it populated
// (e.g. "check P Q") while idle.
func arrayBusyReason(u *domain.Unraid, mover bool, moverInfo string) string {
	if u == nil {
		return "array state unavailable"
	}
	if u.State != "STARTED" {
		state := u.State
		if state == "" {
			state = "unknown"
		}
		return fmt.Sprintf("array is not started (state %s)", state)
	}
	if !u.ResyncKnown {
		return "array state incomplete: mdResync/mdResyncPos missing or unreadable in var.ini; parity activity cannot be ruled out"
	}
	if u.Resync > 0 || u.ResyncPos > 0 {
		return fmt.Sprintf("parity check, sync or rebuild is running or paused (mdResync=%d, mdResyncPos=%d)", u.Resync, u.ResyncPos)
	}
	if len(u.ArrayDiskIssues) > 0 {
		return "array disk not healthy: " + strings.Join(u.ArrayDiskIssues, ", ")
	}
	if mover {
		if moverInfo == "" {
			moverInfo = "Mover is running"
		}
		return moverInfo
	}
	return ""
}

// AutoGatherArrayGate reads fresh array state (never cached) and checks Mover
// activity. It is read-only and safe to call at any time.
func (c *Core) AutoGatherArrayGate() domain.AutoGatherArrayGate {
	if autoGatherArrayGateHook != nil {
		return autoGatherArrayGateHook(c)
	}
	gate := domain.AutoGatherArrayGate{CheckedAt: time.Now().UTC().Format(time.RFC3339)}

	unraid, err := c.refreshUnraidStrict()
	if err != nil {
		unraid = nil
	}
	mover, moverInfo := moverActive()

	if unraid != nil {
		gate.State = unraid.State
		gate.Resync = unraid.Resync
		gate.ResyncPos = unraid.ResyncPos
		gate.DiskIssues = append([]string(nil), unraid.ArrayDiskIssues...)
	}
	gate.Mover = mover
	gate.MoverInfo = moverInfo

	reason := arrayBusyReason(unraid, mover, moverInfo)
	if unraid == nil && err != nil {
		reason = fmt.Sprintf("array state unavailable: %s", err)
	}
	gate.Busy = reason != ""
	gate.Reason = reason
	return gate
}

// autoGatherArrayBusyReason is the call-site helper: "" means proceed.
func (c *Core) autoGatherArrayBusyReason() string {
	gate := c.AutoGatherArrayGate()
	if !gate.Busy {
		return ""
	}
	if gate.Reason == "" {
		return "array is busy"
	}
	return gate.Reason
}
