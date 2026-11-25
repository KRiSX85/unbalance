package core

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"unbalance/daemon/domain"
)

// Verified source deletion (Milestone 2).
//
// A source item is deleted only after every entry in it has been verified at
// the destination, and each entry is re-checked immediately before its own
// unlink. Deletion is NOT atomic: entries are removed one at a time, so if a
// source entry changes during the deletion pass, entries already removed stay
// removed. Every removed entry had been verified at the destination, so a
// partial deletion splits the item across disks without losing data. The pass
// halts at the first change and the result reports exactly what was removed
// and what was retained.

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
	// HashRel lists source paths (relative to the source root) that already
	// existed at the destination before the transfer with matching size and
	// mtime. rsync may skip those without copying, so their content is hashed.
	HashRel map[string]struct{}
	// HashAll hashes every regular file (History "Remove source", where no
	// pre-transfer destination inventory exists).
	HashAll bool
	// PreTransfer is the source identity snapshot taken by the destination
	// preflight immediately BEFORE rsync started (keyed by path relative to
	// the source root). Every entry must still be present with an identical
	// identity, otherwise it changed or appeared during the transfer and the
	// item is retained. ctime changes on any write or timestamp reset, so this
	// detects same-size and same-second rewrites. Required unless HashAll is
	// set: without it deletion refuses to run (fail closed).
	PreTransfer map[string]fileIdentity
}

type deletionResult struct {
	Total      int // manifest entries
	Removed    []string
	Retained   []retainedEntry
	Warnings   []string
	Hardlinked int
	Halted     bool // deletion pass stopped because a source entry changed
	HaltReason string
	Pruned     []string
}

// Complete reports whether the item was fully removed with nothing retained.
func (r deletionResult) Complete() bool {
	return !r.Halted && len(r.Retained) == 0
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
	if r.Halted {
		return fmt.Sprintf("partial deletion: removed %d of %d entries; stopped because %s; remaining source kept: %s%s",
			len(r.Removed), r.Total, r.HaltReason, strings.Join(examples, "; "), more)
	}
	if len(r.Removed) == 0 {
		return fmt.Sprintf("source retained: %d entries could not be verified at the destination: %s%s",
			len(r.Retained), strings.Join(examples, "; "), more)
	}
	return fmt.Sprintf("source partly retained: removed %d entries; %d remain: %s%s",
		len(r.Removed), len(r.Retained), strings.Join(examples, "; "), more)
}

// verifiedDeleteHook lets tests act between phases. stage is "after-manifest",
// "after-verify" or "before-unlink"; rel is the entry about to be removed.
var verifiedDeleteHook func(stage, rel string)

