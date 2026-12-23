package core

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/unix"

	"unbalance/daemon/domain"
)

// Verified source deletion.
//
// A source item is deleted only after every entry in it has been verified at
// the destination (content-hashed, fsynced, identity-checked; see
// content_verify.go). All filesystem access after the inventory goes through
// pinned directory descriptors confined to each disk root (pinned_tree.go).
//
// Each regular file or symlink is removed in three steps inside its pinned
// source directory:
//
//  1. exact identity check (device, inode, size, mtime, ctime, type);
//  2. no-overwrite rename to a private quarantine name in the same directory;
//  3. identity check of the quarantined object (device, inode, size, mtime,
//     type, link count), then unlink of the quarantine name.
//
// If step 3 finds a different object, the rename is undone (no-overwrite) and
// deletion halts. This turns a replacement of the final name between the check
// and the removal (for example a writer renaming a new file over it) into a
// detected, restored condition rather than deletion of the new file.
//
// What it does NOT eliminate: our own rename updates ctime, so step 3 cannot
// compare ctime. An in-place write to the same inode that preserves size and
// mtime, landing in the microseconds between steps 1 and 3, is not detected.
// A process deliberately targeting the private quarantine name could still
// interfere. Deletion is not atomic across an item: if a change halts it
// part-way, entries already removed stay removed (each was verified) and the
// result reports exactly what was removed and retained.
//
// Interrupted quarantine: a crash between steps 2 and 3 leaves a file named
// ".unbalance-delete-<id>-<name>" in the source directory. Such files are
// never deleted or overwritten automatically. Any relevant leftover makes the
// preflight and the deletion of that item fail closed with an explanation,
// until the operator inspects it and renames or removes it manually.

type manifestKind int

const (
	manifestDir manifestKind = iota
	manifestFile
	manifestSymlink
	manifestSpecial
)

func (k manifestKind) String() string {
	switch k {
	case manifestDir:
		return "directory"
	case manifestFile:
		return "file"
	case manifestSymlink:
		return "symlink"
	default:
		return "special file"
	}
}

type manifestEntry struct {
	Rel    string // path relative to the source/destination root (rsync -R layout)
	Kind   manifestKind
	ID     fileIdentity
	Link   string
	Xattrs map[string][]byte
}

type retainedEntry struct {
	Path   string
	Reason string
}

type deletionOptions struct {
	PruneParents bool
	// NoSnapshot is set only by History "Remove source", where no pre-transfer
	// inventory exists. Every regular file is content-hashed in all cases.
	NoSnapshot bool
	// PreTransfer is the source identity snapshot taken by the destination
	// preflight immediately BEFORE rsync started (keyed by path relative to
	// the source root). Every entry must still be present with an identical
	// identity, otherwise it changed or appeared during the transfer and the
	// item is retained. Required unless NoSnapshot is set (fail closed).
	PreTransfer map[string]fileIdentity
	// Cancel reports a Stop request. It is polled between entries, between
	// directory fsyncs and inside the hashing loops; a Stop before the first
	// removal retains the whole item.
	Cancel func() bool
	// DestMount, when set (real Auto Gather), is the destination mount admitted
	// before the transfer. The destination must still be exactly that mount
	// when it is opened and at every check up to each unlink.
	DestMount *domain.MountIdentity
}

type deletionResult struct {
	Total      int // manifest entries
	Removed    []string
	Retained   []retainedEntry
	Warnings   []string
	Hardlinked int
	Halted     bool // deletion pass stopped part-way
	HaltReason string
	Cancelled  bool // Stop arrived before deletion began; nothing was removed
	// Quarantined lists quarantine paths that could not be restored to their
	// original names. They are kept for manual recovery, never deleted.
	Quarantined []string
	// Leftovers lists abandoned quarantine files from an earlier interrupted
	// deletion that blocked this item.
	Leftovers []string
	Pruned    []string
}

// Complete reports whether the item was fully removed with nothing retained.
func (r deletionResult) Complete() bool {
	return !r.Halted && !r.Cancelled && len(r.Retained) == 0 && len(r.Leftovers) == 0
}

