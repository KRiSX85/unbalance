package core

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"unbalance/daemon/domain"
)

// Content verification for verified source deletion.
//
// Every regular file is verified by content before its source is deleted,
// whether rsync copied it or it already existed at the destination. All
// access goes through pinned, root-confined directory descriptors.
//
// Per destination file, in this order:
//
//  1. idL: identity of the name inside its pinned directory (no following).
//     The destination must be on the destination root's device and must not
//     be the source object itself.
//  2. Open it relative to the pinned directory; id0 (fstat) must equal idL.
//     id0 is the identity that will be accepted.
//  3. SHA-256 both sides concurrently (source opened the same way and
//     required to match its inventory identity), polling Stop per chunk.
//  4. Read extended attributes through the descriptor.
//  5. fsync the destination file. Every byte hashed was in the file before
//     the fsync call, so all of it is on stable storage once fsync returns.
//  6. id1 (fstat) must equal id0 exactly, and the name must still resolve to
//     id0 in its pinned directory. Any write after step 2 changes ctime, so a
//     newer, unsynced or different version is never accepted.
//  7. The source must still match its inventory identity.
//
// After all files: every destination directory is fsynced through its pinned
// descriptor and must still be linked under its name. The pre-delete pass and
// the check before each removal compare destination identities with id0.
//
// Limitations (documented, not solved here):
//   - Change detection relies on ctime/mtime moving. With coarse kernel
//     timestamps, a same-size write within the same clock tick as id0 may not
//     change them. Writes through an existing shared memory mapping can update
//     them lazily.
//   - fsync proves only what the filesystem and device report; a drive that
//     acknowledges a flush it did not perform is not detected (parity checks
//     cover later corruption).
//   - Hashing may be served from the page cache: the hash proves the bytes
//     the kernel holds for the file, which fsync has written, not a re-read
//     from the platters. Cache eviction is deliberately not relied upon.

var errVerificationCancelled = errors.New("verification stopped by the user")

// errHashAborted stops one side's hashing when the other side has failed,
// so a read error on one disk does not cost a full read of the other.
var errHashAborted = errors.New("hashing aborted: the other side failed")

// hashChunkSize bounds how much is read between Stop checks.
var hashChunkSize = 4 << 20

// contentHashHook runs before each chunk is read (side is "source" or
// "destination"); a returned error fails that hash. Tests only. It may be
// called concurrently from the source and destination hashing goroutines.
var contentHashHook func(side, path string, chunk int) error

// destinationSyncHook runs before each destination fsync (files and
// directories); a returned error is treated as a sync failure. Tests only.
var destinationSyncHook func(path string) error

type inodeVersion struct {
	Dev, Ino               uint64
	Size, MtimeNs, CtimeNs int64
}

func versionOf(id fileIdentity) inodeVersion {
	return inodeVersion{Dev: id.Dev, Ino: id.Ino, Size: id.Size, MtimeNs: id.MtimeNs, CtimeNs: id.CtimeNs}
}

type contentVerifier struct {
	src, dst *pinnedTree
	dstMount *domain.MountIdentity // admitted destination mount, or nil
	cancel   func() bool
	// srcHashes lets hardlinked source names (one inode) be hashed once.
	srcHashes map[inodeVersion]string
	// dstIDs is the accepted identity of each destination file or symlink.
	dstIDs map[string]fileIdentity
	err    error
}

func (v *contentVerifier) cancelled() bool {
	if errors.Is(v.err, errVerificationCancelled) {
		return true
	}
	if v.cancel != nil && v.cancel() {
		v.err = errVerificationCancelled
		return true
	}
	return false
}

func describePinError(err error) string {
	if errors.Is(err, os.ErrNotExist) {
		return "missing at destination"
	}
	return "destination path unsafe: " + err.Error()
}

