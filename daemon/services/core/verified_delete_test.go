package core

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"unbalance/daemon/domain"
)

// All tests in this file use isolated temp directories only.

var fixedTestTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

type vdRoots struct {
	src, dst string
}

func newVDRoots(t *testing.T) vdRoots {
	t.Helper()
	tmp := t.TempDir()
	r := vdRoots{src: filepath.Join(tmp, "disk2"), dst: filepath.Join(tmp, "disk8")}
	mustMkdirAll(t, r.src)
	mustMkdirAll(t, r.dst)
	return r
}

const vdItem = "data/media/tv/Show/Season 1"

func vdCommand(r vdRoots, entry string) *domain.Command {
	return &domain.Command{Src: r.src, Dst: r.dst + "/", Entry: entry}
}

func setVerifiedDeleteHook(t *testing.T, hook func(stage, rel string)) {
	t.Helper()
	prev := verifiedDeleteHook
	verifiedDeleteHook = hook
	t.Cleanup(func() { verifiedDeleteHook = prev })
}

func touchFixed(t *testing.T, path string) {
	t.Helper()
	if err := os.Chtimes(path, fixedTestTime, fixedTestTime); err != nil {
		t.Fatal(err)
	}
}

// seedSeason creates n mirrored episode files plus an empty "extras" folder.
func seedSeason(t *testing.T, r vdRoots, n int) {
	t.Helper()
	for i := 1; i <= n; i++ {
		writeMirroredFile(t, r.src, r.dst, filepath.Join(vdItem, fmt.Sprintf("e%02d.mkv", i)), fmt.Sprintf("episode-%02d", i))
	}
	mustMkdirAll(t, filepath.Join(r.src, vdItem, "extras"))
	mustMkdirAll(t, filepath.Join(r.dst, vdItem, "extras"))
}

// removeWithSnapshot mirrors the production sequence: the preflight captures
// the source identity, then verified deletion runs with that snapshot.
func removeWithSnapshot(t *testing.T, command *domain.Command, opts deletionOptions) (deletionResult, error) {
	t.Helper()
	opts.PreTransfer = snapshotFor(t, command)
	return verifiedRemoveSource(command, opts)
}

func snapshotFor(t *testing.T, command *domain.Command) map[string]fileIdentity {
	t.Helper()
	pre, _ := preflightDestination(command)
	if pre.Source == nil {
		return map[string]fileIdentity{}
	}
	return pre.Source
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func retainedContains(res deletionResult, substr string) bool {
	for _, e := range res.Retained {
		if strings.Contains(e.Path, substr) || strings.Contains(e.Reason, substr) {
			return true
		}
	}
	return false
}

// ---------- baseline ----------

func TestVerifiedDeleteIdenticalTreeRemovesAll(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 3)
	if err := os.Symlink("e01.mkv", filepath.Join(r.src, vdItem, "latest")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("e01.mkv", filepath.Join(r.dst, vdItem, "latest")); err != nil {
		t.Fatal(err)
	}
	res, err := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{PruneParents: true})
	if err != nil || !res.Complete() {
		t.Fatalf("err=%v res=%+v", err, res)
	}
	if exists(filepath.Join(r.src, vdItem)) {
		t.Fatal("source item must be removed")
	}
	// Existing prune semantics: empty parents are removed up to, but not
	// including, the top-level share folder.
	if !exists(filepath.Join(r.src, "data")) {
		t.Fatal("top-level share folder must remain")
	}
	if exists(filepath.Join(r.src, "data/media/tv/Show")) {
		t.Fatal("empty show folder should be pruned")
	}
	for i := 1; i <= 3; i++ {
		if !exists(filepath.Join(r.dst, vdItem, fmt.Sprintf("e%02d.mkv", i))) {
			t.Fatal("destination must be untouched")
		}
	}
}

func TestVerifiedDeleteSingleFileItem(t *testing.T) {
	r := newVDRoots(t)
	entry := "data/media/tv/Show/poster.jpg"
	writeMirroredFile(t, r.src, r.dst, entry, "img")
	res, err := removeWithSnapshot(t, vdCommand(r, entry), deletionOptions{})
	if err != nil || !res.Complete() || exists(filepath.Join(r.src, entry)) {
		t.Fatalf("err=%v res=%+v", err, res)
	}
}