// Summary is a one-line operator-facing description of a non-complete result.
func (r deletionResult) Summary() string {
	const maxShown = 3
	examples := make([]string, 0, maxShown)
	for i, entry := range r.Retained {
		if i >= maxShown {
			break
		}
		examples = append(examples, fmt.Sprintf("%s (%s)", entry.Path, entry.Reason))
	}
	more := ""
	if len(r.Retained) > maxShown {
		more = fmt.Sprintf(" and %d more", len(r.Retained)-maxShown)
	}
	if len(r.Leftovers) > 0 {
		return fmt.Sprintf("source retained: abandoned quarantine file(s) from an interrupted deletion found: %s. "+
			"They are never removed automatically; inspect them, then rename them back or remove them manually before retrying",
			strings.Join(r.Leftovers, "; "))
	}
	if r.Cancelled {
		return "source retained: verification stopped by the user before any deletion"
	}
	stranded := ""
	if len(r.Quarantined) > 0 {
		stranded = fmt.Sprintf("; quarantined copies that could not be restored (kept, rename back manually): %s", strings.Join(r.Quarantined, "; "))
	}
	if r.Halted {
		return fmt.Sprintf("partial deletion: removed %d of %d entries; stopped because %s; remaining source kept: %s%s%s",
			len(r.Removed), r.Total, r.HaltReason, strings.Join(examples, "; "), more, stranded)
	}
	if len(r.Removed) == 0 {
		return fmt.Sprintf("source retained: %d entries could not be verified at the destination: %s%s",
			len(r.Retained), strings.Join(examples, "; "), more)
	}
	return fmt.Sprintf("source partly retained: removed %d entries; %d remain: %s%s",
		len(r.Removed), len(r.Retained), strings.Join(examples, "; "), more)
}

// verifiedDeleteHook lets tests act between phases. stage is one of
// "after-manifest", "before-file-sync", "after-verify", "before-dir-sync",
// "before-unlink", "before-quarantine", "after-quarantine", "before-restore"
// or "after-removal"; rel names the entry.
var verifiedDeleteHook func(stage, rel string)

func callVerifiedDeleteHook(stage, rel string) {
	if verifiedDeleteHook != nil {
		verifiedDeleteHook(stage, rel)
	}
}

// allowSameFilesystemRoots lets tests use two temp directories on one
// filesystem. In production the source and destination roots must be on
// different devices, so a copy is never verified against itself.
var allowSameFilesystemRoots = false

