package core

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"unbalance/daemon/common"
	"unbalance/daemon/domain"
)

// Regression tests for content verification before source deletion
// (freshly copied files are hashed, fsync, cancellation, destination
// identity). Isolated temp directories only.

func setContentHashHook(t *testing.T, hook func(side, path string, chunk int) error) {
	t.Helper()
	prev := contentHashHook
	contentHashHook = hook
	t.Cleanup(func() { contentHashHook = prev })
}

func setDestinationSyncHook(t *testing.T, hook func(path string) error) {
	t.Helper()
	prev := destinationSyncHook
	destinationSyncHook = hook
	t.Cleanup(func() { destinationSyncHook = prev })
}

func setHashChunkSize(t *testing.T, size int) {
	t.Helper()
	prev := hashChunkSize
	hashChunkSize = size
	t.Cleanup(func() { hashChunkSize = prev })
}

// seedFreshSource creates source files only (destination absent), so the
// preflight records no pre-existing destination counterpart.
func seedFreshSource(t *testing.T, r vdRoots, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(r.src, vdItem, name)
		mustMkdirAll(t, filepath.Dir(path))
		mustWriteFile(t, path, content)
		touchFixed(t, path)
	}
}

// copyFresh mimics rsync creating the destination after the snapshot.
func copyFresh(t *testing.T, r vdRoots) {
	t.Helper()
	if err := simulateRsync(r.src, vdItem, r.dst, false); err != nil {
		t.Fatal(err)
	}
}

// rewriteSameMetadata replaces path's bytes with content of identical length
// and restores the fixed mtime, so size and mtime both still match.
func rewriteSameMetadata(t *testing.T, path, content string) {
	t.Helper()
	mustWriteFile(t, path, content)
	touchFixed(t, path)
}

func snapshotThenCopy(t *testing.T, r vdRoots) map[string]fileIdentity {
	t.Helper()
	snap := snapshotFor(t, vdCommand(r, vdItem))
	copyFresh(t, r)
	return snap
}

func assertNothingDeleted(t *testing.T, r vdRoots, res deletionResult, names ...string) {
	t.Helper()
	if len(res.Removed) != 0 {
		t.Fatalf("nothing may be deleted, removed: %v", res.Removed)
	}
	for _, name := range names {
		if !exists(filepath.Join(r.src, vdItem, name)) {
			t.Fatalf("source %s must be retained", name)
		}
	}
}

// ---------- the release blocker: fresh copy, wrong bytes, same metadata ----------

func TestContentVerifyFreshCopyCorruptedWithSameMetadataRetains(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"e01.mkv": "GOOD-CONTENT", "e02.mkv": "second-file!"})
	snap := snapshotThenCopy(t, r)
	rewriteSameMetadata(t, filepath.Join(r.dst, vdItem, "e01.mkv"), "BAD!-CONTENT")

	res, err := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if err != nil {
		t.Fatal(err)
	}
	if res.Complete() || !retainedContains(res, "content differs") {
		t.Fatalf("corrupted fresh copy must be retained: %+v", res)
	}
	assertNothingDeleted(t, r, res, "e01.mkv", "e02.mkv")
}

func TestContentVerifyEveryFreshFileHashedOnBothSides(t *testing.T) {
	r := newVDRoots(t)
	files := map[string]string{"e01.mkv": "one", "e02.mkv": "two", "sub/e03.mkv": "three"}
	seedFreshSource(t, r, files)
	snap := snapshotThenCopy(t, r)

	var mu sync.Mutex
	seen := map[string]int{}
	setContentHashHook(t, func(side, path string, chunk int) error {
		if chunk == 0 {
			mu.Lock()
			seen[side+":"+filepath.Base(path)]++
			mu.Unlock()
		}
		return nil
	})
	res, err := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if err != nil || !res.Complete() {
		t.Fatalf("identical fresh copy must be deleted: %v %+v", err, res)
	}
	for name := range files {
		for _, side := range []string{"source", "destination"} {
			if seen[side+":"+filepath.Base(name)] != 1 {
				t.Fatalf("%s %s hashed %d times, want 1 (seen %v)", side, name, seen[side+":"+filepath.Base(name)], seen)
			}
		}
	}
}

