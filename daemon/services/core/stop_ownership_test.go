package core

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"unbalance/daemon/common"
	"unbalance/daemon/domain"
)

// Regression tests for the atomic, operation-scoped Stop latch: session Stop
// ownership, stale session flags, admission timing and Stop between items.
// Isolated temp directories only.

func TestStaleControlledStopDoesNotCancelLaterManualMove(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk8")
	h.c.autoGatherControlledRun = &domain.AutoGatherControlledState{Phase: domain.AutoGatherControlledPhaseStopped}
	h.c.autoGatherControlledStopRequested = true // left over from the finished session
	h.c.StopAutoGatherControlled()               // a further Stop aimed at the finished session
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1"})
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA})
	h.run(t, op, "Move")
	if op.Commands[0].Status != common.CmdCompleted || exists(filepath.Join(h.roots["disk2"], showA, "e01.mkv")) {
		t.Fatalf("an unrelated Move must not be cancelled by a stale Stop: status=%d reason=%q", op.Commands[0].Status, op.Commands[0].Reason)
	}
}

func TestStopDuringDeletionStopsBeforeNextItem(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk3", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1"})
	seedSource(t, h.roots["disk3"], showB, map[string]string{"e01.mkv": "b1"})
	var once sync.Once
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "before-unlink" {
			once.Do(func() { h.c.stopped.Store(true) }) // deletion already started
		}
	})
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA}, [2]string{"disk3", showB})
	h.run(t, op, "Move")
	if op.Commands[0].Status != common.CmdCompleted {
		t.Fatalf("an item whose deletion started is finished: %d %q", op.Commands[0].Status, op.Commands[0].Reason)
	}
	if op.Commands[1].Status != common.CmdStopped || !strings.Contains(op.Commands[1].Reason, "stopped by the user") {
		t.Fatalf("next item must not run: %d %q", op.Commands[1].Status, op.Commands[1].Reason)
	}
	if runs := h.runs(); len(runs) != 1 {
		t.Fatalf("rsync must not start for the next item: %v", runs)
	}
	if !exists(filepath.Join(h.roots["disk3"], showB, "e01.mkv")) {
		t.Fatal("next item's source must be untouched")
	}
}

func TestIdleAutoGatherStopsDoNotCancelManualMove(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk3", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1"})
	seedSource(t, h.roots["disk3"], showB, map[string]string{"e01.mkv": "b1"})
	prev := rsyncRunHook
	rsyncRunHook = func(c *Core, op *domain.Operation, cmd *domain.Command, args []string) (uint64, error) {
		n, err := prev(c, op, cmd, args)
		// Stop requests aimed at idle Auto Gather sessions (API calls).
		c.StopAutoGatherReal()
		c.StopAutoGatherDryRun()
		c.StopAutoGatherControlled()
		return n, err
	}
	t.Cleanup(func() { rsyncRunHook = prev })
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA}, [2]string{"disk3", showB})
	h.run(t, op, "Move")
	for _, cmd := range op.Commands {
		if cmd.Status != common.CmdCompleted {
			t.Fatalf("idle Auto Gather Stop must not affect a manual Move: %s status=%d reason=%q", cmd.Entry, cmd.Status, cmd.Reason)
		}
	}
}

func TestGenericStopBetweenAdmissionAndWorkerStartIsHonoured(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1"})
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA})
	// Admission (as gatherMove does), then Stop before the worker starts.
	h.c.state.Status = op.OpKind
	h.c.state.Operation = op
	h.c.stopped.Store(true)
	h.c.runOperation("Move")
	if len(h.runs()) != 0 {
		t.Fatalf("a Stop accepted after admission must prevent the transfer: runs=%v", h.runs())
	}
	if op.Commands[0].Status != common.CmdStopped || !exists(filepath.Join(h.roots["disk2"], showA, "e01.mkv")) {
		t.Fatalf("status=%d reason=%q", op.Commands[0].Status, op.Commands[0].Reason)
	}
	waitForCondition(t, 2*time.Second, func() bool { return exists(h.c.ctx.Paths.HistoryFile) })
}