// ---------- files added / modified ----------

func TestVerifiedDeleteFileAddedBeforeInventoryRetainsWholeItem(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 3)
	mustWriteFile(t, filepath.Join(r.src, vdItem, "e04.mkv"), "new episode, never transferred")
	res, err := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Complete() || len(res.Removed) != 0 || !retainedContains(res, "missing at destination") {
		t.Fatalf("whole item must be retained: %+v", res)
	}
	for i := 1; i <= 4; i++ {
		if !exists(filepath.Join(r.src, vdItem, fmt.Sprintf("e%02d.mkv", i))) {
			t.Fatalf("e%02d must remain on source", i)
		}
	}
}

func TestVerifiedDeleteFileAddedAfterInventoryRetainsEverything(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 3)
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "after-manifest" {
			mustWriteFile(t, filepath.Join(r.src, vdItem, "late.srt"), "subtitle")
		}
	})
	res, err := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Complete() || len(res.Removed) != 0 {
		t.Fatalf("a change after inventory must stop deletion before it starts: %+v", res)
	}
	if !exists(filepath.Join(r.src, vdItem, "late.srt")) || !exists(filepath.Join(r.src, vdItem, "e01.mkv")) {
		t.Fatal("new and existing files must remain")
	}
}

func TestVerifiedDeleteFileAddedDuringDeletionIsRetainedAndReported(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 3)
	var once sync.Once
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "before-unlink" {
			once.Do(func() { mustWriteFile(t, filepath.Join(r.src, vdItem, "extras", "late.nfo"), "new") })
		}
	})
	res, err := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{PruneParents: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Complete() {
		t.Fatalf("must not report complete: %+v", res)
	}
	if !retainedContains(res, "appeared after inventory") {
		t.Fatalf("late file must be reported: %+v", res.Retained)
	}
	if !exists(filepath.Join(r.src, vdItem, "extras", "late.nfo")) {
		t.Fatal("late file must never be deleted")
	}
	if exists(filepath.Join(r.src, vdItem, "e01.mkv")) {
		t.Fatal("verified files may be removed")
	}
	if !exists(filepath.Join(r.src, "data/media/tv/Show")) {
		t.Fatal("parents must not be pruned when the item was not fully removed")
	}
}

func TestVerifiedDeleteModifiedBeforeVerifyRetains(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 2)
	path := filepath.Join(r.src, vdItem, "e01.mkv")
	mustWriteFile(t, path, "episode-01 plus more data") // size and mtime differ from destination
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if res.Complete() || len(res.Removed) != 0 {
		t.Fatalf("modified file must retain the item: %+v", res)
	}
}

func TestVerifiedDeleteSizeOnlyMatchRetains(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	dst := filepath.Join(r.dst, vdItem, "e01.mkv")
	later := fixedTestTime.Add(time.Hour)
	if err := os.Chtimes(dst, later, later); err != nil {
		t.Fatal(err)
	}
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if res.Complete() || !retainedContains(res, "modification time differs") {
		t.Fatalf("same size, different mtime must retain: %+v", res)
	}
}

func TestVerifiedDeletePartialDestinationRetains(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 2)
	// rsync --partial leaves a truncated file with the transfer-time mtime.
	mustWriteFile(t, filepath.Join(r.dst, vdItem, "e02.mkv"), "epi")
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if res.Complete() || len(res.Removed) != 0 || !retainedContains(res, "size differs") {
		t.Fatalf("partial destination must retain: %+v", res)
	}
}

func TestVerifiedDeleteExcludedFileRetains(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 2)
	// Simulates --exclude/--max-size: present on source, never transferred.
	if err := os.Remove(filepath.Join(r.dst, vdItem, "e02.mkv")); err != nil {
		t.Fatal(err)
	}
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if res.Complete() || len(res.Removed) != 0 || !exists(filepath.Join(r.src, vdItem, "e02.mkv")) {
		t.Fatalf("excluded file must retain the item: %+v", res)
	}
}

// ---------- partial deletion (clarification A) ----------

