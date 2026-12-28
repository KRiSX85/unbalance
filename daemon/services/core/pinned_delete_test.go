package core

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"unbalance/daemon/common"
	"unbalance/daemon/domain"
)

// Regression tests for descriptor-relative deletion, quarantine recovery,
// fsync ordering, operation-scoped Stop and fail-closed readiness.
// Isolated temp directories only.

func setRestoreHook(t *testing.T, hook func(from, to string) error) {
	t.Helper()
	prev := renameRestoreHook
	renameRestoreHook = hook
	t.Cleanup(func() { renameRestoreHook = prev })
}

func setPinnedIdentityHook(t *testing.T, hook func(path string, id fileIdentity) fileIdentity) {
	t.Helper()
	prev := pinnedIdentityHook
	pinnedIdentityHook = hook
	t.Cleanup(func() { pinnedIdentityHook = prev })
}

func inodeOf(t *testing.T, path string) uint64 {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Ino
}

func quarantineFilesUnder(t *testing.T, root string) []string {
	t.Helper()
	found := []string{}
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err == nil && isQuarantineName(d.Name()) {
			found = append(found, path)
		}
		return nil
	})
	return found
}

// replaceByRename puts new content at path through a rename-over (new inode),
// the way an importer replaces a file, keeping the fixed mtime.
func replaceByRename(t *testing.T, path, content string) {
	t.Helper()
	tmp := path + ".incoming"
	mustWriteFile(t, tmp, content)
	touchFixed(t, tmp)
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// ---------- Finding 1: path replacement around removal ----------

func TestPinnedSourceAncestorSymlinkSwapNeverTouchesOutside(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 2)
	outside := filepath.Join(filepath.Dir(r.src), "outside")
	mustMkdirAll(t, outside)
	writeMirroredFile(t, outside, outside+"-unused", "e02.mkv", "episode-02") // identical bytes and mtime
	itemDir := filepath.Join(r.src, vdItem)
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "before-unlink" && filepath.Base(rel) == "e02.mkv" {
			if err := os.Rename(itemDir, itemDir+".moved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, itemDir); err != nil {
				t.Fatal(err)
			}
		}
	})
	res, err := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Halted || !strings.Contains(res.HaltReason, "moved or replaced") {
		t.Fatalf("ancestor swap must halt: %+v", res)
	}
	if !exists(filepath.Join(outside, "e02.mkv")) {
		t.Fatal("a file outside the verified folder was deleted")
	}
	if !exists(filepath.Join(itemDir+".moved", "e02.mkv")) {
		t.Fatal("the unremoved verified file must remain in the moved folder")
	}
}

func TestQuarantineDetectsFinalNameReplacementAndRestores(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	target := filepath.Join(r.src, vdItem, "e01.mkv")
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "before-quarantine" && filepath.Base(rel) == "e01.mkv" {
			replaceByRename(t, target, "NEWER-IMPORT") // after the last check, before the rename
		}
	})
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if !res.Halted || !strings.Contains(res.HaltReason, "replaced or modified just before deletion; restored") {
		t.Fatalf("final-name replacement must be detected: %+v", res)
	}
	if data, _ := os.ReadFile(target); string(data) != "NEWER-IMPORT" {
		t.Fatalf("the replacing file must be restored intact, got %q", data)
	}
	if len(res.Removed) != 0 || len(quarantineFilesUnder(t, r.src)) != 0 || len(res.Quarantined) != 0 {
		t.Fatalf("nothing removed and no quarantine leftovers: %+v", res)
	}
}

func TestPinnedSourceFolderReplacedBeforeRemovalHalts(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 2)
	itemDir := filepath.Join(r.src, vdItem)
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "before-unlink" && filepath.Base(rel) == "e01.mkv" {
			if err := os.Rename(itemDir, itemDir+".old"); err != nil {
				t.Fatal(err)
			}
			mustMkdirAll(t, itemDir)
			mustWriteFile(t, filepath.Join(itemDir, "e01.mkv"), "episode-01")
			touchFixed(t, filepath.Join(itemDir, "e01.mkv"))
		}
	})
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if !res.Halted || len(res.Removed) != 0 {
		t.Fatalf("replaced source folder must halt before any removal: %+v", res)
	}
	if !exists(filepath.Join(itemDir, "e01.mkv")) || !exists(filepath.Join(itemDir+".old", "e01.mkv")) {
		t.Fatal("both the replacement and the original must remain")
	}
}

