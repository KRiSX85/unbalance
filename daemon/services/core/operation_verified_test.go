package core

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cskr/pubsub"

	"unbalance/daemon/common"
	"unbalance/daemon/domain"
)

// Integration tests for the shared Move path (runOperation → preflight →
// rsync → verified deletion), History actions and Auto Gather wiring.
// rsync is replaced by simulateRsync; all roots are temp directories.

type opHarness struct {
	c     *Core
	roots map[string]string
	ch    chan any

	mu        sync.Mutex
	rsyncRuns []string
}

func newOpHarness(t *testing.T, disks ...string) *opHarness {
	t.Helper()
	roots := deletionTestRoots(t, disks...)
	unraidDisks := make([]*domain.Disk, 0, len(disks))
	for _, name := range disks {
		unraidDisks = append(unraidDisks, &domain.Disk{Name: name, Path: roots[name], Type: "Data"})
	}
	stateDir := t.TempDir()
	h := &opHarness{roots: roots}
	h.c = &Core{
		ctx: &domain.Context{
			Config: domain.Config{RefreshRate: 10, SpeedWindow: "90s"},
			Paths: domain.RuntimePaths{
				HistoryFile: filepath.Join(stateDir, "unbalanced.hist"),
				LogFile:     filepath.Join(stateDir, "unbalanced.log"),
			},
			Hub: pubsub.New(256),
		},
		state: &domain.State{
			Status:  common.OpNeutral,
			Unraid:  &domain.Unraid{Disks: unraidDisks},
			History: &domain.History{Items: map[string]*domain.Operation{}, Order: []string{}},
		},
		pendingPlans: map[string]*planTicket{},
	}
	h.ch = h.c.ctx.Hub.Sub("socket:broadcast")
	t.Cleanup(func() { h.c.ctx.Hub.Unsub(h.ch) })

	prev := rsyncRunHook
	rsyncRunHook = func(c *Core, op *domain.Operation, cmd *domain.Command, args []string) (uint64, error) {
		h.mu.Lock()
		h.rsyncRuns = append(h.rsyncRuns, cmd.Entry)
		h.mu.Unlock()
		if err := simulateRsync(cmd.Src, cmd.Entry, cmd.Dst, rsyncArgsIncludeDryRun(args)); err != nil {
			return 0, err
		}
		cmd.Status = common.CmdCompleted
		return cmd.Size, nil
	}
	t.Cleanup(func() { rsyncRunHook = prev })
	return h
}

func (h *opHarness) runs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.rsyncRuns...)
}

// simulateRsync copies srcRoot/entry to dstRoot/entry like `rsync -aR`:
// preserves mode, mtime and symlinks; skips files whose size and mtime
// already match (rsync's quick check).
func simulateRsync(srcRoot, entry, dstRoot string, dryRun bool) error {
	if dryRun {
		return nil
	}
	return filepath.WalkDir(filepath.Join(srcRoot, entry), func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, _ := filepath.Rel(srcRoot, path)
		dst := filepath.Join(dstRoot, rel)
		fi, err := os.Lstat(path)
		if err != nil {
			return err
		}
		switch {
		case fi.IsDir():
			return os.MkdirAll(dst, fi.Mode().Perm())
		case fi.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			_ = os.Remove(dst)
			return os.Symlink(target, dst)
		case fi.Mode().IsRegular():
			if dfi, err := os.Lstat(dst); err == nil && dfi.Size() == fi.Size() && dfi.ModTime().Unix() == fi.ModTime().Unix() {
				return nil
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			in, err := os.Open(path)
			if err != nil {
				return err
			}
			defer in.Close()
			out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fi.Mode().Perm())
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, in); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
			return os.Chtimes(dst, fi.ModTime(), fi.ModTime())
		}
		return nil
	})
}

func seedSource(t *testing.T, root, entry string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, entry, name)
		mustMkdirAll(t, filepath.Dir(path))
		mustWriteFile(t, path, content)
		touchFixed(t, path)
	}
}

func (h *opHarness) moveOp(kind uint64, dryRun bool, dst string, cmds ...[2]string) *domain.Operation {
	op := &domain.Operation{ID: fmt.Sprintf("op-%d", time.Now().UnixNano()), OpKind: kind, DryRun: dryRun, RsyncArgs: []string{common.RsyncArgs, "-X"}}
	if dryRun {
		op.RsyncArgs = append(op.RsyncArgs, "--dry-run")
	}
	op.RsyncStrArgs = strings.Join(op.RsyncArgs, " ")
	for i, c := range cmds {
		op.Commands = append(op.Commands, &domain.Command{ID: fmt.Sprintf("c%d", i), Src: h.roots[c[0]], Dst: h.roots[dst] + "/", Entry: c[1], Size: 1, Status: common.CmdPending})
	}
	op.BytesToTransfer = uint64(len(cmds)) // real operations always have a non-zero total
	return op
}

