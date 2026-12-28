package core

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"unbalance/daemon/domain"
)

func TestSafeJoinRejectsEscapes(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "mnt", "disk1")

	tests := []string{
		"",
		".",
		"..",
		"../disk2/share",
		filepath.Join("..", "disk2", "share"),
		filepath.Join(string(filepath.Separator), "mnt", "disk2", "share"),
	}

	for _, entry := range tests {
		if _, _, err := safeJoin(root, entry); err == nil {
			t.Fatalf("expected %q to be rejected", entry)
		}
	}
}

func TestSafeJoinAllowsRelativeEntries(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "mnt", "disk1")
	path, entry, err := safeJoin(root, "share/movie/file.mkv")
	if err != nil {
		t.Fatalf("safeJoin returned error: %s", err)
	}

	want := filepath.Join(root, "share", "movie", "file.mkv")
	if path != want {
		t.Fatalf("path = %q, want %q", path, want)
	}
	if entry != filepath.Join("share", "movie", "file.mkv") {
		t.Fatalf("entry = %q", entry)
	}
}

func TestValidateCommandForExecutionAllowsContainedTransfer(t *testing.T) {
	tmp := t.TempDir()
	srcRoot := filepath.Join(tmp, "disk1")
	dstRoot := filepath.Join(tmp, "disk2")
	entry := filepath.Join("share", "movie", "file.mkv")

	mustMkdirAll(t, filepath.Dir(filepath.Join(srcRoot, entry)))
	mustWriteFile(t, filepath.Join(srcRoot, entry), "source")
	mustMkdirAll(t, dstRoot)

	paths, err := validateCommandForExecution(&domain.Command{
		Src:   srcRoot + string(filepath.Separator),
		Dst:   dstRoot,
		Entry: entry,
	}, []string{srcRoot, dstRoot})
	if err != nil {
		t.Fatalf("validateCommandForExecution returned error: %s", err)
	}

	if paths.SrcRoot != srcRoot || paths.DstRoot != dstRoot || paths.Entry != entry {
		t.Fatalf("paths = %+v", paths)
	}
}

func TestValidateCommandForExecutionRejectsRootsOutsideDisks(t *testing.T) {
	tmp := t.TempDir()
	srcRoot := filepath.Join(tmp, "disk1")
	dstRoot := filepath.Join(tmp, "disk2")
	outsideRoot := filepath.Join(tmp, "not-a-disk")
	entry := filepath.Join("share", "movie")

	mustMkdirAll(t, filepath.Join(outsideRoot, entry))
	mustMkdirAll(t, dstRoot)

	_, err := validateCommandForExecution(&domain.Command{
		Src:   outsideRoot,
		Dst:   dstRoot,
		Entry: entry,
	}, []string{srcRoot, dstRoot})
	if err == nil {
		t.Fatalf("expected non-disk source root to be rejected")
	}
}

func TestValidateCommandForExecutionRejectsSourceSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink behavior differs on windows")
	}

	tmp := t.TempDir()
	srcRoot := filepath.Join(tmp, "disk1")
	dstRoot := filepath.Join(tmp, "disk2")
	outside := filepath.Join(tmp, "outside")
	entry := filepath.Join("share", "escape")

	mustMkdirAll(t, filepath.Join(srcRoot, "share"))
	mustMkdirAll(t, dstRoot)
	mustMkdirAll(t, outside)

	if err := os.Symlink(outside, filepath.Join(srcRoot, entry)); err != nil {
		t.Fatalf("unable to create symlink: %s", err)
	}

	_, err := validateCommandForExecution(&domain.Command{
		Src:   srcRoot,
		Dst:   dstRoot,
		Entry: entry,
	}, []string{srcRoot, dstRoot})
	if err == nil {
		t.Fatalf("expected source symlink escape to be rejected")
	}
}

func TestValidateCommandForExecutionRejectsDestinationSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink behavior differs on windows")
	}

	tmp := t.TempDir()
	srcRoot := filepath.Join(tmp, "disk1")
	dstRoot := filepath.Join(tmp, "disk2")
	outside := filepath.Join(tmp, "outside")
	entry := filepath.Join("share", "escape", "file.mkv")

	mustMkdirAll(t, filepath.Dir(filepath.Join(srcRoot, entry)))
	mustWriteFile(t, filepath.Join(srcRoot, entry), "source")
	mustMkdirAll(t, filepath.Join(dstRoot, "share"))
	mustMkdirAll(t, outside)

	if err := os.Symlink(outside, filepath.Join(dstRoot, "share", "escape")); err != nil {
		t.Fatalf("unable to create symlink: %s", err)
	}

	_, err := validateCommandForExecution(&domain.Command{
		Src:   srcRoot,
		Dst:   dstRoot,
		Entry: entry,
	}, []string{srcRoot, dstRoot})
	if err == nil {
		t.Fatalf("expected destination symlink escape to be rejected")
	}
}

func TestValidateCommandForExecutionRequiresAllowedRoots(t *testing.T) {
	_, err := validateCommandForExecution(&domain.Command{
		Src:   filepath.Join(string(filepath.Separator), "mnt", "disk1"),
		Dst:   filepath.Join(string(filepath.Separator), "mnt", "disk2"),
		Entry: filepath.Join("share", "movie"),
	}, nil)
	if err == nil {
		t.Fatalf("expected missing allowed roots to be rejected")
	}
}