func TestPinnedDestinationFolderReplacedAfterVerificationRetains(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 2)
	dstItem := filepath.Join(r.dst, vdItem)
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "after-verify" {
			if err := os.Rename(dstItem, dstItem+".old"); err != nil {
				t.Fatal(err)
			}
			// Identical-looking copies at the expected path: new inodes.
			for i, name := range []string{"e01.mkv", "e02.mkv"} {
				mustMkdirAll(t, dstItem)
				mustWriteFile(t, filepath.Join(dstItem, name), []string{"episode-01", "episode-02"}[i])
				touchFixed(t, filepath.Join(dstItem, name))
			}
			mustMkdirAll(t, filepath.Join(dstItem, "extras"))
		}
	})
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if res.Complete() || len(res.Removed) != 0 {
		t.Fatalf("destination folder replaced after verification must retain: %+v", res)
	}
	if !retainedContains(res, "moved or replaced") && !retainedContains(res, "destination changed before deletion") {
		t.Fatalf("expected a destination-changed reason: %+v", res)
	}
}

func TestPinnedDestinationSymlinkToSourceIsRefused(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	dstItem := filepath.Join(r.dst, vdItem)
	if err := os.RemoveAll(dstItem); err != nil {
		t.Fatal(err)
	}
	// The destination folder points back at the source folder: verifying the
	// source against itself would trivially "match".
	if err := os.Symlink(filepath.Join(r.src, vdItem), dstItem); err != nil {
		t.Fatal(err)
	}
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if res.Complete() || len(res.Removed) != 0 || !retainedContains(res, "symlink or not a directory") {
		t.Fatalf("destination symlink to the source must be refused: %+v", res)
	}
	if !exists(filepath.Join(r.src, vdItem, "e01.mkv")) {
		t.Fatal("source must remain")
	}
}

func TestPinnedDestinationThatIsTheSourceFileIsRefused(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"e01.mkv": "AAAA"})
	snap := snapshotFor(t, vdCommand(r, vdItem))
	mustMkdirAll(t, filepath.Join(r.dst, vdItem))
	if err := os.Link(filepath.Join(r.src, vdItem, "e01.mkv"), filepath.Join(r.dst, vdItem, "e01.mkv")); err != nil {
		t.Skipf("hardlink across test roots unsupported: %v", err)
	}
	// The hardlink bumped the source inode's link count and ctime, so take
	// the deletion-time inventory as the reference.
	snap = snapshotFor(t, vdCommand(r, vdItem))
	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if res.Complete() || !retainedContains(res, "destination is the source file itself") {
		t.Fatalf("a destination that is the source inode must be refused: %+v", res)
	}
}

func TestSameFilesystemRootsRefusedInProduction(t *testing.T) {
	prev := allowSameFilesystemRoots
	allowSameFilesystemRoots = false
	t.Cleanup(func() { allowSameFilesystemRoots = prev })
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	_, err := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if err == nil || !strings.Contains(err.Error(), "same filesystem") {
		t.Fatalf("same-device roots must be refused: %v", err)
	}
	if !exists(filepath.Join(r.src, vdItem, "e01.mkv")) {
		t.Fatal("source must remain")
	}
}

func TestPinnedNestedMountBoundaryRetains(t *testing.T) {
	for _, side := range []string{"destination", "source"} {
		t.Run(side, func(t *testing.T) {
			r := newVDRoots(t)
			seedSeason(t, r, 1)
			mounted := filepath.Join(r.dst, vdItem)
			if side == "source" {
				mounted = filepath.Join(r.src, vdItem)
			}
			setPinnedIdentityHook(t, func(path string, id fileIdentity) fileIdentity {
				if path == mounted || strings.HasPrefix(path, mounted+string(filepath.Separator)) {
					id.Dev ^= 0xFFFF // simulate a filesystem mounted at this folder
				}
				return id
			})
			res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
			if res.Complete() || len(res.Removed) != 0 || !retainedContains(res, "mount boundary") {
				t.Fatalf("nested mount on the %s side must retain: %+v", side, res)
			}
		})
	}
}