func TestManualMoveFreshCopyCorruptedAfterRsyncIsRetained(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "GOOD", "e02.mkv": "also"})
	prev := rsyncRunHook
	rsyncRunHook = func(c *Core, op *domain.Operation, cmd *domain.Command, args []string) (uint64, error) {
		n, err := prev(c, op, cmd, args)
		// rsync exited 0, but the destination bytes are wrong.
		dst := filepath.Join(h.roots["disk8"], showA, "e01.mkv")
		mustWriteFile(t, dst, "EVIL")
		touchFixed(t, dst)
		return n, err
	}
	t.Cleanup(func() { rsyncRunHook = prev })

	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA})
	h.run(t, op, "Move")
	cmd := op.Commands[0]
	if cmd.Status != common.CmdFlagged || !strings.Contains(cmd.Reason, "content differs") || cmd.Removed != 0 {
		t.Fatalf("status=%d removed=%d reason=%q", cmd.Status, cmd.Removed, cmd.Reason)
	}
	for _, name := range []string{"e01.mkv", "e02.mkv"} {
		if !exists(filepath.Join(h.roots["disk2"], showA, name)) {
			t.Fatalf("source %s must be retained", name)
		}
	}
}

// ---------- concurrent destination changes ----------

func TestContentVerifyDestinationChangedWhileHashingRetains(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"e01.mkv": "AAAA"})
	snap := snapshotThenCopy(t, r)
	dst := filepath.Join(r.dst, vdItem, "e01.mkv")
	var once sync.Once
	setContentHashHook(t, func(side, path string, chunk int) error {
		if side == "destination" {
			// Same bytes, same size, same mtime: only ctime reveals the write.
			once.Do(func() { rewriteSameMetadata(t, dst, "AAAA") })
		}
		return nil
	})
	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if res.Complete() || !retainedContains(res, "destination changed while hashing") {
		t.Fatalf("destination write during hashing must retain: %+v", res)
	}
	assertNothingDeleted(t, r, res, "e01.mkv")
}

func TestContentVerifyDestinationRewrittenAfterVerifyRetains(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"e01.mkv": "AAAA", "e02.mkv": "BBBB"})
	snap := snapshotThenCopy(t, r)
	dst := filepath.Join(r.dst, vdItem, "e02.mkv")
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "after-verify" {
			rewriteSameMetadata(t, dst, "XXXX")
		}
	})
	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if res.Complete() || !retainedContains(res, "destination changed before deletion") {
		t.Fatalf("post-verification destination rewrite must retain: %+v", res)
	}
	assertNothingDeleted(t, r, res, "e01.mkv", "e02.mkv")
}

func TestContentVerifyDestinationReplacedBeforeUnlinkHalts(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"e01.mkv": "AAAA", "e02.mkv": "BBBB"})
	snap := snapshotThenCopy(t, r)
	var replaced bool
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "before-unlink" && filepath.Base(rel) == "e02.mkv" && !replaced {
			replaced = true
			dst := filepath.Join(r.dst, rel)
			tmp := dst + ".tmp"
			mustWriteFile(t, tmp, "BBBB") // identical bytes and mtime, new inode
			touchFixed(t, tmp)
			if err := os.Rename(tmp, dst); err != nil {
				t.Fatal(err)
			}
		}
	})
	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if !res.Halted || !strings.Contains(res.HaltReason, "destination of") {
		t.Fatalf("destination replaced before unlink must halt: %+v", res)
	}
	if exists(filepath.Join(r.src, vdItem, "e01.mkv")) || !exists(filepath.Join(r.src, vdItem, "e02.mkv")) {
		t.Fatal("e01 (verified) is removed, e02 (destination replaced) is retained")
	}
	if len(res.Removed) != 1 || !strings.Contains(res.Summary(), "partial deletion: removed 1 of") {
		t.Fatalf("partial deletion must be reported honestly: %q", res.Summary())
	}
}

// ---------- hardlinks ----------

func TestContentVerifyHardlinkedSourceHashedOncePerInode(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"a.mkv": "SHARED"})
	if err := os.Link(filepath.Join(r.src, vdItem, "a.mkv"), filepath.Join(r.src, vdItem, "b.mkv")); err != nil {
		t.Skipf("hardlinks unsupported: %v", err)
	}
	snap := snapshotThenCopy(t, r) // rsync without -H: two separate destination files

	var srcHashes, dstHashes int32
	setContentHashHook(t, func(side, path string, chunk int) error {
		if chunk == 0 {
			if side == "source" {
				atomic.AddInt32(&srcHashes, 1)
			} else {
				atomic.AddInt32(&dstHashes, 1)
			}
		}
		return nil
	})
	res, err := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if err != nil || !res.Complete() || res.Hardlinked != 2 {
		t.Fatalf("hardlinked item must be deleted: %v %+v", err, res)
	}
	if srcHashes != 1 || dstHashes != 2 {
		t.Fatalf("source inode hashed %d times (want 1), destinations %d (want 2)", srcHashes, dstHashes)
	}
}