func TestVerifiedDeleteHaltsOnChangeAndReportsPartialDeletion(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 6)
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "before-unlink" && strings.HasSuffix(rel, "e03.mkv") {
			// Same size, mtime restored: only ctime reveals the rewrite.
			path := filepath.Join(r.src, vdItem, "e03.mkv")
			mustWriteFile(t, path, "EPISODE-03")
			touchFixed(t, path)
		}
	})
	res, err := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{PruneParents: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Halted || res.Complete() {
		t.Fatalf("expected a halt: %+v", res)
	}
	if len(res.Removed) != 2 {
		t.Fatalf("exactly e01 and e02 should have been removed before the halt, got %v", res.Removed)
	}
	for i := 1; i <= 6; i++ {
		if !exists(filepath.Join(r.dst, vdItem, fmt.Sprintf("e%02d.mkv", i))) {
			t.Fatal("every destination file must still exist")
		}
	}
	for i := 3; i <= 6; i++ {
		if !exists(filepath.Join(r.src, vdItem, fmt.Sprintf("e%02d.mkv", i))) {
			t.Fatalf("e%02d must be kept after the halt", i)
		}
	}
	summary := res.Summary()
	if !strings.Contains(summary, "partial deletion: removed 2 of") || !strings.Contains(summary, "e03.mkv") {
		t.Fatalf("summary=%q", summary)
	}
	if exists(filepath.Join(r.src, vdItem)) == false {
		t.Fatal("item folder must remain")
	}
}

func TestVerifiedDeleteReplacedFileHalts(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 2)
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "before-unlink" && strings.HasSuffix(rel, "e01.mkv") {
			path := filepath.Join(r.src, vdItem, "e01.mkv")
			tmp := path + ".new"
			mustWriteFile(t, tmp, "episode-01")
			touchFixed(t, tmp)
			if err := os.Rename(tmp, path); err != nil { // new inode, same name/size/mtime
				t.Fatal(err)
			}
		}
	})
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if !res.Halted || len(res.Removed) != 0 || !exists(filepath.Join(r.src, vdItem, "e01.mkv")) {
		t.Fatalf("replaced file must halt and be kept: %+v", res)
	}
}

func TestVerifiedDeleteRevalidationCatchesDestinationChange(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 2)
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "after-verify" {
			_ = os.Remove(filepath.Join(r.dst, vdItem, "e02.mkv"))
		}
	})
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if res.Complete() || len(res.Removed) != 0 {
		t.Fatalf("destination change between verify and delete must retain all: %+v", res)
	}
}

func TestVerifiedDeleteConcurrentWriterNeverLosesFiles(t *testing.T) {
	for iter := 0; iter < 10; iter++ {
		r := newVDRoots(t)
		seedSeason(t, r, 20)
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
				dir := filepath.Join(r.src, vdItem)
				if n%2 == 1 {
					dir = filepath.Join(dir, "extras")
				}
				path := filepath.Join(dir, fmt.Sprintf("writer-%03d.tmp", n))
				if err := os.WriteFile(path, []byte("data"), 0o644); err == nil {
					mu.Lock()
					created = append(created, path)
					mu.Unlock()
				}
				time.Sleep(50 * time.Microsecond)
			}
		}()
		_, _ = removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
		close(stop)
		wg.Wait()
		mu.Lock()
		for _, path := range created {
			if !exists(path) {
				t.Fatalf("iteration %d: concurrently written file was deleted: %s", iter, path)
			}
		}
		mu.Unlock()
	}
}

// ---------- duplicates and hashing ----------