// verifiedRemoveSource replaces the historical "destination exists, then
// RemoveAll" behaviour. It never deletes anything it has not verified.
func verifiedRemoveSource(command *domain.Command, opts deletionOptions) (deletionResult, error) {
	var result deletionResult

	paths, err := safeCommandPaths(command)
	if err != nil {
		return result, err
	}
	if err := validateSymlinkBoundary(paths.SrcRoot, paths.SrcPath); err != nil {
		return result, err
	}
	if opts.PreTransfer == nil && !opts.NoSnapshot {
		return result, fmt.Errorf("no pre-transfer source snapshot; refusing to delete %s", paths.SrcPath)
	}
	// A quarantine file (or anything under a quarantine-named path) is never
	// an ordinary source item, even when selected directly.
	if quarantineComponent(paths.Entry) != "" {
		result.Leftovers = []string{paths.SrcPath}
		result.Retained = append(result.Retained, retainedEntry{Path: paths.SrcPath, Reason: "selected item is an abandoned quarantine file (or inside one); it is never deleted as a source item"})
		return result, nil
	}

	manifest, err := buildSourceManifest(paths.SrcRoot, paths.Entry)
	if err != nil {
		return result, fmt.Errorf("unable to inventory source %s: %w", paths.SrcPath, err)
	}
	result.Total = len(manifest)
	callVerifiedDeleteHook("after-manifest", "")

	// An abandoned quarantine file means an earlier deletion of this item was
	// interrupted. Never act on it automatically: fail closed.
	leftovers, err := findQuarantineLeftovers(paths.SrcRoot, paths.Entry)
	if err != nil {
		return result, fmt.Errorf("unable to check for abandoned quarantine files: %w", err)
	}
	if len(leftovers) > 0 {
		result.Leftovers = leftovers
		for _, path := range leftovers {
			result.Retained = append(result.Retained, retainedEntry{Path: path, Reason: "abandoned quarantine file from an interrupted deletion; nothing in this item was deleted"})
		}
		return result, nil
	}

	srcTree, err := openPinnedTree(paths.SrcRoot)
	if err != nil {
		return result, fmt.Errorf("unable to open source root: %w", err)
	}
	defer srcTree.close()
	dstTree, err := openPinnedTree(paths.DstRoot)
	if err != nil {
		return result, fmt.Errorf("unable to open destination root: %w", err)
	}
	defer dstTree.close()
	if srcTree.rootID.Dev == dstTree.rootID.Dev && !allowSameFilesystemRoots {
		return result, fmt.Errorf("source %s and destination %s are on the same filesystem; refusing to verify a copy against itself", paths.SrcRoot, paths.DstRoot)
	}
	srcTree.expect = map[string]fileIdentity{}
	for _, entry := range manifest {
		if entry.Kind == manifestDir {
			srcTree.expect[entry.Rel] = entry.ID
		}
	}

	v := &contentVerifier{
		src:       srcTree,
		dst:       dstTree,
		dstMount:  opts.DestMount,
		cancel:    opts.Cancel,
		srcHashes: map[inodeVersion]string{},
		dstIDs:    map[string]fileIdentity{},
	}
	cancelled := func() deletionResult {
		result.Cancelled = true
		result.Retained = append([]retainedEntry{{Path: paths.SrcPath, Reason: "verification stopped by the user; entire item retained"}}, result.Retained...)
		return result
	}

	// The destination just opened must be the mount admitted before the
	// transfer: matching content on any other filesystem proves nothing.
	if reason := v.destinationMountChanged(); reason != "" {
		result.Retained = append(result.Retained, retainedEntry{Path: paths.SrcPath, Reason: reason})
		return result, nil
	}

	// Phase 1: verify every entry before deleting anything. Once an entry is
	// retained the item cannot be deleted, so remaining files get the cheap
	// metadata checks only (no further hashing I/O).
	for _, entry := range manifest {
		if v.cancelled() {
			return cancelled(), nil
		}
		if entry.Kind == manifestFile && entry.ID.Nlink > 1 {
			result.Hardlinked++
		}
		if opts.PreTransfer != nil {
			before, ok := opts.PreTransfer[entry.Rel]
			if !ok {
				result.Retained = append(result.Retained, retainedEntry{Path: filepath.Join(paths.SrcRoot, entry.Rel), Reason: "appeared during transfer; not in the pre-transfer inventory"})
				continue
			}
			if !before.sameObjectUnchanged(entry.ID) {
				result.Retained = append(result.Retained, retainedEntry{Path: filepath.Join(paths.SrcRoot, entry.Rel), Reason: "changed during transfer (identity, size or timestamps differ from the pre-transfer inventory)"})
				continue
			}
		}
		reason, warnings := v.verifyEntry(entry, len(result.Retained) == 0)
		result.Warnings = append(result.Warnings, warnings...)
		if errors.Is(v.err, errVerificationCancelled) {
			return cancelled(), nil
		}
		if reason != "" {
			result.Retained = append(result.Retained, retainedEntry{Path: filepath.Join(paths.SrcRoot, entry.Rel), Reason: reason})
		}
	}
	if len(result.Retained) > 0 {
		return result, nil
	}
	callVerifiedDeleteHook("after-verify", "")

	// Destination directory entries must be durable before any source is
	// removed: fsync every pinned destination directory that holds an item
	// entry, deepest first, up to and including the destination root.
	if err := v.syncDestinationDirs(manifest); err != nil {
		if errors.Is(err, errVerificationCancelled) {
			return cancelled(), nil
		}
		result.Retained = append(result.Retained, retainedEntry{Path: paths.SrcPath, Reason: err.Error()})
		return result, nil
	}

	// Phase 2: pre-delete revalidation of both sides. Source entries and
	// destination files/symlinks must match exactly (including ctime), and
	// every pinned directory must still be linked under its name.
	for _, entry := range manifest {
		if reason := v.revalidate(entry); reason != "" {
			result.Retained = append(result.Retained, retainedEntry{Path: filepath.Join(paths.SrcRoot, entry.Rel), Reason: reason})
		}
	}
	if len(result.Retained) > 0 {
		return result, nil
	}
	if reason := v.destinationMountChanged(); reason != "" {
		result.Retained = append(result.Retained, retainedEntry{Path: paths.SrcPath, Reason: reason})
		return result, nil
	}
	// Last point at which Stop retains the whole item. Once removal starts the
	// (already verified) item is finished so it is not left split.
	if v.cancelled() {
		return cancelled(), nil
	}

	// Phase 3: remove files/symlinks via quarantine, halting at the first
	// change; then remove directories (rmdir only).
	nonDirs := make([]manifestEntry, 0, len(manifest))
	dirs := make([]manifestEntry, 0)
	for _, entry := range manifest {
		if entry.Kind == manifestDir {
			dirs = append(dirs, entry)
		} else {
			nonDirs = append(nonDirs, entry)
		}
	}
	// Names of the same inode inside the item (hardlinks) are one unit: all
	// names are checked exactly (including ctime) before any is renamed, all
	// are quarantined and re-checked, then all are unlinked. On any mismatch
	// every quarantined name is restored.
	groups := map[[2]uint64][]int{}
	for i, entry := range nonDirs {
		if entry.Kind == manifestFile && entry.ID.Nlink > 1 {
			key := [2]uint64{entry.ID.Dev, entry.ID.Ino}
			groups[key] = append(groups[key], i)
		}
	}
	removed := make([]bool, len(nonDirs))
	stranded := map[int]string{}
	halt := func(reason string) {
		result.Halted = true
		result.HaltReason = reason
		for j, rest := range nonDirs {
			if removed[j] {
				continue
			}
			if q, ok := stranded[j]; ok {
				result.Retained = append(result.Retained, retainedEntry{Path: q, Reason: fmt.Sprintf("quarantined copy of %s could not be restored; kept for manual recovery, never deleted automatically", filepath.Join(paths.SrcRoot, rest.Rel))})
				continue
			}
			result.Retained = append(result.Retained, retainedEntry{Path: filepath.Join(paths.SrcRoot, rest.Rel), Reason: "not deleted: deletion halted"})
		}
	}
	for i, entry := range nonDirs {
		if removed[i] {
			continue
		}
		unit := []int{i}
		if entry.Kind == manifestFile && entry.ID.Nlink > 1 {
			if members := groups[[2]uint64{entry.ID.Dev, entry.ID.Ino}]; len(members) > 1 {
				unit = members
			}
		}
		if reason := removeUnit(v, nonDirs, unit, removed, stranded, &result); reason != "" {
			halt(reason)
			break
		}
	}

	// Directories deepest first, by rmdir only. A directory that is not empty
	// holds content that appeared after the inventory (or was retained); it is
	// kept and reported, never removed recursively.
	sort.SliceStable(dirs, func(i, j int) bool {
		return strings.Count(dirs[i].Rel, string(filepath.Separator)) > strings.Count(dirs[j].Rel, string(filepath.Separator))
	})
	if !result.Halted {
		for _, entry := range dirs {
			srcPath := filepath.Join(paths.SrcRoot, entry.Rel)
			if reason := removeDirectory(srcTree, entry); reason != "" {
				if reason == "gone" {
					continue
				}
				result.Retained = append(result.Retained, retainedEntry{Path: srcPath, Reason: reason})
				continue
			}
			result.Removed = append(result.Removed, srcPath)
		}
	}

	// Anything still under the item that was not in the manifest appeared
	// after the inventory and was never transferred: report it explicitly.
	skip := map[string]struct{}{}
	for _, q := range result.Quarantined {
		skip[q] = struct{}{}
	}
	result.Retained = append(result.Retained, unexpectedRemainingEntries(paths.SrcRoot, paths.Entry, manifest, skip)...)

	callVerifiedDeleteHook("after-removal", "")

	if result.Complete() && opts.PruneParents {
		pruned, err := pruneEmptyParentsPinned(srcTree, paths.Entry)
		result.Pruned = pruned
		if err != nil {
			result.Warnings = append(result.Warnings, "unable to prune empty parent folders: "+err.Error())
		}
	}
	return result, nil
}

