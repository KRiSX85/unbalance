package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"unbalance/daemon/common"
	"unbalance/daemon/domain"
)

// Gather deletes transferred source data after EACH successfully completed rsync
// command (commandCompleted → handleItemDeletion), not after the whole operation
// finishes (operationCompleted/endOperation does not delete sources). Deletion is
// verified (verified_delete.go). All paths here are isolated temp directories.

// deletionTestRoots creates <tmp>/diskN roots; never /mnt.
func deletionTestRoots(t *testing.T, names ...string) map[string]string {
	t.Helper()
	tmp := t.TempDir()
	roots := map[string]string{}
	for _, name := range names {
		root := filepath.Join(tmp, name)
		mustMkdirAll(t, root)
		roots[name] = root
	}
	return roots
}

// writeMirroredFile writes the same content to src and dst with identical mtimes,
// as a completed rsync -a transfer would leave them.
func writeMirroredFile(t *testing.T, srcRoot, dstRoot, rel, content string) {
	t.Helper()
	for _, root := range []string{srcRoot, dstRoot} {
		path := filepath.Join(root, rel)
		mustMkdirAll(t, filepath.Dir(path))
		mustWriteFile(t, path, content)
		if err := os.Chtimes(path, fixedTestTime, fixedTestTime); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGatherHandleItemDeletionSuccessfulCommandRemovesVerifiedSource(t *testing.T) {
	roots := deletionTestRoots(t, "disk2", "disk8")
	rel := "data/media/tv/Show/ep1.mkv"
	writeMirroredFile(t, roots["disk2"], roots["disk8"], rel, "episode")
	c := newCoreForReserved(1, "Gb")
	op := &domain.Operation{DryRun: false, OpKind: common.OpGatherMove}
	cmd := &domain.Command{Status: common.CmdCompleted, Entry: rel, Src: roots["disk2"], Dst: roots["disk8"] + "/"}
	if outcome := c.handleItemDeletion(op, cmd, deletionOptions{PreTransfer: snapshotFor(t, cmd)}); outcome != deletionContinue {
		t.Fatal("unexpected halt")
	}
	if cmd.Status != common.CmdCompleted || cmd.Retained != 0 {
		t.Fatalf("status=%d retained=%d reason=%q", cmd.Status, cmd.Retained, cmd.Reason)
	}
	if _, err := os.Lstat(filepath.Join(roots["disk2"], rel)); !os.IsNotExist(err) {
		t.Fatalf("verified source should be removed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(roots["disk8"], rel)); err != nil {
		t.Fatalf("destination must remain: %v", err)
	}
}

func TestGatherHandleItemDeletionStoppedCommandSkipsRemoval(t *testing.T) {
	roots := deletionTestRoots(t, "disk2", "disk8")
	rel := "data/media/tv/Show/ep3.mkv"
	writeMirroredFile(t, roots["disk2"], roots["disk8"], rel, "episode")
	c := newCoreForReserved(1, "Gb")
	op := &domain.Operation{DryRun: false, OpKind: common.OpGatherMove}
	cmd := &domain.Command{Status: common.CmdStopped, Entry: rel, Src: roots["disk2"], Dst: roots["disk8"] + "/"}
	c.handleItemDeletion(op, cmd, deletionOptions{PreTransfer: snapshotFor(t, cmd)})
	if !strings.Contains(op.Line, "skipping:deletion") {
		t.Fatalf("stopped command must skip deletion, line=%q", op.Line)
	}
	if _, err := os.Lstat(filepath.Join(roots["disk2"], rel)); err != nil {
		t.Fatalf("source must remain: %v", err)
	}
}

func TestGatherHandleItemDeletionFlaggedCommandSkipsRemoval(t *testing.T) {
	roots := deletionTestRoots(t, "disk2", "disk8")
	rel := "data/media/tv/Show/ep2.mkv"
	writeMirroredFile(t, roots["disk2"], roots["disk8"], rel, "episode")
	c := newCoreForReserved(1, "Gb")
	op := &domain.Operation{DryRun: false, OpKind: common.OpGatherMove}
	cmd := &domain.Command{Status: common.CmdFlagged, Entry: rel, Src: roots["disk2"], Dst: roots["disk8"] + "/"}
	c.handleItemDeletion(op, cmd, deletionOptions{PreTransfer: snapshotFor(t, cmd)})
	if !strings.Contains(op.Line, "skipping:deletion") {
		t.Fatalf("flagged command must skip deletion, line=%q", op.Line)
	}
	if _, err := os.Lstat(filepath.Join(roots["disk2"], rel)); err != nil {
		t.Fatalf("source must remain: %v", err)
	}
}

func TestGatherMultiCommandStopOnlySkipsInterruptedCommandDeletion(t *testing.T) {
	roots := deletionTestRoots(t, "disk1", "disk3", "disk8")
	c := newCoreForReserved(1, "Gb")
	op := &domain.Operation{DryRun: false, OpKind: common.OpGatherMove}

	writeMirroredFile(t, roots["disk1"], roots["disk8"], "data/media/tv/Show/ep1.mkv", "one")
	writeMirroredFile(t, roots["disk3"], roots["disk8"], "data/media/tv/Show/ep2.mkv", "two")
	writeMirroredFile(t, roots["disk1"], roots["disk8"], "data/media/tv/Show/ep3.mkv", "three")

	cmd1 := &domain.Command{Status: common.CmdCompleted, Entry: "data/media/tv/Show/ep1.mkv", Src: roots["disk1"], Dst: roots["disk8"] + "/"}
	c.handleItemDeletion(op, cmd1, deletionOptions{PreTransfer: snapshotFor(t, cmd1)})
	if strings.Contains(op.Line, "skipping:deletion") || cmd1.Status != common.CmdCompleted {
		t.Fatalf("command 1 must be deleted, line=%q reason=%q", op.Line, cmd1.Reason)
	}

	cmd2 := &domain.Command{Status: common.CmdCompleted, Entry: "data/media/tv/Show/ep2.mkv", Src: roots["disk3"], Dst: roots["disk8"] + "/"}
	c.handleItemDeletion(op, cmd2, deletionOptions{PreTransfer: snapshotFor(t, cmd2)})
	if strings.Contains(op.Line, "skipping:deletion") || cmd2.Status != common.CmdCompleted {
		t.Fatalf("command 2 must be deleted, line=%q reason=%q", op.Line, cmd2.Reason)
	}

	cmd3 := &domain.Command{Status: common.CmdStopped, Entry: "data/media/tv/Show/ep3.mkv", Src: roots["disk1"], Dst: roots["disk8"] + "/"}
	c.handleItemDeletion(op, cmd3, deletionOptions{PreTransfer: snapshotFor(t, cmd3)})
	if !strings.Contains(op.Line, "skipping:deletion") {
		t.Fatalf("command 3 stopped must skip deletion, line=%q", op.Line)
	}
	if _, err := os.Lstat(filepath.Join(roots["disk1"], "data/media/tv/Show/ep3.mkv")); err != nil {
		t.Fatalf("stopped command's source must remain: %v", err)
	}
}