func TestVerifiedDeletePreExistingDuplicateHashed(t *testing.T) {
	r := newVDRoots(t)
	rel := filepath.Join(vdItem, "e01.mkv")
	writeMirroredFile(t, r.src, r.dst, rel, "AAAA")
	// Same size and mtime at the destination, different content.
	mustWriteFile(t, filepath.Join(r.dst, rel), "BBBB")
	touchFixed(t, filepath.Join(r.dst, rel))
	hash := map[string]struct{}{rel: {}}

	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{HashRel: hash})
	if res.Complete() || !retainedContains(res, "content differs") || !exists(filepath.Join(r.src, rel)) {
		t.Fatalf("differing duplicate must be retained: %+v", res)
	}

	// Without hashing the metadata check alone would have accepted it.
	r2 := newVDRoots(t)
	writeMirroredFile(t, r2.src, r2.dst, rel, "AAAA")
	res2, _ := removeWithSnapshot(t, vdCommand(r2, vdItem), deletionOptions{HashRel: map[string]struct{}{rel: {}}})
	if !res2.Complete() {
		t.Fatalf("identical duplicate must be deleted: %+v", res2)
	}
}

func TestVerifiedDeleteHashAllForRemoveSource(t *testing.T) {
	r := newVDRoots(t)
	rel := filepath.Join(vdItem, "e01.mkv")
	writeMirroredFile(t, r.src, r.dst, rel, "AAAA")
	mustWriteFile(t, filepath.Join(r.dst, rel), "BBBB")
	touchFixed(t, filepath.Join(r.dst, rel))
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{HashAll: true})
	if res.Complete() || !retainedContains(res, "content differs") {
		t.Fatalf("HashAll must catch same-metadata differences: %+v", res)
	}
}

func TestVerifiedDeleteHashErrorRetains(t *testing.T) {
	r := newVDRoots(t)
	rel := filepath.Join(vdItem, "e01.mkv")
	writeMirroredFile(t, r.src, r.dst, rel, "AAAA")
	prev := sha256FileHook
	sha256FileHook = func(path string) (string, error) { return "", errors.New("I/O error") }
	t.Cleanup(func() { sha256FileHook = prev })
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{HashAll: true})
	if res.Complete() || !retainedContains(res, "unable to hash") {
		t.Fatalf("hash failure must retain: %+v", res)
	}
}

func TestVerifiedDeleteSourceChangedWhileHashingRetains(t *testing.T) {
	r := newVDRoots(t)
	rel := filepath.Join(vdItem, "e01.mkv")
	writeMirroredFile(t, r.src, r.dst, rel, "AAAA")
	prev := sha256FileHook
	var calls int32
	sha256FileHook = func(path string) (string, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			mustWriteFile(t, filepath.Join(r.src, rel), "AAAA") // rewrite during hashing
			touchFixed(t, filepath.Join(r.src, rel))
		}
		return "same", nil
	}
	t.Cleanup(func() { sha256FileHook = prev })
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{HashAll: true})
	if res.Complete() || !retainedContains(res, "changed while hashing") {
		t.Fatalf("change during hashing must retain: %+v", res)
	}
}

// ---------- symlinks, hardlinks, specials, empty dirs ----------

func TestVerifiedDeleteSymlinksComparedNotFollowed(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	outside := filepath.Join(filepath.Dir(r.src), "outside")
	mustMkdirAll(t, outside)
	mustWriteFile(t, filepath.Join(outside, "keep.txt"), "outside data")
	for _, root := range []string{r.src, r.dst} {
		if err := os.Symlink(outside, filepath.Join(root, vdItem, "dirlink")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../e01.mkv", filepath.Join(root, vdItem, "extras", "rel")); err != nil {
			t.Fatal(err)
		}
	}
	res, err := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if err != nil || !res.Complete() {
		t.Fatalf("err=%v res=%+v", err, res)
	}
	if !exists(filepath.Join(outside, "keep.txt")) {
		t.Fatal("symlink targets outside the item must never be touched")
	}

	r2 := newVDRoots(t)
	seedSeason(t, r2, 1)
	os.Symlink("a", filepath.Join(r2.src, vdItem, "link"))
	os.Symlink("b", filepath.Join(r2.dst, vdItem, "link"))
	res2, _ := removeWithSnapshot(t, vdCommand(r2, vdItem), deletionOptions{})
	if res2.Complete() || !retainedContains(res2, "symlink target differs") {
		t.Fatalf("different symlink target must retain: %+v", res2)
	}
}