func (h *opHarness) run(t *testing.T, op *domain.Operation, name string) {
	t.Helper()
	h.c.state.Status = op.OpKind
	h.c.state.Operation = op
	h.c.runOperation(name)
	if h.c.state.Status != common.OpNeutral {
		t.Fatalf("status=%d want neutral after operation", h.c.state.Status)
	}
	// historyWrite runs asynchronously; let it land before temp dir cleanup.
	if !waitForCondition(t, 2*time.Second, func() bool { return exists(h.c.ctx.Paths.HistoryFile) }) {
		t.Fatal("operation history was not written")
	}
}

const showA = "data/media/tv/ShowA/Season 1"
const showB = "data/media/tv/ShowB/Season 2"

// ---------- manual Gather / Scatter through runOperation ----------

func TestManualGatherMoveVerifiedEndToEnd(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk3", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1", "e02.mkv": "a2"})
	seedSource(t, h.roots["disk3"], showB, map[string]string{"e01.mkv": "b1"})
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA}, [2]string{"disk3", showB})
	h.run(t, op, "Move")

	for _, cmd := range op.Commands {
		if cmd.Status != common.CmdCompleted || cmd.Retained != 0 {
			t.Fatalf("cmd %s status=%d reason=%q", cmd.Entry, cmd.Status, cmd.Reason)
		}
	}
	if exists(filepath.Join(h.roots["disk2"], showA)) || exists(filepath.Join(h.roots["disk3"], showB)) {
		t.Fatal("verified sources must be removed")
	}
	if !exists(filepath.Join(h.roots["disk8"], showA, "e02.mkv")) || !exists(filepath.Join(h.roots["disk8"], showB, "e01.mkv")) {
		t.Fatal("destination must hold the files")
	}
	if exists(filepath.Join(h.roots["disk2"], "data/media/tv/ShowA")) {
		t.Fatal("Gather prunes empty show folders")
	}
}

func TestManualScatterMoveVerifiedWithoutPruning(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1"})
	op := h.moveOp(common.OpScatterMove, false, "disk8", [2]string{"disk2", showA})
	h.run(t, op, "Move")
	if op.Commands[0].Status != common.CmdCompleted || exists(filepath.Join(h.roots["disk2"], showA)) {
		t.Fatalf("status=%d reason=%q", op.Commands[0].Status, op.Commands[0].Reason)
	}
	if !exists(filepath.Join(h.roots["disk2"], "data/media/tv/ShowA")) {
		t.Fatal("Scatter keeps historical behaviour: no parent pruning")
	}
}

func TestManualMoveDestinationConflictSkipsTransferAndKeepsBoth(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk3", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "older"})
	newer := filepath.Join(h.roots["disk8"], showA, "e01.mkv")
	mustMkdirAll(t, filepath.Dir(newer))
	mustWriteFile(t, newer, "newer, upgraded version")
	seedSource(t, h.roots["disk3"], showB, map[string]string{"e01.mkv": "b1"})

	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA}, [2]string{"disk3", showB})
	h.run(t, op, "Move")

	if op.Commands[0].Status != common.CmdFlagged || !strings.Contains(op.Commands[0].Reason, "destination conflict") {
		t.Fatalf("conflict must flag: status=%d reason=%q", op.Commands[0].Status, op.Commands[0].Reason)
	}
	for _, run := range h.runs() {
		if run == showA {
			t.Fatal("rsync must not run for a conflicting item")
		}
	}
	if data, _ := os.ReadFile(newer); string(data) != "newer, upgraded version" {
		t.Fatal("destination version must not be overwritten")
	}
	if !exists(filepath.Join(h.roots["disk2"], showA, "e01.mkv")) {
		t.Fatal("source must remain")
	}
	if op.Commands[1].Status != common.CmdCompleted {
		t.Fatalf("other items continue: %d %q", op.Commands[1].Status, op.Commands[1].Reason)
	}
}