type quarantinedName struct {
	idx    int
	parent *pinnedDir
	name   string // original base name
	qname  string // quarantine base name
}

// removeUnit removes one file/symlink or one hardlink group through
// quarantine. It returns a halt reason, or "" when every member was removed.
func removeUnit(v *contentVerifier, nonDirs []manifestEntry, unit []int, removed []bool, stranded map[int]string, result *deletionResult) string {
	src := v.src
	// Step 1: exact checks of every member, source and destination.
	for _, idx := range unit {
		member := nonDirs[idx]
		memberPath := src.path(member.Rel)
		callVerifiedDeleteHook("before-unlink", member.Rel)
		if err := src.linked(filepath.Dir(member.Rel)); err != nil {
			return fmt.Sprintf("source folder of %s changed after verification (%s)", memberPath, err)
		}
		if reason := v.sourceChanged(member); reason != "" {
			return fmt.Sprintf("%s changed after verification (%s)", memberPath, reason)
		}
		if reason := v.destinationChanged(member); reason != "" {
			return fmt.Sprintf("destination of %s changed after verification (%s)", memberPath, reason)
		}
	}

	// Step 2: quarantine every member (no-overwrite rename, same directory).
	quarantined := make([]quarantinedName, 0, len(unit))
	for _, idx := range unit {
		member := nonDirs[idx]
		parent, err := src.dir(filepath.Dir(member.Rel))
		if err != nil {
			return restoreQuarantined(src, quarantined, stranded, result, fmt.Sprintf("unable to quarantine %s: %s", src.path(member.Rel), err))
		}
		name := filepath.Base(member.Rel)
		qname, err := quarantineName(name)
		if err != nil {
			return restoreQuarantined(src, quarantined, stranded, result, err.Error())
		}
		callVerifiedDeleteHook("before-quarantine", member.Rel)
		if err := renameNoReplace(parent.fd, name, qname); err != nil {
			return restoreQuarantined(src, quarantined, stranded, result, fmt.Sprintf("unable to quarantine %s: %s", src.path(member.Rel), err))
		}
		quarantined = append(quarantined, quarantinedName{idx: idx, parent: parent, name: name, qname: qname})
		callVerifiedDeleteHook("after-quarantine", member.Rel)
	}

	// Step 3: the quarantined objects must be exactly the verified ones. Our
	// rename changed ctime, so ctime is not compared here (see file comment).
	for _, q := range quarantined {
		member := nonDirs[q.idx]
		id, err := src.statIn(q.parent, q.qname, filepath.Join(filepath.Dir(member.Rel), q.qname))
		if err != nil || !sameObjectIgnoringCtime(member.ID, id) {
			return restoreQuarantined(src, quarantined, stranded, result,
				fmt.Sprintf("%s was replaced or modified just before deletion; restored and not deleted", src.path(member.Rel)))
		}
		if member.Kind == manifestSymlink {
			link, err := src.readlinkIn(q.parent, q.qname)
			if err != nil || link != member.Link {
				return restoreQuarantined(src, quarantined, stranded, result,
					fmt.Sprintf("%s was replaced just before deletion; restored and not deleted", src.path(member.Rel)))
			}
		}
	}
	// Every corresponding destination (all members of a hardlink group) must
	// still be exactly the verified copy before ANY quarantined name is
	// unlinked; otherwise everything is restored.
	for _, q := range quarantined {
		member := nonDirs[q.idx]
		if reason := v.destinationChanged(member); reason != "" {
			return restoreQuarantined(src, quarantined, stranded, result,
				fmt.Sprintf("destination of %s changed after quarantine (%s); source restored and not deleted", src.path(member.Rel), reason))
		}
	}
	for n, q := range quarantined {
		// Re-check immediately before each unlink: if the destination is lost
		// part-way, stop and restore the names not yet unlinked.
		if reason := v.destinationChanged(nonDirs[q.idx]); reason != "" {
			return restoreQuarantined(src, quarantined[n:], stranded, result,
				fmt.Sprintf("destination of %s changed during deletion (%s); remaining source restored and not deleted", src.path(nonDirs[q.idx].Rel), reason))
		}
		if err := unix.Unlinkat(q.parent.fd, q.qname, 0); err != nil {
			return restoreQuarantined(src, quarantined[n:], stranded, result,
				fmt.Sprintf("unable to remove %s: %s", src.path(nonDirs[q.idx].Rel), err))
		}
		removed[q.idx] = true
		result.Removed = append(result.Removed, src.path(nonDirs[q.idx].Rel))
	}
	return ""
}