func TestVerifiedDeleteHardlinks(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	src := filepath.Join(r.src, vdItem, "e01.mkv")
	outsideLink := filepath.Join(r.src, "data", "torrents", "e01.mkv")
	mustMkdirAll(t, filepath.Dir(outsideLink))
	if err := os.Link(src, outsideLink); err != nil {
		t.Fatal(err)
	}
	insideLink := filepath.Join(r.src, vdItem, "e01-copy.mkv")
	if err := os.Link(src, insideLink); err != nil {
		t.Fatal(err)
	}
	writeMirroredFile(t, r.dst, r.dst, filepath.Join(vdItem, "e01-copy.mkv"), "episode-01")
	res, err := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if err != nil || !res.Complete() {
		t.Fatalf("err=%v res=%+v", err, res)
	}
	if res.Hardlinked != 2 {
		t.Fatalf("hardlinked=%d want 2", res.Hardlinked)
	}
	data, err := os.ReadFile(outsideLink)
	if err != nil || string(data) != "episode-01" {
		t.Fatalf("link outside the item must keep its data: %v %q", err, data)
	}
}

func TestVerifiedDeleteSpecialFileNeverDeleted(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	fifo := filepath.Join(r.src, vdItem, "pipe")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skipf("mkfifo unsupported: %v", err)
	}
	if err := syscall.Mkfifo(filepath.Join(r.dst, vdItem, "pipe"), 0o644); err != nil {
		t.Skipf("mkfifo unsupported: %v", err)
	}
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if res.Complete() || !retainedContains(res, "special file") || !exists(fifo) || len(res.Removed) != 0 {
		t.Fatalf("special file must retain the item: %+v", res)
	}
}

func TestVerifiedDeleteEmptyDirMissingAtDestinationRetains(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	mustMkdirAll(t, filepath.Join(r.src, vdItem, "Specials"))
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if res.Complete() || !exists(filepath.Join(r.src, vdItem, "Specials")) {
		t.Fatalf("empty dir not at destination must retain: %+v", res)
	}
}

// ---------- metadata ----------

func TestVerifiedDeletePermissionDifferenceIsWarningOnly(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	if err := os.Chmod(filepath.Join(r.dst, vdItem, "e01.mkv"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if !res.Complete() {
		t.Fatalf("permission-only difference must not retain: %+v", res)
	}
	found := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "permissions differ") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a permissions warning: %v", res.Warnings)
	}
}

func setTestXattr(t *testing.T, path, name, value string) bool {
	t.Helper()
	err := unix.Lsetxattr(path, name, []byte(value), 0)
	if err != nil {
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EPERM) {
			return false
		}
		t.Fatalf("setxattr: %v", err)
	}
	return true
}

func TestVerifiedDeleteXattrsMustMatch(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	src := filepath.Join(r.src, vdItem, "e01.mkv")
	dst := filepath.Join(r.dst, vdItem, "e01.mkv")
	if !setTestXattr(t, src, "user.unbalance.test", "one") {
		t.Skip("filesystem does not support user xattrs")
	}
	res, _ := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if res.Complete() || !retainedContains(res, "missing") {
		t.Fatalf("xattr missing at destination must retain: %+v", res)
	}
	setTestXattr(t, dst, "user.unbalance.test", "two")
	res, _ = removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if res.Complete() || !retainedContains(res, "differs") {
		t.Fatalf("xattr value difference must retain: %+v", res)
	}
	setTestXattr(t, dst, "user.unbalance.test", "one")
	setTestXattr(t, dst, "user.unbalance.extra", "dest only")
	// Setting xattrs changed ctimes, not identity of the source; extra destination xattrs are allowed.
	res, _ = removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if !res.Complete() {
		t.Fatalf("matching xattrs (plus extra at destination) must delete: %+v", res)
	}
}