func TestManualMovePreExistingDuplicateIsHashed(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "AAAA"})
	seedSource(t, h.roots["disk8"], showA, map[string]string{"e01.mkv": "BBBB"}) // same size+mtime, different content
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA})
	h.run(t, op, "Move")
	cmd := op.Commands[0]
	if cmd.Status != common.CmdFlagged || !strings.Contains(cmd.Reason, "content differs") || cmd.Retained == 0 {
		t.Fatalf("status=%d reason=%q retained=%d", cmd.Status, cmd.Reason, cmd.Retained)
	}
	if !exists(filepath.Join(h.roots["disk2"], showA, "e01.mkv")) {
		t.Fatal("source must remain when duplicate content differs")
	}

	h2 := newOpHarness(t, "disk2", "disk8")
	seedSource(t, h2.roots["disk2"], showA, map[string]string{"e01.mkv": "AAAA"})
	seedSource(t, h2.roots["disk8"], showA, map[string]string{"e01.mkv": "AAAA"})
	op2 := h2.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA})
	h2.run(t, op2, "Move")
	if op2.Commands[0].Status != common.CmdCompleted || exists(filepath.Join(h2.roots["disk2"], showA)) {
		t.Fatalf("identical duplicate must be removed: %d %q", op2.Commands[0].Status, op2.Commands[0].Reason)
	}
}

func TestManualMoveFailedTransferDeletesNothing(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1"})
	rsyncRunHook = func(c *Core, op *domain.Operation, cmd *domain.Command, args []string) (uint64, error) {
		cmd.Status = common.CmdStopped
		cmd.Reason = rsyncExitReason(11)
		return 0, fmt.Errorf("exit status 11")
	}
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA})
	h.run(t, op, "Move")
	if op.Commands[0].Status != common.CmdStopped || !exists(filepath.Join(h.roots["disk2"], showA, "e01.mkv")) {
		t.Fatalf("failed transfer must not delete: %d %q", op.Commands[0].Status, op.Commands[0].Reason)
	}
}

func TestManualMoveFileAddedDuringTransferIsRetainedAndFlagged(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1"})
	inner := rsyncRunHook
	rsyncRunHook = func(c *Core, op *domain.Operation, cmd *domain.Command, args []string) (uint64, error) {
		n, err := inner(c, op, cmd, args)
		// Mover/import writes a new episode after rsync listed the folder.
		seedSource(t, h.roots["disk2"], showA, map[string]string{"e02.mkv": "new"})
		return n, err
	}
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA})
	h.run(t, op, "Move")
	cmd := op.Commands[0]
	if cmd.Status != common.CmdFlagged || cmd.Retained == 0 || !strings.Contains(cmd.Reason, "source retained") {
		t.Fatalf("status=%d reason=%q", cmd.Status, cmd.Reason)
	}
	if !exists(filepath.Join(h.roots["disk2"], showA, "e02.mkv")) || !exists(filepath.Join(h.roots["disk2"], showA, "e01.mkv")) {
		t.Fatal("whole item must be retained")
	}
}

func TestManualMovePartialDeletionHaltsAndAbortsOperation(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk3", "disk8")
	files := map[string]string{}
	for i := 1; i <= 6; i++ {
		files[fmt.Sprintf("e%02d.mkv", i)] = fmt.Sprintf("episode-%02d", i)
	}
	seedSource(t, h.roots["disk2"], showA, files)
	seedSource(t, h.roots["disk3"], showB, map[string]string{"e01.mkv": "b1"})
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "before-unlink" && strings.HasSuffix(rel, "e03.mkv") {
			path := filepath.Join(h.roots["disk2"], showA, "e03.mkv")
			mustWriteFile(t, path, "EPISODE-03")
			touchFixed(t, path)
		}
	})
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA}, [2]string{"disk3", showB})
	h.run(t, op, "Move")

	cmd := op.Commands[0]
	if cmd.Status != common.CmdFlagged || !strings.Contains(cmd.Reason, "partial deletion: removed 2 of") || cmd.Removed != 2 {
		t.Fatalf("status=%d removed=%d reason=%q", cmd.Status, cmd.Removed, cmd.Reason)
	}
	if op.Commands[1].Status != common.CmdPending {
		t.Fatalf("operation must abort before the next item, got status %d", op.Commands[1].Status)
	}
	for _, run := range h.runs() {
		if run == showB {
			t.Fatal("no further transfers after a halted deletion")
		}
	}
	if !exists(filepath.Join(h.roots["disk3"], showB, "e01.mkv")) {
		t.Fatal("untouched item must remain on its source")
	}
	for i := 1; i <= 6; i++ {
		if !exists(filepath.Join(h.roots["disk8"], showA, fmt.Sprintf("e%02d.mkv", i))) {
			t.Fatal("destination must hold every file")
		}
	}
}