// verifyEntry checks one manifest entry against the destination. When
// hashContent is false (the item is already retained) regular files get the
// metadata checks only.
func (v *contentVerifier) verifyEntry(entry manifestEntry, hashContent bool) (string, []string) {
	warnings := make([]string, 0)
	dstPath := v.dst.path(entry.Rel)

	if entry.Kind == manifestSpecial {
		return "special file is never deleted", warnings
	}

	var dstID fileIdentity
	var dstXattrs map[string][]byte
	switch entry.Kind {
	case manifestDir:
		d, err := v.dst.dir(entry.Rel)
		if err != nil {
			return describePinError(err), warnings
		}
		dstID = d.id
		x, err := readXattrsFd(d.fd)
		if err != nil {
			return "unable to read destination extended attributes: " + err.Error(), warnings
		}
		dstXattrs = x
	case manifestSymlink:
		if _, err := v.dst.dir(filepath.Dir(entry.Rel)); err != nil {
			return describePinError(err), warnings
		}
		id, err := v.dst.statAt(entry.Rel)
		if err != nil {
			return describePinError(err), warnings
		}
		if id.Mode&os.ModeSymlink == 0 {
			return "destination is not a symlink", warnings
		}
		link, err := v.dst.readlinkAt(entry.Rel)
		if err != nil {
			return "unable to read destination symlink: " + err.Error(), warnings
		}
		if link != entry.Link {
			return fmt.Sprintf("symlink target differs (%q vs %q)", entry.Link, link), warnings
		}
		v.dstIDs[entry.Rel] = id
		return "", warnings
	case manifestFile:
		if _, err := v.dst.dir(filepath.Dir(entry.Rel)); err != nil {
			return describePinError(err), warnings
		}
		idL, err := v.dst.statAt(entry.Rel)
		if err != nil {
			return describePinError(err), warnings
		}
		if !idL.Mode.IsRegular() {
			return "destination is not a regular file", warnings
		}
		if idL.Size != entry.ID.Size {
			return fmt.Sprintf("size differs (%d vs %d)", entry.ID.Size, idL.Size), warnings
		}
		if idL.MtimeNs/1_000_000_000 != entry.ID.MtimeNs/1_000_000_000 {
			return "modification time differs", warnings
		}
		if !hashContent {
			return "", warnings
		}
		reason, accepted, x := v.verifyFileContent(entry, idL)
		if reason != "" {
			return reason, warnings
		}
		v.dstIDs[entry.Rel] = accepted
		dstID = accepted
		dstXattrs = x
	}

	// Content-bearing metadata: xattrs (including POSIX ACLs) must match.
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

// verifyFileContent implements steps 1-7 above. It returns the accepted
// destination identity (id0) and the destination's extended attributes.
func (v *contentVerifier) verifyFileContent(entry manifestEntry, idL fileIdentity) (string, fileIdentity, map[string][]byte) {
	none := fileIdentity{}
	if idL.Dev != v.dst.rootID.Dev {
		return "destination " + errCrossesMount.Error(), none, nil
	}
	if idL.Dev == entry.ID.Dev && idL.Ino == entry.ID.Ino {
		return "destination is the source file itself", none, nil
	}
	dstPath := v.dst.path(entry.Rel)
	dst, err := v.dst.openFile(entry.Rel)
	if err != nil {
		return "unable to open destination: " + err.Error(), none, nil
	}
	defer dst.Close()
	id0, err := fdIdentity(dst)
	if err != nil {
		return "unable to inspect destination: " + err.Error(), none, nil
	}
	id0 = v.dst.adjust(entry.Rel, id0)
	if !idL.sameObjectUnchanged(id0) {
		return "destination changed during verification", none, nil
	}

	// Hash both sides concurrently; a hardlinked source inode already hashed
	// at this exact version is reused.
	key := versionOf(entry.ID)
	srcSum, cached := "", false
	if entry.ID.Nlink > 1 {
		srcSum, cached = v.srcHashes[key]
	}
	var aborted atomic.Bool
	stop := func() error {
		if v.cancel != nil && v.cancel() {
			return errVerificationCancelled
		}
		if aborted.Load() {
			return errHashAborted
		}
		return nil
	}
	var srcErr error
	var wg sync.WaitGroup
	if !cached {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srcSum, srcErr = v.hashSource(entry, stop)
			if srcErr != nil {
				aborted.Store(true)
			}
		}()
	}
	dstSum, dstErr := hashOpenFile(dst, "destination", dstPath, id0.Size, stop)
	if dstErr != nil {
		aborted.Store(true)
	}
	wg.Wait()

	if errors.Is(srcErr, errVerificationCancelled) || errors.Is(dstErr, errVerificationCancelled) {
		v.err = errVerificationCancelled
		return errVerificationCancelled.Error(), none, nil
	}
	// Report the side that actually failed, not the one aborted because of it.
	if srcErr != nil && !errors.Is(srcErr, errHashAborted) {
		return "unable to hash source: " + srcErr.Error(), none, nil
	}
	if dstErr != nil && !errors.Is(dstErr, errHashAborted) {
		return "unable to hash destination: " + dstErr.Error(), none, nil
	}
	if srcErr != nil || dstErr != nil {
		return "unable to hash: " + errors.Join(srcErr, dstErr).Error(), none, nil
	}

	xattrs, err := readXattrsFd(int(dst.Fd()))
	if err != nil {
		return "unable to read destination extended attributes: " + err.Error(), none, nil
	}

	callVerifiedDeleteHook("before-file-sync", entry.Rel)
	if err := syncFile(dst, dstPath); err != nil {
		return "unable to sync destination to disk: " + err.Error(), none, nil
	}

	id1, err := fdIdentity(dst)
	if err != nil {
		return "destination changed while hashing or syncing: " + err.Error(), none, nil
	}
	if !id0.sameObjectUnchanged(v.dst.adjust(entry.Rel, id1)) {
		return "destination changed while hashing or syncing", none, nil
	}
	idN, err := v.dst.statAt(entry.Rel)
	if err != nil || !id0.sameObjectUnchanged(idN) {
		return "destination changed while hashing or syncing (no longer linked under its name)", none, nil
	}
	if reason := v.sourceChanged(entry); reason != "" {
		return "source changed while hashing (" + reason + ")", none, nil
	}
	if srcSum != dstSum {
		return "content differs from destination (SHA-256)", none, nil
	}
	if entry.ID.Nlink > 1 && !cached {
		v.srcHashes[key] = srcSum
	}
	return "", id0, xattrs
}