// restoreQuarantined renames quarantined names back (no-overwrite, newest
// first). A name that cannot be restored stays under its quarantine name and
// is reported with its exact path; it is never deleted.
func restoreQuarantined(src *pinnedTree, quarantined []quarantinedName, stranded map[int]string, result *deletionResult, reason string) string {
	for i := len(quarantined) - 1; i >= 0; i-- {
		q := quarantined[i]
		callVerifiedDeleteHook("before-restore", filepath.Join(q.parent.rel, q.name))
		if err := renameNoReplaceHook(q.parent.fd, q.qname, q.name); err != nil {
			qpath := strandedLocation(src, q)
			stranded[q.idx] = qpath
			result.Quarantined = append(result.Quarantined, qpath)
			result.Warnings = append(result.Warnings, fmt.Sprintf("quarantined copy %s could not be restored to its original name %q: %s", qpath, q.name, err))
		}
	}
	return reason
}

// strandedLocation describes where an unrestored quarantine file is now. The
// folder is resolved through its pinned descriptor; if its current path
// cannot be confirmed, that is said explicitly instead of naming a path that
// may be wrong. Identity details are included for manual recovery.
func strandedLocation(src *pinnedTree, q quarantinedName) string {
	identity := ""
	if id, err := src.statIn(q.parent, q.qname, filepath.Join(q.parent.rel, q.qname)); err == nil {
		identity = fmt.Sprintf("device %d inode %d, %d bytes", id.Dev, id.Ino, id.Size)
	}
	if dir, ok := src.currentPath(q.parent); ok {
		return filepath.Join(dir, q.qname)
	}
	return fmt.Sprintf("location could not be determined (its folder was moved or removed): quarantine name %q, originally in %s, %s",
		q.qname, src.path(q.parent.rel), identity)
}