func TestManualMoveSameSizeRewriteDuringTransferIsRetained(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "episode-01", "e02.mkv": "episode-02"})
	rsyncRunHook = func(c *Core, op *domain.Operation, cmd *domain.Command, args []string) (uint64, error) {
		// A writer rewrites e01 with the same size and restores its mtime
		// while "rsync" runs; the copy then carries the new bytes with
		// identical size and mtime, so only ctime reveals the change.
		path := filepath.Join(h.roots["disk2"], showA, "e01.mkv")
		mustWriteFile(t, path, "EPISODE-01")
		touchFixed(t, path)
		if err := simulateRsync(cmd.Src, cmd.Entry, cmd.Dst, false); err != nil {
			return 0, err
		}
		cmd.Status = common.CmdCompleted
		return cmd.Size, nil
	}
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA})
	h.run(t, op, "Move")
	cmd := op.Commands[0]
	if cmd.Status != common.CmdFlagged || !strings.Contains(cmd.Reason, "changed during transfer") {
		t.Fatalf("status=%d reason=%q", cmd.Status, cmd.Reason)
	}
	if !exists(filepath.Join(h.roots["disk2"], showA, "e01.mkv")) || !exists(filepath.Join(h.roots["disk2"], showA, "e02.mkv")) {
		t.Fatal("whole item must be retained")
	}
}

func TestManualMoveFileCreatedAndCopiedDuringTransferIsRetained(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1"})
	inner := rsyncRunHook
	rsyncRunHook = func(c *Core, op *domain.Operation, cmd *domain.Command, args []string) (uint64, error) {
		// Appears after the pre-transfer inventory but early enough for rsync
		// to copy it, so it matches at the destination.
		seedSource(t, h.roots["disk2"], showA, map[string]string{"e02.mkv": "new"})
		return inner(c, op, cmd, args)
	}
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA})
	h.run(t, op, "Move")
	cmd := op.Commands[0]
	if cmd.Status != common.CmdFlagged || !strings.Contains(cmd.Reason, "appeared during transfer") {
		t.Fatalf("status=%d reason=%q", cmd.Status, cmd.Reason)
	}
	if !exists(filepath.Join(h.roots["disk2"], showA, "e02.mkv")) {
		t.Fatal("file that appeared during the transfer must be retained")
	}
}

func TestManualMoveDryRunDeletesNothing(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1"})
	op := h.moveOp(common.OpGatherMove, true, "disk8", [2]string{"disk2", showA})
	h.run(t, op, "Move")
	if !exists(filepath.Join(h.roots["disk2"], showA, "e01.mkv")) {
		t.Fatal("dry run must not delete")
	}
}

func TestManualMoveConcurrentWriterUnderRunOperation(t *testing.T) {
	for iter := 0; iter < 5; iter++ {
		h := newOpHarness(t, "disk2", "disk8")
		files := map[string]string{}
		for i := 1; i <= 15; i++ {
			files[fmt.Sprintf("e%02d.mkv", i)] = fmt.Sprintf("ep%02d", i)
		}
		seedSource(t, h.roots["disk2"], showA, files)
		stop := make(chan struct{})
		var created []string
		var mu sync.Mutex
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				path := filepath.Join(h.roots["disk2"], showA, fmt.Sprintf("w%04d.srt", n))
				if os.WriteFile(path, []byte("x"), 0o644) == nil {
					mu.Lock()
					created = append(created, path)
					mu.Unlock()
				}
				time.Sleep(100 * time.Microsecond)
			}
		}()
		op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA})
		h.run(t, op, "Move")
		close(stop)
		wg.Wait()
		mu.Lock()
		for _, path := range created {
			if !exists(path) {
				rel, _ := filepath.Rel(h.roots["disk2"], path)
				if !exists(filepath.Join(h.roots["disk8"], rel)) {
					t.Fatalf("iteration %d: file lost: %s", iter, path)
				}
			}
		}
		mu.Unlock()
	}
}

// ---------- History: Remove source ----------

// waitForTransferEnded synchronises with an asynchronous operation through the
// hub (a channel, so it establishes happens-before) instead of polling
// unsynchronised Core fields. It returns the published state.
func waitForTransferEnded(t *testing.T, ch chan any) *domain.State {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case msg := <-ch:
			if p, ok := msg.(*domain.Packet); ok && p.Topic == common.EventTransferEnded {
				if st, ok := p.Payload.(*domain.State); ok {
					return st
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for transfer:ended")
			return nil
		}
	}
}

