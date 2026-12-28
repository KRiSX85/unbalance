package core

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"unbalance/daemon/common"
	"unbalance/daemon/domain"
)

// Regressions for the targeted correction pass (Codex review findings 1-4).
// Isolated temp directories only.

// ---------- Finding 1: destination lost after quarantine ----------

func TestDestinationRemovedAfterQuarantineRestoresSource(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "after-quarantine" {
			if err := os.RemoveAll(filepath.Join(r.dst, vdItem)); err != nil {
				t.Fatal(err)
			}
		}
	})
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if !exists(filepath.Join(r.src, vdItem, "e01.mkv")) {
		t.Fatal("destination vanished after quarantine and the source was deleted: no copy remains")
	}
	if !res.Halted || len(res.Removed) != 0 || len(res.Quarantined) != 0 {
		t.Fatalf("must halt, remove nothing and restore the quarantined name: %+v", res)
	}
	if left := quarantineFilesUnder(t, r.src); len(left) != 0 {
		t.Fatalf("quarantine names must be restored: %v", left)
	}
}

func TestDestinationOfOneHardlinkMemberRemovedAfterQuarantineRestoresGroup(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"a.mkv": "SHARED"})
	a := filepath.Join(r.src, vdItem, "a.mkv")
	b := filepath.Join(r.src, vdItem, "b.mkv")
	if err := os.Link(a, b); err != nil {
		t.Skipf("hardlinks unsupported: %v", err)
	}
	snap := snapshotThenCopy(t, r)
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "after-quarantine" && filepath.Base(rel) == "b.mkv" {
			if err := os.Remove(filepath.Join(r.dst, vdItem, "b.mkv")); err != nil {
				t.Fatal(err)
			}
		}
	})
	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if !exists(a) || !exists(b) {
		t.Fatal("no group member may be unlinked when one member's destination is gone")
	}
	if !res.Halted || len(res.Removed) != 0 {
		t.Fatalf("%+v", res)
	}
	if left := quarantineFilesUnder(t, r.src); len(left) != 0 {
		t.Fatalf("all group names must be restored: %v", left)
	}
}

func TestDestinationRemovedAfterPartialDeletionHaltsWithAccurateCounts(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 2)
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "after-quarantine" && filepath.Base(rel) == "e02.mkv" {
			if err := os.Remove(filepath.Join(r.dst, vdItem, "e02.mkv")); err != nil {
				t.Fatal(err)
			}
		}
	})
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if !exists(filepath.Join(r.src, vdItem, "e02.mkv")) {
		t.Fatal("e02 source must be restored: its destination is gone")
	}
	if exists(filepath.Join(r.src, vdItem, "e01.mkv")) || !exists(filepath.Join(r.dst, vdItem, "e01.mkv")) {
		t.Fatal("e01 was verified and removed before the loss; its destination stays")
	}
	if !res.Halted || len(res.Removed) != 1 || !strings.Contains(res.Summary(), "partial deletion: removed 1 of") {
		t.Fatalf("must halt with accurate counts: removed=%v summary=%q", res.Removed, res.Summary())
	}
}

// ---------- Finding 2: direct selection of a quarantine file ----------

func TestDirectSelectionOfQuarantineFileIsRefused(t *testing.T) {
	r := newVDRoots(t)
	qrel := filepath.Join(vdItem, quarantinePrefix+"0123456789abcdef-e01.mkv")
	// A verified duplicate exists at the destination, so ordinary
	// verification would succeed if the file were treated as a source item.
	writeMirroredFile(t, r.src, r.dst, qrel, "abandoned copy")
	qpath := filepath.Join(r.src, qrel)

	pre, err := preflightDestination(vdCommand(r, qrel))
	if err != nil || len(pre.Conflicts) == 0 || !strings.Contains(pre.Summary(), "quarantine") {
		t.Fatalf("preflight must refuse a quarantine file as an item: %v %+v", err, pre)
	}
	for name, opts := range map[string]deletionOptions{
		"with snapshot": {PreTransfer: snapshotFor(t, vdCommand(r, qrel))},
		"remove source": {NoSnapshot: true},
	} {
		res, _ := verifiedRemoveSource(vdCommand(r, qrel), opts)
		if res.Complete() || len(res.Removed) != 0 {
			t.Fatalf("%s: a quarantine file must never be deleted as a source item: %+v", name, res)
		}
	}
	if data, err := os.ReadFile(qpath); err != nil || string(data) != "abandoned copy" {
		t.Fatalf("quarantine file must survive unchanged: %v %q", err, data)
	}
}

func TestSelectionInsideQuarantineNamedFolderIsRefused(t *testing.T) {
	r := newVDRoots(t)
	rel := filepath.Join("data/media/tv/Show", quarantinePrefix+"0123456789abcdef-Season 1", "e01.mkv")
	writeMirroredFile(t, r.src, r.dst, rel, "x")
	res, _ := verifiedRemoveSource(vdCommand(r, rel), deletionOptions{NoSnapshot: true})
	if res.Complete() || !exists(filepath.Join(r.src, rel)) {
		t.Fatalf("an item under a quarantine-named path must be refused: %+v", res)
	}
}