func TestVerifiedDeleteUnremovableSourceHaltsAndReports(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	r := newVDRoots(t)
	seedSeason(t, r, 2)
	dir := filepath.Join(r.src, vdItem)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	res, err := removeWithSnapshot(t, vdCommand(r, vdItem), deletionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Halted || res.Complete() || !strings.Contains(res.HaltReason, "unable to remove") {
		t.Fatalf("unremovable file must halt with a reason: %+v", res)
	}
	if !exists(filepath.Join(dir, "e01.mkv")) {
		t.Fatal("file must remain")
	}
}

func TestVerifiedDeleteDestinationParentSymlinkEscapeRetains(t *testing.T) {
	r := newVDRoots(t)
	rel := filepath.Join("data/media/tv/Show", "Season 1", "e01.mkv")
	writeMirroredFile(t, r.src, r.src, rel, "x")
	outside := filepath.Join(filepath.Dir(r.src), "elsewhere")
	mustMkdirAll(t, filepath.Join(outside, "Season 1"))
	mustWriteFile(t, filepath.Join(outside, "Season 1", "e01.mkv"), "x")
	touchFixed(t, filepath.Join(outside, "Season 1", "e01.mkv"))
	mustMkdirAll(t, filepath.Join(r.dst, "data/media/tv"))
	if err := os.Symlink(outside, filepath.Join(r.dst, "data/media/tv/Show")); err != nil {
		t.Fatal(err)
	}
	res, _ := removeWithSnapshot(t, vdCommand(r, "data/media/tv/Show/Season 1"), deletionOptions{})
	if res.Complete() || !exists(filepath.Join(r.src, rel)) {
		t.Fatalf("destination reached through an escaping symlink must not count: %+v", res)
	}
}

// ---------- preflight ----------

func TestPreflightDestination(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 2)
	pre, err := preflightDestination(vdCommand(r, vdItem))
	if err != nil || len(pre.Conflicts) != 0 {
		t.Fatalf("identical files are duplicates, not conflicts: %v %+v", err, pre)
	}
	if _, ok := pre.Duplicates[filepath.Join(vdItem, "e01.mkv")]; !ok {
		t.Fatalf("expected pre-existing duplicates: %v", pre.Duplicates)
	}

	cases := map[string]func(r vdRoots){
		"differing file": func(r vdRoots) {
			mustWriteFile(t, filepath.Join(r.dst, vdItem, "e01.mkv"), "a different, newer version")
		},
		"type mismatch": func(r vdRoots) {
			os.Remove(filepath.Join(r.dst, vdItem, "e02.mkv"))
			mustMkdirAll(t, filepath.Join(r.dst, vdItem, "e02.mkv"))
		},
		"symlink target": func(r vdRoots) {
			os.Symlink("x", filepath.Join(r.src, vdItem, "l"))
			os.Symlink("y", filepath.Join(r.dst, vdItem, "l"))
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r := newVDRoots(t)
			seedSeason(t, r, 2)
			mutate(r)
			pre, err := preflightDestination(vdCommand(r, vdItem))
			if err != nil || len(pre.Conflicts) == 0 || !strings.HasPrefix(pre.Summary(), "destination conflict") {
				t.Fatalf("expected conflict: %v %+v", err, pre)
			}
		})
	}

	r3 := newVDRoots(t)
	mustMkdirAll(t, filepath.Join(r3.src, vdItem))
	mustWriteFile(t, filepath.Join(r3.src, vdItem, "new.mkv"), "x")
	pre3, err := preflightDestination(vdCommand(r3, vdItem))
	if err != nil || len(pre3.Conflicts) != 0 || len(pre3.Duplicates) != 0 {
		t.Fatalf("absent destination is not a conflict: %v %+v", err, pre3)
	}
}

func TestPlanDestinationConflictsUsesSharedPreflight(t *testing.T) {
	prev := autoGatherDestinationConflictsHook
	autoGatherDestinationConflictsHook = nil
	t.Cleanup(func() { autoGatherDestinationConflictsHook = prev })

	r := newVDRoots(t)
	seedSeason(t, r, 1)
	mustWriteFile(t, filepath.Join(r.dst, vdItem, "e01.mkv"), "newer version on target")
	plan := &domain.Plan{VDisks: map[string]*domain.VDisk{
		r.dst: {Path: r.dst, Bin: &domain.Bin{Items: []*domain.Item{{Location: r.src, Path: vdItem}}}},
	}}
	conflicts := planDestinationConflicts(plan, r.dst)
	if len(conflicts) != 1 || !strings.Contains(conflicts[0], "e01.mkv") {
		t.Fatalf("conflicts=%v", conflicts)
	}
}