func historyOp(h *opHarness, op *domain.Operation) {
	h.c.state.History.Items[op.ID] = op
	h.c.state.History.Order = append([]string{op.ID}, h.c.state.History.Order...)
}

func TestRemoveSourceVerifiesAndHashesEverything(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "AAAA"})
	seedSource(t, h.roots["disk8"], showA, map[string]string{"e01.mkv": "BBBB"})
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA})
	op.Commands[0].Status = common.CmdFlagged
	historyOp(h, op)

	h.c.removeSourceByID(op.ID, op.Commands[0].ID)
	st := waitForTransferEnded(t, h.ch)
	waitForCondition(t, 2*time.Second, func() bool { return exists(h.c.ctx.Paths.HistoryFile) })
	cmd := st.Operation.Commands[0]
	if cmd.Status != common.CmdFlagged || !strings.Contains(cmd.Reason, "content differs") {
		t.Fatalf("same-metadata different-content must stay flagged: %d %q", cmd.Status, cmd.Reason)
	}
	if !exists(filepath.Join(h.roots["disk2"], showA, "e01.mkv")) {
		t.Fatal("source must remain")
	}

	h2 := newOpHarness(t, "disk2", "disk8")
	seedSource(t, h2.roots["disk2"], showA, map[string]string{"e01.mkv": "AAAA"})
	seedSource(t, h2.roots["disk8"], showA, map[string]string{"e01.mkv": "AAAA"})
	op2 := h2.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA})
	op2.Commands[0].Status = common.CmdFlagged
	historyOp(h2, op2)
	h2.c.removeSourceByID(op2.ID, op2.Commands[0].ID)
	st2 := waitForTransferEnded(t, h2.ch)
	waitForCondition(t, 2*time.Second, func() bool { return exists(h2.c.ctx.Paths.HistoryFile) })
	if st2.Operation.Commands[0].Status != common.CmdCompleted || exists(filepath.Join(h2.roots["disk2"], showA)) {
		t.Fatal("verified removal must complete")
	}
}

// ---------- Global Dry Run: allowed path (refusals are in history_guard_test.go) ----------

func TestReplayAllowedWhenGlobalDryRunOffRunsRealTransfer(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1"})
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA})
	historyOp(h, op)
	h.c.replay(op.ID)
	waitForTransferEnded(t, h.ch)
	if len(h.runs()) != 1 {
		t.Fatalf("replay did not run: runs=%v", h.runs())
	}
	waitForCondition(t, 2*time.Second, func() bool { return exists(h.c.ctx.Paths.HistoryFile) })
	if exists(filepath.Join(h.roots["disk2"], showA)) || !exists(filepath.Join(h.roots["disk8"], showA, "e01.mkv")) {
		t.Fatal("allowed replay performs a verified real move")
	}
}

// ---------- Auto Gather wiring ----------

func setDestinationConflictsHook(t *testing.T, hook func(plan *domain.Plan, targetPath string) []string) {
	t.Helper()
	prev := autoGatherDestinationConflictsHook
	autoGatherDestinationConflictsHook = hook
	t.Cleanup(func() { autoGatherDestinationConflictsHook = prev })
}

func TestControlledSkipsShowWithDestinationConflict(t *testing.T) {
	c := newCoreForControlledTest(t)
	var executed []string
	var mu sync.Mutex
	installControlledShowHooks(t, 2, arrayOnlyPlan, func(c *Core, plan *domain.Plan, tp string) gatherExecResult {
		mu.Lock()
		executed = append(executed, plan.ChosenFolders[0])
		mu.Unlock()
		return gatherExecResult{outcome: gatherExecSuccess, moveBytes: 100}
	})
	setDestinationConflictsHook(t, func(plan *domain.Plan, targetPath string) []string {
		if plan != nil && len(plan.ChosenFolders) > 0 && strings.HasSuffix(plan.ChosenFolders[0], "ShowA") {
			return []string{"/mnt/disk1/data/media/tv/ShowA/e01.mkv: a different file already exists at the destination"}
		}
		return nil
	})
	if _, err := c.StartAutoGatherControlled(domain.AutoGatherControlledStartRequest{Confirm: true, MaxShows: 2, MaxBytes: gib(50)}); err != nil {
		t.Fatal(err)
	}
	if !waitForCondition(t, 3*time.Second, func() bool { return controlledTerminal(c) }) {
		t.Fatal("session did not end")
	}
	final := c.GetAutoGatherControlledState()
	mu.Lock()
	defer mu.Unlock()
	for _, p := range executed {
		if strings.HasSuffix(p, "ShowA") {
			t.Fatal("conflicting show must never execute")
		}
	}
	found := false
	for _, rec := range final.Skipped {
		if strings.HasSuffix(rec.ShowPath, "ShowA") && strings.Contains(rec.Reason, "destination conflict") {
			found = true
		}
	}
	if !found || len(final.Completed) != 1 {
		t.Fatalf("skipped=%+v completed=%d", final.Skipped, len(final.Completed))
	}
}