// ---------- Finding 1: quarantine interruption and recovery ----------

func TestQuarantineRestoreFailureReportsExactPathAndBlocksRetry(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	target := filepath.Join(r.src, vdItem, "e01.mkv")
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "before-quarantine" {
			replaceByRename(t, target, "NEWER-IMPORT")
		}
	})
	setRestoreHook(t, func(from, to string) error { return errors.New("injected restore failure") })
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if !res.Halted || len(res.Quarantined) != 1 {
		t.Fatalf("restore failure must be reported: %+v", res)
	}
	q := res.Quarantined[0]
	if filepath.Dir(q) != filepath.Join(r.src, vdItem) || !isQuarantineName(filepath.Base(q)) {
		t.Fatalf("exact quarantine path expected, got %q", q)
	}
	if data, _ := os.ReadFile(q); string(data) != "NEWER-IMPORT" {
		t.Fatalf("stranded quarantine file must be intact, got %q", data)
	}
	if !strings.Contains(res.Summary(), q) || !retainedContains(res, "could not be restored") {
		t.Fatalf("summary and retained list must name %s: %q", q, res.Summary())
	}

	// A later attempt (for example after a restart) must not touch it.
	setVerifiedDeleteHook(t, nil)
	setRestoreHook(t, nil)
	res2, err := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{NoSnapshot: true})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Complete() || len(res2.Leftovers) != 1 || res2.Leftovers[0] != q || len(res2.Removed) != 0 {
		t.Fatalf("leftover must block the retry: %+v", res2)
	}
	if data, _ := os.ReadFile(q); string(data) != "NEWER-IMPORT" {
		t.Fatal("leftover must never be deleted or overwritten automatically")
	}
	if !strings.Contains(res2.Summary(), "never removed automatically") {
		t.Fatalf("clear explanation expected: %q", res2.Summary())
	}
}

func TestQuarantineCrashLeftoverBlocksPreflightAndDeletion(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 2)
	leftover := filepath.Join(r.src, vdItem, quarantinePrefix+"0123456789abcdef-e09.mkv")
	mustWriteFile(t, leftover, "verified copy from a crashed run")

	pre, err := preflightDestination(vdCommand(r, vdItem))
	if err != nil || len(pre.Conflicts) == 0 || !strings.Contains(pre.Summary(), "abandoned quarantine file") {
		t.Fatalf("preflight must refuse before any transfer: %v %+v", err, pre)
	}
	res, err := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{NoSnapshot: true})
	if err != nil || res.Complete() || len(res.Removed) != 0 || len(res.Leftovers) != 1 {
		t.Fatalf("deletion must fail closed: %v %+v", err, res)
	}
	if data, _ := os.ReadFile(leftover); string(data) != "verified copy from a crashed run" {
		t.Fatal("leftover must be untouched")
	}
}

func TestQuarantineLeftoverBesideSingleFileItemIsRelevantOnlyForThatName(t *testing.T) {
	r := newVDRoots(t)
	showDir := "data/media/tv/Show"
	writeMirroredFile(t, r.src, r.dst, filepath.Join(showDir, "ep1.mkv"), "one")
	writeMirroredFile(t, r.src, r.dst, filepath.Join(showDir, "ep2.mkv"), "two")
	mustWriteFile(t, filepath.Join(r.src, showDir, quarantinePrefix+"00000000000000aa-ep1.mkv"), "left")

	res1, _ := removeWithSnapshot(t, vdCommand(r, filepath.Join(showDir, "ep1.mkv")), deletionOptions{})
	if res1.Complete() || len(res1.Leftovers) != 1 {
		t.Fatalf("leftover named for ep1 must block ep1: %+v", res1)
	}
	res2, err := removeWithSnapshot(t, vdCommand(r, filepath.Join(showDir, "ep2.mkv")), deletionOptions{})
	if err != nil || !res2.Complete() {
		t.Fatalf("an unrelated leftover must not block ep2: %v %+v", err, res2)
	}
}