// ---------- review fixes: pre-transfer snapshot and hardlink groups ----------

func TestVerifiedDeleteRefusesWithoutPreTransferSnapshot(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	_, err := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{})
	if err == nil || !strings.Contains(err.Error(), "no pre-transfer source snapshot") {
		t.Fatalf("expected fail-closed refusal, got %v", err)
	}
	if !exists(filepath.Join(r.src, vdItem, "e01.mkv")) {
		t.Fatal("nothing may be deleted without a snapshot")
	}
}

func TestVerifiedDeleteRetainsEntryChangedSinceSnapshot(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 2)
	snap := snapshotFor(t, vdCommand(r, vdItem))
	// Same-size rewrite with the original mtime restored, on BOTH sides, as
	// if rsync copied the rewritten bytes: only ctime differs from the snapshot.
	for _, root := range []string{r.src, r.dst} {
		path := filepath.Join(root, vdItem, "e01.mkv")
		mustWriteFile(t, path, "EPISODE-01")
		touchFixed(t, path)
	}
	res, err := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if err != nil {
		t.Fatal(err)
	}
	if res.Complete() || len(res.Removed) != 0 || !retainedContains(res, "changed during transfer") {
		t.Fatalf("change since the pre-transfer snapshot must retain the item: %+v", res)
	}
}

func TestVerifiedDeleteRetainsEntryAbsentFromSnapshot(t *testing.T) {
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	snap := snapshotFor(t, vdCommand(r, vdItem))
	// Appeared during the transfer and was copied, so it matches the destination.
	writeMirroredFile(t, r.src, r.dst, filepath.Join(vdItem, "e02.mkv"), "late")
	res, _ := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
	if res.Complete() || len(res.Removed) != 0 || !retainedContains(res, "appeared during transfer") {
		t.Fatalf("entry absent from the snapshot must be retained: %+v", res)
	}
	if !exists(filepath.Join(r.src, vdItem, "e02.mkv")) || !exists(filepath.Join(r.src, vdItem, "e01.mkv")) {
		t.Fatal("whole item must remain")
	}
}

// hardlinkPair creates two names of one inode inside the item, an outside
// third name, and separate copies at the destination.
func hardlinkPair(t *testing.T) (vdRoots, string, string, string) {
	t.Helper()
	r := newVDRoots(t)
	seedSeason(t, r, 1)
	first := filepath.Join(r.src, vdItem, "e01.mkv")
	second := filepath.Join(r.src, vdItem, "e01-copy.mkv")
	outside := filepath.Join(r.src, "data", "torrents", "e01.mkv")
	mustMkdirAll(t, filepath.Dir(outside))
	if err := os.Link(first, second); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(first, outside); err != nil {
		t.Fatal(err)
	}
	writeMirroredFile(t, r.dst, r.dst, filepath.Join(vdItem, "e01-copy.mkv"), "episode-01")
	return r, first, second, outside
}

func TestVerifiedDeleteHardlinkGroupCheckedBeforeAnyUnlink(t *testing.T) {
	for _, target := range []string{"e01-copy.mkv", "e01.mkv"} {
		t.Run("change before checking "+target, func(t *testing.T) {
			r, first, second, outside := hardlinkPair(t)
			snap := snapshotFor(t, vdCommand(r, vdItem))
			setVerifiedDeleteHook(t, func(stage, rel string) {
				if stage == "before-unlink" && strings.HasSuffix(rel, target) {
					// Metadata-only change through the outside name: size and
					// mtime unchanged, only the inode's ctime moves.
					if err := os.Chmod(outside, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			})
			res, err := verifiedRemoveSource(vdCommand(r, vdItem), deletionOptions{PreTransfer: snap})
			if err != nil {
				t.Fatal(err)
			}
			if !res.Halted {
				t.Fatalf("change to the shared inode must halt: %+v", res)
			}
			if !exists(first) || !exists(second) {
				t.Fatal("no name of the changed inode may be unlinked")
			}
			for _, removed := range res.Removed {
				if strings.Contains(removed, "e01") {
					t.Fatalf("hardlink names removed despite change: %v", res.Removed)
				}
			}
		})
	}
}