func TestStage3CRefusesDestinationConflict(t *testing.T) {
	c := newCoreForRealTest()
	defer installRealCanonicalStub("data/media/tv/A", "disk1", 100)()
	setDestinationConflictsHook(t, func(plan *domain.Plan, targetPath string) []string {
		return []string{"x: a different file already exists at the destination"}
	})
	prep := c.PrepareAutoGatherReal(domain.AutoGatherRealPrepareRequest{ShowPath: "data/media/tv/A"})
	if !strings.Contains(prep.Error, "destination conflict") {
		t.Fatalf("prepare must refuse: %q", prep.Error)
	}
}

func TestDryRunReportsDestinationConflictAsSkip(t *testing.T) {
	prevExec := autoGatherDryRunExecuteHook
	prevScan := autoGatherDryRunScanHook
	prevRefresh := autoGatherDryRunRefreshHook
	prevRescore := autoGatherDryRunRescoreHook
	prevCanon := autoGatherDryRunCanonicalHook
	prevPlan := autoGatherDryRunBuildPlanHook
	t.Cleanup(func() {
		autoGatherDryRunExecuteHook = prevExec
		autoGatherDryRunScanHook = prevScan
		autoGatherDryRunRefreshHook = prevRefresh
		autoGatherDryRunRescoreHook = prevRescore
		autoGatherDryRunCanonicalHook = prevCanon
		autoGatherDryRunBuildPlanHook = prevPlan
	})
	installDefaultDryRunLoopHooks()
	autoGatherDryRunRefreshHook = func(c *Core) *domain.Unraid { return c.state.Unraid }
	var executions int32
	autoGatherDryRunExecuteHook = func(c *Core, plan *domain.Plan, targetPath string) gatherExecResult {
		atomic.AddInt32(&executions, 1)
		return gatherExecResult{outcome: gatherExecSuccess, moveBytes: 1}
	}
	var calls int32
	setDestinationConflictsHook(t, func(plan *domain.Plan, targetPath string) []string {
		if atomic.AddInt32(&calls, 1) == 1 {
			return []string{"x: a different file already exists at the destination"}
		}
		return nil
	})
	c := newCoreForDryRunLoopTest()
	c.runAutoGatherDryRunLoopForTest()
	st := c.GetAutoGatherDryRunState()
	foundSkip := false
	for _, rec := range st.Skipped {
		if strings.Contains(rec.Reason, "destination conflict") {
			foundSkip = true
		}
	}
	if !foundSkip || atomic.LoadInt32(&executions) != 1 {
		t.Fatalf("skipped=%+v executions=%d phase=%q", st.Skipped, executions, st.Phase)
	}
}

func TestControlledRetainedSourceFailsSession(t *testing.T) {
	c := newCoreForControlledTest(t)
	installControlledShowHooks(t, 1, arrayOnlyPlan, func(c *Core, plan *domain.Plan, tp string) gatherExecResult {
		op := &domain.Operation{Commands: []*domain.Command{{Status: common.CmdFlagged, Retained: 2, Reason: "source retained: 2 entries could not be verified at the destination: e02.mkv (appeared after inventory; not transferred)"}}}
		return classifyGatherRealResult(op, 100, false)
	})
	if _, err := c.StartAutoGatherControlled(domain.AutoGatherControlledStartRequest{Confirm: true, MaxShows: 1, MaxBytes: gib(50)}); err != nil {
		t.Fatal(err)
	}
	if !waitForCondition(t, 3*time.Second, func() bool { return controlledTerminal(c) }) {
		t.Fatal("session did not end")
	}
	final := c.GetAutoGatherControlledState()
	if final.Phase != domain.AutoGatherControlledPhaseFailed || !strings.Contains(final.FailureReason, "source retained") || len(final.Completed) != 0 {
		t.Fatalf("phase=%q failure=%q completed=%d", final.Phase, final.FailureReason, len(final.Completed))
	}
}