func TestQuarantineInterruptedUnlinkWithUnwritableFolderStrandsAndReports(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	dir := filepath.Join(r.src, vdItem)
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "after-quarantine" {
			// Interruption after the rename: neither unlink nor restore can run.
			if err := os.Chmod(dir, 0o555); err != nil {
				t.Fatal(err)
			}
		}
	})
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if !res.Halted || len(res.Quarantined) != 1 || len(res.Removed) != 0 {
		t.Fatalf("interrupted removal must report the stranded quarantine path: %+v", res)
	}
	if !exists(res.Quarantined[0]) {
		t.Fatal("stranded quarantine file must still exist")
	}
}

func TestQuarantineHardlinkGroupRollbackRestoresEveryName(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"a.mkv": "SHARED"})
	a := filepath.Join(r.src, vdItem, "a.mkv")
	b := filepath.Join(r.src, vdItem, "b.mkv")
	if err := os.Link(a, b); err != nil {
		t.Skipf("hardlinks unsupported: %v", err)
	}
	snap := snapshotThenCopy(t, r)
	origIno := inodeOf(t, a)
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "before-quarantine" && filepath.Base(rel) == "b.mkv" {
			replaceByRename(t, b, "NEW-B!") // a is already quarantined at this point
		}
	})
	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if !res.Halted || len(res.Removed) != 0 || len(res.Quarantined) != 0 {
		t.Fatalf("group mismatch must roll back every name: %+v", res)
	}
	if inodeOf(t, a) != origIno {
		t.Fatal("a.mkv must be restored to the original inode")
	}
	if data, _ := os.ReadFile(b); string(data) != "NEW-B!" {
		t.Fatalf("b.mkv must hold the replacing file, got %q", data)
	}
	if left := quarantineFilesUnder(t, r.src); len(left) != 0 {
		t.Fatalf("no quarantine files may remain: %v", left)
	}
}

func TestQuarantineHardlinkGroupPartialRestoreFailureReportsStrandedName(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"a.mkv": "SHARED"})
	a := filepath.Join(r.src, vdItem, "a.mkv")
	b := filepath.Join(r.src, vdItem, "b.mkv")
	if err := os.Link(a, b); err != nil {
		t.Skipf("hardlinks unsupported: %v", err)
	}
	snap := snapshotThenCopy(t, r)
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "before-quarantine" && filepath.Base(rel) == "b.mkv" {
			replaceByRename(t, b, "NEW-B!")
		}
	})
	setRestoreHook(t, func(from, to string) error {
		if to == "a.mkv" {
			return errors.New("injected restore failure")
		}
		return nil
	})
	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if !res.Halted || len(res.Quarantined) != 1 || len(res.Removed) != 0 {
		t.Fatalf("one stranded member must be reported: %+v", res)
	}
	if !strings.HasSuffix(res.Quarantined[0], "-a.mkv") || !exists(res.Quarantined[0]) {
		t.Fatalf("stranded path must name a.mkv's quarantine copy: %v", res.Quarantined)
	}
	if data, _ := os.ReadFile(b); string(data) != "NEW-B!" {
		t.Fatal("b.mkv must be restored")
	}
}

// ---------- Finding 2: fsync / identity ordering ----------

func TestFsyncBoundaryModificationRetains(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"e01.mkv": "AAAA"})
	snap := snapshotThenCopy(t, r)
	dst := filepath.Join(r.dst, vdItem, "e01.mkv")
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "before-file-sync" {
			rewriteSameMetadata(t, dst, "AAAA") // after hashing, before fsync
		}
	})
	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if res.Complete() || !retainedContains(res, "destination changed while hashing or syncing") {
		t.Fatalf("a write across the fsync boundary must retain: %+v", res)
	}
	assertNothingDeleted(t, r, res, "e01.mkv")
}

func TestDestinationFolderReplacedBetweenFileAndDirectorySyncRetains(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"e01.mkv": "AAAA"})
	snap := snapshotThenCopy(t, r)
	dstItem := filepath.Join(r.dst, vdItem)
	var once sync.Once
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "before-dir-sync" {
			once.Do(func() {
				if err := os.Rename(dstItem, dstItem+".old"); err != nil {
					t.Fatal(err)
				}
				mustMkdirAll(t, dstItem)
			})
		}
	})
	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if res.Complete() || !retainedContains(res, "destination folder changed after sync") {
		t.Fatalf("folder replaced around directory sync must retain: %+v", res)
	}
	assertNothingDeleted(t, r, res, "e01.mkv")
}