func TestContentVerifyHardlinkWithOneCorruptDestinationRetainsAll(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"a.mkv": "SHARED"})
	if err := os.Link(filepath.Join(r.src, vdItem, "a.mkv"), filepath.Join(r.src, vdItem, "b.mkv")); err != nil {
		t.Skipf("hardlinks unsupported: %v", err)
	}
	snap := snapshotThenCopy(t, r)
	rewriteSameMetadata(t, filepath.Join(r.dst, vdItem, "b.mkv"), "WRONG!")

	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if res.Complete() || !retainedContains(res, "content differs") {
		t.Fatalf("one bad hardlink destination must retain the item: %+v", res)
	}
	assertNothingDeleted(t, r, res, "a.mkv", "b.mkv")
}

// ---------- synchronization failures ----------

func TestContentVerifyFileSyncFailureRetains(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"e01.mkv": "AAAA", "e02.mkv": "BBBB"})
	snap := snapshotThenCopy(t, r)
	setDestinationSyncHook(t, func(path string) error {
		if filepath.Base(path) == "e02.mkv" {
			return errors.New("EIO")
		}
		return nil
	})
	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if res.Complete() || !retainedContains(res, "unable to sync destination to disk") {
		t.Fatalf("file fsync failure must retain: %+v", res)
	}
	assertNothingDeleted(t, r, res, "e01.mkv", "e02.mkv")
}

func TestContentVerifyDirectorySyncFailureRetains(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"e01.mkv": "AAAA"})
	snap := snapshotThenCopy(t, r)
	setDestinationSyncHook(t, func(path string) error {
		if filepath.Base(path) == "Show" {
			return errors.New("EIO")
		}
		return nil
	})
	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if res.Complete() || !retainedContains(res, "unable to sync destination directory") {
		t.Fatalf("directory fsync failure must retain: %+v", res)
	}
	assertNothingDeleted(t, r, res, "e01.mkv")
}

func TestContentVerifySyncsFilesAndDestinationDirectories(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"e01.mkv": "AAAA", "extras/x.mkv": "XX"})
	snap := snapshotThenCopy(t, r)
	var mu sync.Mutex
	synced := map[string]bool{}
	setDestinationSyncHook(t, func(path string) error {
		mu.Lock()
		synced[path] = true
		mu.Unlock()
		return nil
	})
	res, err := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if err != nil || !res.Complete() {
		t.Fatalf("%v %+v", err, res)
	}
	want := []string{
		filepath.Join(r.dst, vdItem, "e01.mkv"),
		filepath.Join(r.dst, vdItem, "extras", "x.mkv"),
		filepath.Join(r.dst, vdItem, "extras"),
		filepath.Join(r.dst, vdItem),
		filepath.Join(r.dst, "data/media/tv/Show"),
		filepath.Join(r.dst, "data"),
		filepath.Clean(r.dst),
	}
	for _, path := range want {
		if !synced[path] {
			t.Fatalf("%s was not fsynced (synced: %v)", path, synced)
		}
	}
}

// ---------- cancellation ----------

func TestContentVerifyCancelBetweenFilesRetainsWholeItem(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"e01.mkv": "AAAA", "e02.mkv": "BBBB", "e03.mkv": "CCCC"})
	snap := snapshotThenCopy(t, r)
	var stop atomic.Bool
	var hashed int32
	setContentHashHook(t, func(side, path string, chunk int) error {
		if side == "destination" && chunk == 0 && atomic.AddInt32(&hashed, 1) == 1 {
			stop.Store(true) // Stop arrives while the first file is being verified
		}
		return nil
	})
	res, err := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap, Cancel: stop.Load})
	if err != nil || !res.Cancelled || res.Complete() {
		t.Fatalf("Stop must cancel verification: %v %+v", err, res)
	}
	if !strings.Contains(res.Summary(), "stopped by the user") {
		t.Fatalf("summary: %q", res.Summary())
	}
	assertNothingDeleted(t, r, res, "e01.mkv", "e02.mkv", "e03.mkv")
	if hashed > 1 {
		t.Fatalf("no further files may be hashed after Stop, hashed %d", hashed)
	}
}

func TestContentVerifyCancelInsideLargeFileStopsPromptly(t *testing.T) {
	setHashChunkSize(t, 4)
	r := newVDRoots(t)
	big := strings.Repeat("0123456789abcdef", 64) // 1 KiB = 256 chunks of 4 bytes
	seedFreshSource(t, r, map[string]string{"big.mkv": big})
	snap := snapshotThenCopy(t, r)
	var stop atomic.Bool
	var chunks int32
	setContentHashHook(t, func(side, path string, chunk int) error {
		atomic.AddInt32(&chunks, 1)
		if chunk == 3 {
			stop.Store(true)
		}
		return nil
	})
	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap, Cancel: stop.Load})
	if !res.Cancelled {
		t.Fatalf("Stop inside a large file must cancel: %+v", res)
	}
	if n := atomic.LoadInt32(&chunks); n > 20 {
		t.Fatalf("hashing continued for %d chunks after Stop; must stop within the file", n)
	}
	assertNothingDeleted(t, r, res, "big.mkv")
}