func callVerifiedDeleteHook(stage, rel string) {
	if verifiedDeleteHook != nil {
		verifiedDeleteHook(stage, rel)
	}
}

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

	if opts.PreTransfer == nil && !opts.HashAll {
		return result, fmt.Errorf("no pre-transfer source snapshot; refusing to delete %s", paths.SrcPath)
	}

	manifest, err := buildSourceManifest(paths.SrcRoot, paths.Entry)
	if err != nil {
		return result, fmt.Errorf("unable to inventory source %s: %w", paths.SrcPath, err)
	}
	result.Total = len(manifest)
	callVerifiedDeleteHook("after-manifest", "")

	// Phase 1: verify every entry before deleting anything.
	dstCache := map[string]error{}
	for _, entry := range manifest {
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
		reason, warnings := verifyManifestEntry(paths.SrcRoot, paths.DstRoot, entry, opts, dstCache)
		result.Warnings = append(result.Warnings, warnings...)
		if reason != "" {
			result.Retained = append(result.Retained, retainedEntry{Path: filepath.Join(paths.SrcRoot, entry.Rel), Reason: reason})
		}
	}
	if len(result.Retained) > 0 {
		return result, nil
	}
	callVerifiedDeleteHook("after-verify", "")

	// Phase 2: pre-delete revalidation of both sides, immediately before the
	// first unlink. Any change (including a new entry, which changes its parent
	// directory's mtime) means nothing is deleted.
	for _, entry := range manifest {
		if reason := revalidateManifestEntry(paths.SrcRoot, paths.DstRoot, entry); reason != "" {
			result.Retained = append(result.Retained, retainedEntry{Path: filepath.Join(paths.SrcRoot, entry.Rel), Reason: reason})
		}
	}
	if len(result.Retained) > 0 {
		return result, nil
	}

	// Phase 3: delete files/symlinks with an exact identity check before each
	// unlink, halting at the first change; then remove directories (rmdir only).
	nonDirs := make([]manifestEntry, 0, len(manifest))
	dirs := make([]manifestEntry, 0)
	for _, entry := range manifest {
		if entry.Kind == manifestDir {
			dirs = append(dirs, entry)
		} else {
			nonDirs = append(nonDirs, entry)
		}
	}
	// Names of the same inode inside the item (hardlinks) are handled as one
	// unit: unlinking one name changes the inode's ctime, so ALL names are
	// checked exactly (including ctime) before any of them is unlinked, then
	// they are unlinked back-to-back. No relaxed comparison is ever used.
	groups := map[[2]uint64][]int{}
	for i, entry := range nonDirs {
		if entry.Kind == manifestFile && entry.ID.Nlink > 1 {
			key := [2]uint64{entry.ID.Dev, entry.ID.Ino}
			groups[key] = append(groups[key], i)
		}
	}
	removed := make([]bool, len(nonDirs))
	halt := func(reason string) {
		result.Halted = true
		result.HaltReason = reason
		for j, rest := range nonDirs {
			if !removed[j] {
				result.Retained = append(result.Retained, retainedEntry{Path: filepath.Join(paths.SrcRoot, rest.Rel), Reason: "not deleted: deletion halted"})
			}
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
		changed := ""
		for _, idx := range unit {
			member := nonDirs[idx]
			memberPath := filepath.Join(paths.SrcRoot, member.Rel)
			callVerifiedDeleteHook("before-unlink", member.Rel)
			if reason := sourceIdentityChanged(memberPath, member); reason != "" {
				changed = fmt.Sprintf("%s changed after verification (%s)", memberPath, reason)
				break
			}
		}
		if changed != "" {
			halt(changed)
			break
		}
		failed := ""
		for _, idx := range unit {
			memberPath := filepath.Join(paths.SrcRoot, nonDirs[idx].Rel)
			if err := os.Remove(memberPath); err != nil {
				failed = fmt.Sprintf("unable to remove %s: %s", memberPath, err)
				break
			}
			removed[idx] = true
			result.Removed = append(result.Removed, memberPath)
		}
		if failed != "" {
			halt(failed)
			break
		}
	}

	// Directories deepest first. A directory that cannot be removed because
	// it is not empty holds content that appeared after the inventory (or was
	// retained above); it is kept and reported, never removed recursively.
	sort.SliceStable(dirs, func(i, j int) bool {
		return strings.Count(dirs[i].Rel, string(filepath.Separator)) > strings.Count(dirs[j].Rel, string(filepath.Separator))
	})
	if !result.Halted {
		for _, entry := range dirs {
			srcPath := filepath.Join(paths.SrcRoot, entry.Rel)
			if err := os.Remove(srcPath); err != nil {
				if os.IsNotExist(err) {
					continue
				}
				if isDirNotEmpty(err) {
					result.Retained = append(result.Retained, retainedEntry{Path: srcPath, Reason: "directory not empty after deletion"})
					continue
				}
				result.Retained = append(result.Retained, retainedEntry{Path: srcPath, Reason: "unable to remove directory: " + err.Error()})
				continue
			}
			result.Removed = append(result.Removed, srcPath)
		}
	}

	// Anything still under the item that was not in the manifest appeared
	// after the inventory and was never transferred: report it explicitly.
	result.Retained = append(result.Retained, unexpectedRemainingEntries(paths.SrcRoot, paths.Entry, manifest)...)

	if result.Complete() && opts.PruneParents {
		pruned, err := pruneEmptyParents(paths.SrcRoot, paths.Entry)
		result.Pruned = pruned
		if err != nil {
			result.Warnings = append(result.Warnings, "unable to prune empty parent folders: "+err.Error())
		}
	}
	return result, nil
}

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
// resolves inside the destination root (symlinked parents cannot redirect
// the comparison elsewhere). Results are cached per directory.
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