// ---------- Finding 3: recovery path after a parent rename ----------

func TestRestoreFailureAfterParentRenameReportsCurrentLocation(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	itemDir := filepath.Join(r.src, vdItem)
	target := filepath.Join(itemDir, "e01.mkv")
	setVerifiedDeleteHook(t, func(stage, rel string) {
		switch stage {
		case "before-quarantine":
			replaceByRename(t, target, "NEWER-IMPORT") // forces a mismatch, so restore runs
		case "after-quarantine":
			if err := os.Rename(itemDir, itemDir+".moved"); err != nil {
				t.Fatal(err)
			}
		}
	})
	setRestoreHook(t, func(from, to string) error { return errors.New("injected restore failure") })
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if len(res.Quarantined) != 1 {
		t.Fatalf("one stranded quarantine file expected: %+v", res)
	}
	reported := res.Quarantined[0]
	if strings.HasPrefix(reported, itemDir+string(filepath.Separator)) {
		t.Fatalf("reported recovery path points at the old location: %q", reported)
	}
	if strings.Contains(reported, "location could not be determined") {
		return // explicitly uncertain, not a wrong exact path
	}
	if !exists(reported) || filepath.Dir(reported) != itemDir+".moved" {
		t.Fatalf("reported path must be the file's current location: %q", reported)
	}
}

// ---------- Finding 4: Stop ownership ----------

func TestOwnedRealStopStillCancelsItsOperation(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1"})
	h.c.autoGatherRealState = &domain.AutoGatherRealState{Phase: domain.AutoGatherRealPhaseExecuting}
	h.c.autoGatherRealExec = true
	t.Cleanup(func() { h.c.autoGatherRealExec = false })
	prev := rsyncRunHook
	rsyncRunHook = func(c *Core, op *domain.Operation, cmd *domain.Command, args []string) (uint64, error) {
		n, err := prev(c, op, cmd, args)
		c.StopAutoGatherReal()
		return n, err
	}
	t.Cleanup(func() { rsyncRunHook = prev })
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA})
	h.run(t, op, "Move")
	if op.Commands[0].Status != common.CmdStopped || !exists(filepath.Join(h.roots["disk2"], showA, "e01.mkv")) {
		t.Fatalf("the owning session's Stop must cancel verification: %d %q", op.Commands[0].Status, op.Commands[0].Reason)
	}
}

func TestRemoveSourceStopDuringHashingRetainsSource(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "AAAA"})
	seedSource(t, h.roots["disk8"], showA, map[string]string{"e01.mkv": "AAAA"})
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA})
	op.Commands[0].Status = common.CmdFlagged
	historyOp(h, op)
	var once sync.Once
	setContentHashHook(t, func(side, path string, chunk int) error {
		once.Do(func() { h.c.stopped.Store(true) }) // generic Stop during hashing
		return nil
	})
	h.c.removeSourceByID(op.ID, op.Commands[0].ID)
	st := waitForTransferEnded(t, h.ch)
	waitForCondition(t, 2*time.Second, func() bool { return exists(h.c.ctx.Paths.HistoryFile) })
	cmd := st.Operation.Commands[0]
	if !exists(filepath.Join(h.roots["disk2"], showA, "e01.mkv")) {
		t.Fatal("Stop during Remove Source hashing must retain the source")
	}
	if cmd.Status != common.CmdFlagged || !strings.Contains(cmd.Reason, "stopped") {
		t.Fatalf("command stays Flagged (retryable) with a Stop reason: %d %q", cmd.Status, cmd.Reason)
	}
}

func TestRestoreFailureWithUnresolvableFolderSaysLocationUnknown(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	itemDir := filepath.Join(r.src, vdItem)
	target := filepath.Join(itemDir, "e01.mkv")
	setVerifiedDeleteHook(t, func(stage, rel string) {
		switch stage {
		case "before-quarantine":
			replaceByRename(t, target, "NEWER-IMPORT")
		case "after-quarantine":
			if err := os.Rename(itemDir, itemDir+".moved"); err != nil {
				t.Fatal(err)
			}
		}
	})
	setRestoreHook(t, func(from, to string) error { return errors.New("injected restore failure") })
	prev := fdPathHook
	fdPathHook = func(fd int) (string, error) { return "", errors.New("unavailable") }
	t.Cleanup(func() { fdPathHook = prev })
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if len(res.Quarantined) != 1 {
		t.Fatalf("%+v", res)
	}
	got := res.Quarantined[0]
	if !strings.Contains(got, "location could not be determined") || !strings.Contains(got, quarantinePrefix) || !strings.Contains(got, "inode") {
		t.Fatalf("an unconfirmed location must be stated explicitly with recovery details: %q", got)
	}
	if left := quarantineFilesUnder(t, itemDir+".moved"); len(left) != 1 {
		t.Fatalf("the file itself must survive: %v", left)
	}
}