// hashSource opens the source through its pinned directory, confirms it is
// the inventory object, and hashes it.
func (v *contentVerifier) hashSource(entry manifestEntry, stop func() error) (string, error) {
	f, err := v.src.openFile(entry.Rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	id, err := fdIdentity(f)
	if err != nil {
		return "", err
	}
	if !entry.ID.sameObjectUnchanged(v.src.adjust(entry.Rel, id)) {
		return "", fmt.Errorf("source changed before hashing")
	}
	return hashOpenFile(f, "source", v.src.path(entry.Rel), entry.ID.Size, stop)
}

// syncDestinationDirs fsyncs every pinned destination directory that holds
// an item entry (the item's own directories and its ancestors up to the
// destination root), deepest first, then confirms each is still linked under
// its name. It returns errVerificationCancelled on Stop.
func (v *contentVerifier) syncDestinationDirs(manifest []manifestEntry) error {
	set := map[string]struct{}{".": {}}
	for _, entry := range manifest {
		if entry.Kind == manifestDir {
			set[entry.Rel] = struct{}{}
		}
		for dir := filepath.Dir(entry.Rel); ; dir = filepath.Dir(dir) {
			set[dir] = struct{}{}
			if dir == "." || dir == string(filepath.Separator) {
				break
			}
		}
	}
	dirs := make([]string, 0, len(set))
	for dir := range set {
		dirs = append(dirs, dir)
	}
	sort.Slice(dirs, func(i, j int) bool {
		if dirs[i] == "." || dirs[j] == "." {
			return dirs[j] == "."
		}
		di, dj := strings.Count(dirs[i], string(filepath.Separator)), strings.Count(dirs[j], string(filepath.Separator))
		if di != dj {
			return di > dj
		}
		return dirs[i] < dirs[j]
	})
	for _, rel := range dirs {
		if v.cancelled() {
			return errVerificationCancelled
		}
		callVerifiedDeleteHook("before-dir-sync", rel)
		if err := v.dst.fsyncDir(rel); err != nil {
			return fmt.Errorf("unable to sync destination directory %s: %s", v.dst.path(rel), err)
		}
	}
	for _, rel := range dirs {
		if err := v.dst.linked(rel); err != nil {
			return fmt.Errorf("destination folder changed after sync: %s", err)
		}
	}
	return nil
}

// sourceChanged compares the current source entry (through its pinned
// directory) with its inventory record exactly.
func (v *contentVerifier) sourceChanged(entry manifestEntry) string {
	id, err := v.src.statAt(entry.Rel)
	if err != nil {
		return "no longer inspectable: " + err.Error()
	}
	if !entry.ID.sameObjectUnchanged(id) {
		return "identity, size or timestamps changed"
	}
	if entry.Kind == manifestSymlink {
		link, err := v.src.readlinkAt(entry.Rel)
		if err != nil || link != entry.Link {
			return "symlink target changed"
		}
	}
	return ""
}

// revalidate is the pre-delete pass: the source must match its inventory and
// each destination file/symlink its accepted identity, exactly, and all
// pinned directories must still be linked under their names.
func (v *contentVerifier) revalidate(entry manifestEntry) string {
	if err := v.src.linked(filepath.Dir(entry.Rel)); err != nil {
		return "source changed before deletion: " + err.Error()
	}
	if reason := v.sourceChanged(entry); reason != "" {
		return "source changed before deletion: " + reason
	}
	if entry.Kind == manifestDir {
		if err := v.dst.linked(entry.Rel); err != nil {
			return "destination changed before deletion: " + err.Error()
		}
		return ""
	}
	if reason := v.destinationChanged(entry); reason != "" {
		return "destination changed before deletion: " + reason
	}
	return ""
}

// destinationMountChanged returns "" when no mount was admitted (manual
// operations), or when the destination path still resolves to the admitted
// mount and the pinned destination root belongs to that same mount.
func (v *contentVerifier) destinationMountChanged() string {
	if v.dstMount == nil {
		return ""
	}
	if reason := admittedMountChanged(v.dst.root, *v.dstMount); reason != "" {
		return reason
	}
	id, err := fdMountID(v.dst.dirs["."].fd)
	if err != nil {
		return "the opened destination disk cannot be identified: " + err.Error()
	}
	if id != v.dstMount.ID {
		return fmt.Sprintf("the opened destination disk is mount %s, not the admitted mount %s", id, v.dstMount.ID)
	}
	return ""
}

// destinationChanged compares a destination file or symlink with its
// accepted identity, through its pinned directory.
func (v *contentVerifier) destinationChanged(entry manifestEntry) string {
	if entry.Kind != manifestFile && entry.Kind != manifestSymlink {
		return ""
	}
	accepted, ok := v.dstIDs[entry.Rel]
	if !ok {
		return "destination was not verified"
	}
	if reason := v.destinationMountChanged(); reason != "" {
		return reason
	}
	if err := v.dst.linked(filepath.Dir(entry.Rel)); err != nil {
		return err.Error()
	}
	id, err := v.dst.statAt(entry.Rel)
	if err != nil {
		return "no longer inspectable: " + err.Error()
	}
	if !accepted.sameObjectUnchanged(id) {
		return "identity, size or timestamps changed"
	}
	return ""
}

func fdIdentity(f *os.File) (fileIdentity, error) {
	fi, err := f.Stat()
	if err != nil {
		return fileIdentity{}, err
	}
	return identityOf(fi)
}

func syncFile(f *os.File, path string) error {
	if destinationSyncHook != nil {
		if err := destinationSyncHook(path); err != nil {
			return err
		}
	}
	return f.Sync()
}

// hashOpenFile hashes f in chunks, polling stop between chunks, and
// requires exactly size bytes to be read.
func hashOpenFile(f *os.File, side, path string, size int64, stop func() error) (string, error) {
	h := sha256.New()
	buf := make([]byte, hashChunkSize)
	var total int64
	for chunk := 0; ; chunk++ {
		if err := stop(); err != nil {
			return "", err
		}
		if contentHashHook != nil {
			if err := contentHashHook(side, path, chunk); err != nil {
				return "", err
			}
		}
		n, err := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
			total += int64(n)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	if total != size {
		return "", fmt.Errorf("read %d bytes, expected %d", total, size)
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}