func TestContentVerifyCancelAfterVerificationBeforeDeletionRetains(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"e01.mkv": "AAAA"})
	snap := snapshotThenCopy(t, r)
	var stop atomic.Bool
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "after-verify" {
			stop.Store(true)
		}
	})
	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap, Cancel: stop.Load})
	if !res.Cancelled {
		t.Fatalf("Stop before the first unlink must retain the item: %+v", res)
	}
	assertNothingDeleted(t, r, res, "e01.mkv")
}

func TestManualMoveStopDuringVerificationRetainsItemAndEndsOperation(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk3", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1"})
	seedSource(t, h.roots["disk3"], showB, map[string]string{"e01.mkv": "b1"})
	prev := rsyncRunHook
	rsyncRunHook = func(c *Core, op *domain.Operation, cmd *domain.Command, args []string) (uint64, error) {
		n, err := prev(c, op, cmd, args)
		c.stopped.Store(true) // Stop pressed just as rsync finished
		return n, err
	}
	t.Cleanup(func() { rsyncRunHook = prev })

	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA}, [2]string{"disk3", showB})
	h.run(t, op, "Move")
	cmd := op.Commands[0]
	if cmd.Status != common.CmdStopped || !strings.Contains(cmd.Reason, "stopped by the user during verification") || cmd.Removed != 0 {
		t.Fatalf("status=%d removed=%d reason=%q", cmd.Status, cmd.Removed, cmd.Reason)
	}
	if !exists(filepath.Join(h.roots["disk2"], showA, "e01.mkv")) {
		t.Fatal("source must be retained after Stop during verification")
	}
	if runs := h.runs(); len(runs) != 1 {
		t.Fatalf("operation must end after Stop; rsync runs: %v", runs)
	}
	if !exists(filepath.Join(h.roots["disk3"], showB, "e01.mkv")) {
		t.Fatal("later items must not be touched")
	}
}

// ---------- retention on verification failure ----------

func TestContentVerifyReadErrorRetains(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"e01.mkv": "AAAA", "e02.mkv": "BBBB"})
	snap := snapshotThenCopy(t, r)
	setContentHashHook(t, func(side, path string, chunk int) error {
		if side == "destination" && filepath.Base(path) == "e02.mkv" {
			return fmt.Errorf("input/output error")
		}
		return nil
	})
	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if res.Complete() || !retainedContains(res, "unable to hash destination") {
		t.Fatalf("destination read error must retain: %+v", res)
	}
	assertNothingDeleted(t, r, res, "e01.mkv", "e02.mkv")
}

func TestContentVerifyDestinationReadErrorAbortsSourceRead(t *testing.T) {
	setHashChunkSize(t, 4)
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"big.mkv": strings.Repeat("x", 4096)}) // 1024 chunks
	snap := snapshotThenCopy(t, r)
	var srcChunks int32
	dstFailed := make(chan struct{})
	setContentHashHook(t, func(side, path string, chunk int) error {
		if side == "destination" {
			defer close(dstFailed)
			return fmt.Errorf("input/output error")
		}
		if chunk == 1 {
			<-dstFailed // make the ordering deterministic: destination fails first
		}
		atomic.AddInt32(&srcChunks, 1)
		return nil
	})
	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if res.Complete() || !retainedContains(res, "unable to hash destination: input/output error") {
		t.Fatalf("the failing side must be reported: %+v", res)
	}
	if n := atomic.LoadInt32(&srcChunks); n > 3 {
		t.Fatalf("source hashing continued for %d chunks after the destination failed", n)
	}
	assertNothingDeleted(t, r, res, "big.mkv")
}

func TestContentVerifySkipsFurtherHashingOnceItemIsRetained(t *testing.T) {
	r := newVDRoots(t)
	seedFreshSource(t, r, map[string]string{"a.mkv": "AAAA", "b.mkv": "BBBB", "c.mkv": "CCCC"})
	snap := snapshotThenCopy(t, r)
	rewriteSameMetadata(t, filepath.Join(r.dst, vdItem, "a.mkv"), "ZZZZ")
	var hashed int32
	setContentHashHook(t, func(side, path string, chunk int) error {
		if side == "destination" && chunk == 0 {
			atomic.AddInt32(&hashed, 1)
		}
		return nil
	})
	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if res.Complete() || !retainedContains(res, "content differs") {
		t.Fatalf("%+v", res)
	}
	if hashed != 1 {
		t.Fatalf("after the first failure no more content hashing I/O is spent; hashed %d", hashed)
	}
	assertNothingDeleted(t, r, res, "a.mkv", "b.mkv", "c.mkv")
}