func TestVerifiedRemoveSourceRemovesOnlyVerifiedSource(t *testing.T) {
	tmp := t.TempDir()
	srcRoot := filepath.Join(tmp, "disk1")
	dstRoot := filepath.Join(tmp, "disk2")
	entry := filepath.Join("share", "movie")
	writeMirroredFile(t, srcRoot, dstRoot, filepath.Join(entry, "file.mkv"), "same")

	result, err := removeWithSnapshot(t, &domain.Command{Src: srcRoot, Dst: dstRoot, Entry: entry}, deletionOptions{PruneParents: true})
	if err != nil || !result.Complete() {
		t.Fatalf("err=%v result=%+v", err, result)
	}
	if _, err := os.Stat(filepath.Join(srcRoot, entry)); !os.IsNotExist(err) {
		t.Fatalf("source still exists or unexpected stat error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dstRoot, entry, "file.mkv")); err != nil {
		t.Fatalf("destination should remain: %s", err)
	}
	if len(result.Pruned) != 0 {
		t.Fatalf("top-level share parent should not be pruned, got %v", result.Pruned)
	}
}

func TestVerifiedRemoveSourceRetainsWhenDestinationDiffers(t *testing.T) {
	// The historical code deleted here because the destination path existed.
	tmp := t.TempDir()
	srcRoot := filepath.Join(tmp, "disk1")
	dstRoot := filepath.Join(tmp, "disk2")
	entry := filepath.Join("share", "movie")
	mustMkdirAll(t, filepath.Join(srcRoot, entry))
	mustWriteFile(t, filepath.Join(srcRoot, entry, "file.mkv"), "source")
	mustMkdirAll(t, filepath.Join(dstRoot, entry))
	mustWriteFile(t, filepath.Join(dstRoot, entry, "file.mkv"), "dest")

	result, err := removeWithSnapshot(t, &domain.Command{Src: srcRoot, Dst: dstRoot, Entry: entry}, deletionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Complete() || len(result.Removed) != 0 {
		t.Fatalf("differing destination must retain the source: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(srcRoot, entry, "file.mkv")); err != nil {
		t.Fatalf("source must remain: %s", err)
	}
}

func TestVerifiedRemoveSourcePrunesNestedEmptyParents(t *testing.T) {
	tmp := t.TempDir()
	srcRoot := filepath.Join(tmp, "disk1")
	dstRoot := filepath.Join(tmp, "disk2")
	entry := filepath.Join("share", "show", "season", "episode.mkv")
	writeMirroredFile(t, srcRoot, dstRoot, entry, "same")

	result, err := removeWithSnapshot(t, &domain.Command{Src: srcRoot, Dst: dstRoot, Entry: entry}, deletionOptions{PruneParents: true})
	if err != nil || !result.Complete() {
		t.Fatalf("err=%v result=%+v", err, result)
	}
	if len(result.Pruned) == 0 {
		t.Fatalf("expected nested empty parents to be pruned")
	}
	if _, err := os.Stat(filepath.Join(srcRoot, "share")); err != nil {
		t.Fatalf("share boundary should remain: %s", err)
	}
}

func TestVerifiedRemoveSourceRetainsWhenDestinationMissing(t *testing.T) {
	tmp := t.TempDir()
	srcRoot := filepath.Join(tmp, "disk1")
	dstRoot := filepath.Join(tmp, "disk2")
	entry := filepath.Join("share", "movie")
	mustMkdirAll(t, filepath.Join(srcRoot, entry))
	mustWriteFile(t, filepath.Join(srcRoot, entry, "file.mkv"), "x")
	mustMkdirAll(t, dstRoot)

	result, err := removeWithSnapshot(t, &domain.Command{Src: srcRoot, Dst: dstRoot, Entry: entry}, deletionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Complete() {
		t.Fatalf("missing destination must retain: %+v", result)
	}
	if _, statErr := os.Stat(filepath.Join(srcRoot, entry, "file.mkv")); statErr != nil {
		t.Fatalf("source should remain after refused delete: %s", statErr)
	}
}

func TestVerifiedRemoveSourceRefusesSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink behavior differs on windows")
	}
	tmp := t.TempDir()
	srcRoot := filepath.Join(tmp, "disk1")
	dstRoot := filepath.Join(tmp, "disk2")
	outside := filepath.Join(tmp, "outside")
	entry := filepath.Join("share", "escape")

	mustMkdirAll(t, filepath.Join(srcRoot, "share"))
	mustMkdirAll(t, filepath.Join(dstRoot, entry))
	mustMkdirAll(t, outside)
	mustWriteFile(t, filepath.Join(outside, "file.txt"), "outside")
	if err := os.Symlink(outside, filepath.Join(srcRoot, entry)); err != nil {
		t.Fatalf("unable to create symlink: %s", err)
	}

	_, err := removeWithSnapshot(t, &domain.Command{Src: srcRoot, Dst: dstRoot, Entry: entry}, deletionOptions{})
	if err == nil {
		t.Fatalf("expected symlink escape to be rejected")
	}
	if _, statErr := os.Stat(filepath.Join(outside, "file.txt")); statErr != nil {
		t.Fatalf("outside target should remain: %s", statErr)
	}
}

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir %s: %s", path, err)
	}
}

func mustWriteFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %s", path, err)
	}
}