// renameRestoreHook lets tests make the restore rename fail. Tests only.
var renameRestoreHook func(from, to string) error

func renameNoReplaceHook(dirfd int, from, to string) error {
	if renameRestoreHook != nil {
		if err := renameRestoreHook(from, to); err != nil {
			return err
		}
	}
	return renameNoReplace(dirfd, from, to)
}

// removeDirectory removes one inventory directory with rmdir semantics only.
// It returns "" when removed, "gone" when already absent, or a reason.
func removeDirectory(src *pinnedTree, entry manifestEntry) string {
	parentRel := filepath.Dir(entry.Rel)
	if err := src.linked(parentRel); err != nil {
		return "parent folder changed: " + err.Error()
	}
	parent, err := src.dir(parentRel)
	if err != nil {
		return "unable to open parent folder: " + err.Error()
	}
	id, err := src.statAt(entry.Rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "gone"
		}
		return "unable to inspect directory: " + err.Error()
	}
	if !id.Mode.IsDir() || id.Dev != entry.ID.Dev || id.Ino != entry.ID.Ino {
		return "directory was replaced after verification"
	}
	if err := unix.Unlinkat(parent.fd, filepath.Base(entry.Rel), unix.AT_REMOVEDIR); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return "gone"
		}
		if isDirNotEmpty(err) {
			return "directory not empty after deletion"
		}
		return "unable to remove directory: " + err.Error()
	}
	return ""
}

// pruneEmptyParentsPinned removes now-empty parent folders of a Gather item
// (rmdir only, via pinned descriptors). It preserves the historical limits:
// user-share roots and their top-level children are never pruned.
func pruneEmptyParentsPinned(src *pinnedTree, entry string) ([]string, error) {
	pruned := make([]string, 0)
	parentEntry := filepath.Dir(filepath.Clean(entry))
	for rel := parentEntry; rel != "." && strings.Contains(rel, string(filepath.Separator)); rel = filepath.Dir(rel) {
		if err := src.linked(rel); err != nil {
			return pruned, err
		}
		parent, err := src.dir(filepath.Dir(rel))
		if err != nil {
			return pruned, err
		}
		err = unix.Unlinkat(parent.fd, filepath.Base(rel), unix.AT_REMOVEDIR)
		switch {
		case err == nil:
			pruned = append(pruned, src.path(rel))
		case errors.Is(err, unix.ENOENT):
		case errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM):
			return pruned, err
		default:
			// Non-empty directories stop pruning. This is expected and safe.
			return pruned, nil
		}
	}
	return pruned, nil
}

func sameObjectIgnoringCtime(a, b fileIdentity) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Size == b.Size &&
		a.MtimeNs == b.MtimeNs && a.Nlink == b.Nlink && a.Mode.Type() == b.Mode.Type()
}

// ---------- quarantine names and leftovers ----------

const quarantinePrefix = ".unbalance-delete-"