// ---------- Stop during verification: races and accounting ----------

func TestConcurrentStopWritersAndHashingReaders(t *testing.T) {
	cases := map[string]func(c *Core){
		// Exactly what the generic CommandStop handler does.
		"generic stop": func(c *Core) {
			c.stopped.Store(true)
			c.requestAutoGatherDryRunStop()
			c.requestAutoGatherRealStop()
			c.StopAutoGatherControlled()
		},
		// A Stop for the active real session that owns the operation.
		"owned real session stop": func(c *Core) {
			c.requestAutoGatherRealStop()
		},
	}
	for name, stop := range cases {
		t.Run(name, func(t *testing.T) {
			setHashChunkSize(t, 16)
			r := newVDRoots(t)
			seedFreshSource(t, r, map[string]string{"big.mkv": strings.Repeat("z", 64*1024)})
			snap := snapshotThenCopy(t, r)
			c := newCoreForRealTest()
			c.autoGatherRealState = &domain.AutoGatherRealState{Phase: domain.AutoGatherRealPhaseExecuting}
			c.autoGatherRealExec = true
			start := make(chan struct{})
			var startOnce sync.Once
			setContentHashHook(t, func(side, path string, chunk int) error {
				if chunk == 2 {
					startOnce.Do(func() { close(start) })
				}
				return nil
			})
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < 50; i++ {
					stop(c)
				}
			}()
			res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap, Cancel: c.verificationStopRequested})
			wg.Wait()
			if !res.Cancelled || len(res.Removed) != 0 {
				t.Fatalf("concurrent Stop must cancel verification: %+v", res)
			}
		})
	}
}

func TestStopBetweenDirectorySyncsIsReportedAsStop(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk3", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1"})
	seedSource(t, h.roots["disk3"], showB, map[string]string{"e01.mkv": "b1"})
	var once sync.Once
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "before-dir-sync" {
			once.Do(func() { h.c.stopped.Store(true) })
		}
	})
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA}, [2]string{"disk3", showB})
	h.run(t, op, "Move")
	cmd := op.Commands[0]
	if cmd.Status != common.CmdStopped || !strings.Contains(cmd.Reason, "stopped by the user during verification") {
		t.Fatalf("Stop during directory sync must end Stopped, not Flagged: %d %q", cmd.Status, cmd.Reason)
	}
	if !exists(filepath.Join(h.roots["disk2"], showA, "e01.mkv")) || len(h.runs()) != 1 {
		t.Fatalf("source kept and next item not started: runs=%v", h.runs())
	}
}

func TestStopDuringVerificationKeepsTransferAccounting(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk3", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1", "e02.mkv": "a2"})
	seedSource(t, h.roots["disk3"], showB, map[string]string{"e01.mkv": "b1"})
	prev := rsyncRunHook
	rsyncRunHook = func(c *Core, op *domain.Operation, cmd *domain.Command, args []string) (uint64, error) {
		n, err := prev(c, op, cmd, args)
		c.stopped.Store(true)
		return n, err
	}
	t.Cleanup(func() { rsyncRunHook = prev })
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA}, [2]string{"disk3", showB})
	h.run(t, op, "Move")
	cmd := op.Commands[0]
	if cmd.Status != common.CmdStopped || cmd.Transferred != cmd.Size || op.BytesTransferred != cmd.Size {
		t.Fatalf("completed rsync bytes must be kept: status=%d transferred=%d size=%d opBytes=%d", cmd.Status, cmd.Transferred, cmd.Size, op.BytesTransferred)
	}
	if cmd.Removed != 0 || cmd.Retained != 1 {
		t.Fatalf("removed=%d retained=%d (whole item retained)", cmd.Removed, cmd.Retained)
	}
	if op.Commands[1].Status != common.CmdPending || op.Commands[1].Transferred != 0 {
		t.Fatalf("later item untouched: %+v", op.Commands[1])
	}
}
