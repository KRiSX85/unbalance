package core

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cskr/pubsub"

	"unbalance/daemon/common"
	"unbalance/daemon/domain"
)

// Server-side Global Dry Run enforcement for History actions (Replay, Scatter
// Validate, Remove Source). Self-contained: temp directories only, and a
// refused action must never reach rsync or deletion.

type guardHarness struct {
	c        *Core
	ch       chan any
	src, dst string
	op       *domain.Operation
}

func newGuardHarness(t *testing.T, kind uint64) *guardHarness {
	t.Helper()
	tmp := t.TempDir()
	src := filepath.Join(tmp, "disk2")
	dst := filepath.Join(tmp, "disk8")
	entry := "data/media/tv/ShowA/Season 1"
	for _, root := range []string{src, dst} {
		mustMkdirAll(t, filepath.Join(root, entry))
		path := filepath.Join(root, entry, "e01.mkv")
		mustWriteFile(t, path, "episode")
		touchFixedGuard(t, path)
	}
	op := &domain.Operation{
		ID: "hist-op", OpKind: kind, BytesToTransfer: 1,
		RsyncArgs: []string{common.RsyncArgs, "-X"},
		Commands:  []*domain.Command{{ID: "cmd-1", Src: src, Dst: dst + "/", Entry: entry, Size: 1, Status: common.CmdFlagged}},
	}
	op.RsyncStrArgs = "-avPR -X"
	h := &guardHarness{src: src, dst: dst, op: op}
	h.c = &Core{
		ctx: &domain.Context{
			Config: domain.Config{RefreshRate: 10, SpeedWindow: "90s"},
			Paths:  domain.RuntimePaths{HistoryFile: filepath.Join(tmp, "unbalanced.hist"), LogFile: filepath.Join(tmp, "unbalanced.log")},
			Hub:    pubsub.New(64),
		},
		state: &domain.State{
			Status: common.OpNeutral,
			Unraid: &domain.Unraid{Disks: []*domain.Disk{{Name: "disk2", Path: src, Type: "Data"}, {Name: "disk8", Path: dst, Type: "Data"}}},
			History: &domain.History{
				Items: map[string]*domain.Operation{op.ID: op},
				Order: []string{op.ID},
			},
		},
		pendingPlans: map[string]*planTicket{},
	}
	h.ch = h.c.ctx.Hub.Sub("socket:broadcast")
	t.Cleanup(func() { h.c.ctx.Hub.Unsub(h.ch) })
	return h
}

func touchFixedGuard(t *testing.T, path string) {
	t.Helper()
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(path, ts, ts); err != nil {
		t.Fatal(err)
	}
}

func drainErrors(ch chan any, d time.Duration) []string {
	out := []string{}
	deadline := time.After(d)
	for {
		select {
		case msg := <-ch:
			if p, ok := msg.(*domain.Packet); ok && p.Topic == common.EventOperationError {
				out = append(out, fmt.Sprint(p.Payload))
			}
		case <-deadline:
			return out
		}
	}
}

func TestHistoryActionsRefusedWhileGlobalDryRunEnabled(t *testing.T) {
	actions := map[string]struct {
		kind uint64
		run  func(h *guardHarness)
	}{
		"replay":        {common.OpGatherMove, func(h *guardHarness) { h.c.replay(h.op.ID) }},
		"validate":      {common.OpScatterCopy, func(h *guardHarness) { h.c.scatterValidate(h.op.ID) }},
		"remove source": {common.OpGatherMove, func(h *guardHarness) { h.c.removeSourceByID(h.op.ID, h.op.Commands[0].ID) }},
	}
	mutations := map[string]func(h *guardHarness){
		"global dry run on":      func(h *guardHarness) { h.c.ctx.DryRun = true },
		"dry-run original":       func(h *guardHarness) { h.op.DryRun = true },
		"stored --dry-run arg":   func(h *guardHarness) { h.op.RsyncArgs = append(h.op.RsyncArgs, "--dry-run") },
		"stored -n short option": func(h *guardHarness) { h.op.RsyncArgs = []string{"-avPRn"} },
	}
	for actionName, action := range actions {
		for mutationName, mutate := range mutations {
			t.Run(actionName+"/"+mutationName, func(t *testing.T) {
				h := newGuardHarness(t, action.kind)
				mutate(h)
				action.run(h)

				if h.c.state.Status != common.OpNeutral || h.c.state.Operation != nil {
					t.Fatalf("no operation may start: status=%d", h.c.state.Status)
				}
				if errs := drainErrors(h.ch, 200*time.Millisecond); len(errs) == 0 {
					t.Fatal("expected an operation error to be published")
				}
				if _, err := os.Lstat(filepath.Join(h.src, h.op.Commands[0].Entry, "e01.mkv")); err != nil {
					t.Fatal("source must be untouched")
				}
				if h.op.Commands[0].Status != common.CmdFlagged {
					t.Fatalf("stored command must be unchanged, status=%d", h.op.Commands[0].Status)
				}
			})
		}
	}
}

func TestHistoryActionBlockedReasonAllowsRealOperationWhenDryRunOff(t *testing.T) {
	h := newGuardHarness(t, common.OpGatherMove)
	if reason := h.c.historyActionBlockedReason("Replay", *h.op); reason != "" {
		t.Fatalf("real operation with Global Dry Run off must be allowed, got %q", reason)
	}
	replay := h.c.createReplayOperation(*h.op)
	if replay.DryRun || rsyncArgsMayRequestDryRun(replay.RsyncArgs) {
		t.Fatalf("allowed replay is a real operation: %+v", replay.RsyncArgs)
	}
}

func TestRsyncArgsMayRequestDryRun(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"-avPR", "-X"}, false},
		{[]string{"-rcvPR", "-X"}, false},
		{[]string{"-avPR", "--dry-run"}, true},
		{[]string{"-avPRn"}, true},
		{[]string{"-n"}, true},
		{[]string{"--info=progress2"}, false},
	} {
		if got := rsyncArgsMayRequestDryRun(tc.args); got != tc.want {
			t.Fatalf("%v: got %v want %v", tc.args, got, tc.want)
		}
	}
}