func verifyManifestEntry(srcRoot, dstRoot string, entry manifestEntry, opts deletionOptions, dstCache map[string]error) (string, []string) {
	srcPath := filepath.Join(srcRoot, entry.Rel)
	dstPath := filepath.Join(dstRoot, entry.Rel)
	warnings := make([]string, 0)

	if entry.Kind == manifestSpecial {
		return "special file is never deleted", warnings
	}
	if err := destinationPathSafe(dstRoot, dstPath, dstCache); err != nil {
		if os.IsNotExist(err) {
			return "missing at destination", warnings
		}
		return "destination path unsafe: " + err.Error(), warnings
	}
	dfi, err := os.Lstat(dstPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "missing at destination", warnings
		}
		return "unable to inspect destination: " + err.Error(), warnings
	}
	dstID, err := identityOf(dfi)
	if err != nil {
		return "unable to inspect destination: " + err.Error(), warnings
	}

	switch entry.Kind {
	case manifestDir:
		if !dfi.IsDir() {
			return "destination is not a directory", warnings
		}
	case manifestSymlink:
		if dfi.Mode()&os.ModeSymlink == 0 {
			return "destination is not a symlink", warnings
		}
		link, err := os.Readlink(dstPath)
		if err != nil {
			return "unable to read destination symlink: " + err.Error(), warnings
		}
		if link != entry.Link {
			return fmt.Sprintf("symlink target differs (%q vs %q)", entry.Link, link), warnings
		}
		return "", warnings
	case manifestFile:
		if !dfi.Mode().IsRegular() {
			return "destination is not a regular file", warnings
		}
		if dfi.Size() != entry.ID.Size {
			return fmt.Sprintf("size differs (%d vs %d)", entry.ID.Size, dfi.Size()), warnings
		}
		if dfi.ModTime().Unix() != entry.ID.MtimeNs/1_000_000_000 {
			return "modification time differs", warnings
		}
		_, hashThis := opts.HashRel[entry.Rel]
		if opts.HashAll || hashThis {
			if reason := compareContentHash(srcPath, dstPath, entry); reason != "" {
				return reason, warnings
			}
		}
	}

	// Content-bearing metadata: xattrs (including POSIX ACLs) must match.
	dstXattrs, err := readXattrs(dstPath)
	if err != nil {
		return "unable to read destination extended attributes: " + err.Error(), warnings
	}
	if diffs := missingOrDifferentXattrs(entry.Xattrs, dstXattrs); len(diffs) > 0 {
		return "extended attributes/ACLs differ: " + strings.Join(diffs, ", "), warnings
	}

	// Ownership and permission bits: warnings only.
	if entry.ID.Mode.Perm() != dstID.Mode.Perm() {
		warnings = append(warnings, fmt.Sprintf("%s: permissions differ (%s vs %s)", dstPath, entry.ID.Mode.Perm(), dstID.Mode.Perm()))
	}
	if entry.ID.Uid != dstID.Uid || entry.ID.Gid != dstID.Gid {
		warnings = append(warnings, fmt.Sprintf("%s: owner differs (%d:%d vs %d:%d)", dstPath, entry.ID.Uid, entry.ID.Gid, dstID.Uid, dstID.Gid))
	}
	return "", warnings
}

// compareContentHash hashes both files and re-checks the source identity
// afterwards so a change during hashing cannot be mistaken for a match.
func compareContentHash(srcPath, dstPath string, entry manifestEntry) string {
	srcSum, err := sha256File(srcPath)
	if err != nil {
		return "unable to hash source: " + err.Error()
	}
	dstSum, err := sha256File(dstPath)
	if err != nil {
		return "unable to hash destination: " + err.Error()
	}
	if reason := sourceIdentityChanged(srcPath, entry); reason != "" {
		return "changed while hashing (" + reason + ")"
	}
	if srcSum != dstSum {
		return "content differs from destination (SHA-256)"
	}
	return ""
}

var sha256FileHook func(path string) (string, error)

func sha256File(path string) (string, error) {
	if sha256FileHook != nil {
		return sha256FileHook(path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// sourceIdentityChanged compares the current source entry with its manifest
// record exactly (device, inode, type, size, mtime and ctime).
func sourceIdentityChanged(srcPath string, entry manifestEntry) string {
	fi, err := os.Lstat(srcPath)
	if err != nil {
		return "no longer inspectable: " + err.Error()
	}
	id, err := identityOf(fi)
	if err != nil {
		return "no longer inspectable: " + err.Error()
	}
	if !entry.ID.sameObjectUnchanged(id) {
		return "identity, size or timestamps changed"
	}
	if entry.Kind == manifestSymlink {
		link, err := os.Readlink(srcPath)
		if err != nil || link != entry.Link {
			return "symlink target changed"
		}
	}
	return ""
}

func revalidateManifestEntry(srcRoot, dstRoot string, entry manifestEntry) string {
	srcPath := filepath.Join(srcRoot, entry.Rel)
	if reason := sourceIdentityChanged(srcPath, entry); reason != "" {
		return "source changed before deletion: " + reason
	}
	dfi, err := os.Lstat(filepath.Join(dstRoot, entry.Rel))
	if err != nil {
		return "destination changed before deletion: " + err.Error()
	}
	switch entry.Kind {
	case manifestDir:
		if !dfi.IsDir() {
			return "destination changed before deletion: no longer a directory"
		}
	case manifestSymlink:
		if dfi.Mode()&os.ModeSymlink == 0 {
			return "destination changed before deletion: no longer a symlink"
		}
	case manifestFile:
		if !dfi.Mode().IsRegular() || dfi.Size() != entry.ID.Size || dfi.ModTime().Unix() != entry.ID.MtimeNs/1_000_000_000 {
			return "destination changed before deletion"
		}
	}
	return ""
}

func unexpectedRemainingEntries(srcRoot, entry string, manifest []manifestEntry) []retainedEntry {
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
	return errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST)
}