// quarantineName returns ".unbalance-delete-<16 hex>-<name>", truncating the
// original name so the result fits in one path component.
func quarantineName(name string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("unable to generate quarantine name: %w", err)
	}
	q := quarantinePrefix + hex.EncodeToString(b[:]) + "-" + name
	if len(q) > 255 {
		q = q[:255]
	}
	return q, nil
}

func isQuarantineName(name string) bool {
	return strings.HasPrefix(name, quarantinePrefix)
}

// quarantineComponent returns the first quarantine-named component of a
// relative entry path, or "".
func quarantineComponent(entry string) string {
	for _, part := range strings.Split(filepath.Clean(entry), string(filepath.Separator)) {
		if isQuarantineName(part) {
			return part
		}
	}
	return ""
}

// quarantineOriginal returns the (possibly truncated) original name embedded
// in a quarantine name.
func quarantineOriginal(name string) string {
	rest := strings.TrimPrefix(name, quarantinePrefix)
	if i := strings.IndexByte(rest, '-'); i >= 0 {
		return rest[i+1:]
	}
	return ""
}

// findQuarantineLeftovers lists abandoned quarantine files relevant to an
// item: any inside the item, plus any in the item's parent folder whose
// embedded name is the item's own name (single-file items are quarantined
// beside themselves). It is read-only.
func findQuarantineLeftovers(srcRoot, entry string) ([]string, error) {
	found := make([]string, 0)
	item := filepath.Join(srcRoot, entry)
	base := filepath.Base(entry)
	parent := filepath.Dir(item)
	children, err := os.ReadDir(parent)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, child := range children {
		if isQuarantineName(child.Name()) {
			orig := quarantineOriginal(child.Name())
			if orig != "" && strings.HasPrefix(base, orig) {
				found = append(found, filepath.Join(parent, child.Name()))
			}
		}
	}
	fi, err := os.Lstat(item)
	if err != nil || !fi.IsDir() {
		return found, nil
	}
	err = filepath.WalkDir(item, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if isQuarantineName(d.Name()) {
			found = append(found, path)
		}
		return nil
	})
	return found, err
}

// ---------- inventory ----------

func buildSourceManifest(srcRoot, entry string) ([]manifestEntry, error) {
	root := filepath.Join(srcRoot, entry)
	manifest := make([]manifestEntry, 0)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		fi, err := os.Lstat(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		id, err := identityOf(fi)
		if err != nil {
			return err
		}
		item := manifestEntry{Rel: rel, ID: id}
		switch mode := fi.Mode(); {
		case mode.IsDir():
			item.Kind = manifestDir
		case mode.IsRegular():
			item.Kind = manifestFile
		case mode&os.ModeSymlink != 0:
			item.Kind = manifestSymlink
			if item.Link, err = os.Readlink(path); err != nil {
				return err
			}
		default:
			item.Kind = manifestSpecial
		}
		if item.Kind == manifestDir || item.Kind == manifestFile {
			if item.Xattrs, err = readXattrs(path); err != nil {
				return err
			}
		}
		manifest = append(manifest, item)
		return nil
	})
	return manifest, err
}

// destinationPathSafe checks that the destination entry's parent directory
// resolves inside the destination root. It is used by the read-only
// preflight; verification itself uses pinned descriptors.
func destinationPathSafe(dstRoot, dstPath string, cache map[string]error) error {
	dir := filepath.Dir(dstPath)
	if err, ok := cache[dir]; ok {
		return err
	}
	var err error
	if !pathIsInside(dstRoot, dstPath) {
		err = fmt.Errorf("destination path escapes root: %s", dstPath)
	} else if _, statErr := os.Lstat(dir); statErr != nil {
		err = statErr
	} else {
		err = validateSymlinkBoundary(dstRoot, dir)
	}
	cache[dir] = err
	return err
}

func unexpectedRemainingEntries(srcRoot, entry string, manifest []manifestEntry, skip map[string]struct{}) []retainedEntry {
	known := make(map[string]struct{}, len(manifest))
	for _, m := range manifest {
		known[m.Rel] = struct{}{}
	}
	out := make([]retainedEntry, 0)
	root := filepath.Join(srcRoot, entry)
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if _, ok := skip[path]; ok {
			return nil
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return nil
		}
		if _, ok := known[rel]; !ok {
			out = append(out, retainedEntry{Path: path, Reason: "appeared after inventory; not transferred"})
		}
		return nil
	})
	return out
}

func isDirNotEmpty(err error) bool {
	return errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST)
}
