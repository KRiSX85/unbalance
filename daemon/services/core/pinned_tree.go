//go:build linux || darwin

package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// pinnedTree gives root-confined, descriptor-relative access below one disk
// root. Every directory is opened one component at a time from the root with
// O_NOFOLLOW, so a symlink anywhere in the path is refused, and each opened
// directory must be on the root's device (a nested mount is refused). Once
// pinned, a directory is used through its descriptor: later renames or
// symlink swaps of its ancestors cannot redirect operations elsewhere.
//
// Pinning does NOT make operations on a final name atomic: unlinkat removes
// whatever currently has that name inside the pinned directory. Callers
// re-check identities immediately before acting and use a no-overwrite
// quarantine rename for deletion (see verified_delete.go).
type pinnedTree struct {
	root   string
	rootID fileIdentity
	dirs   map[string]*pinnedDir
	// expect, when set, requires a pinned directory to be a specific object
	// (the source inventory), so a replaced directory is refused.
	expect map[string]fileIdentity
}

type pinnedDir struct {
	rel string
	fd  int
	id  fileIdentity
}

var errCrossesMount = errors.New("crosses a mount boundary")

// pinnedIdentityHook lets tests rewrite an identity (for example its device,
// to simulate a nested mount). Tests only.
var pinnedIdentityHook func(path string, id fileIdentity) fileIdentity

func openPinnedTree(root string) (*pinnedTree, error) {
	root = filepath.Clean(root)
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: root, Err: err}
	}
	id, err := fstatIdentity(fd)
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	t := &pinnedTree{root: root, rootID: id, dirs: map[string]*pinnedDir{}}
	t.dirs["."] = &pinnedDir{rel: ".", fd: fd, id: id}
	return t, nil
}

func (t *pinnedTree) close() {
	if t == nil {
		return
	}
	for _, d := range t.dirs {
		unix.Close(d.fd)
	}
	t.dirs = nil
}

func (t *pinnedTree) path(rel string) string {
	return filepath.Join(t.root, rel)
}

func (t *pinnedTree) adjust(rel string, id fileIdentity) fileIdentity {
	if pinnedIdentityHook != nil {
		return pinnedIdentityHook(t.path(rel), id)
	}
	return id
}

func cleanTreeRel(rel string) (string, error) {
	rel = filepath.Clean(rel)
	if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes root: %s", rel)
	}
	return rel, nil
}

// dir pins the directory rel (relative to the root).
func (t *pinnedTree) dir(rel string) (*pinnedDir, error) {
	rel, err := cleanTreeRel(rel)
	if err != nil {
		return nil, err
	}
	if d, ok := t.dirs[rel]; ok {
		return d, nil
	}
	parent, err := t.dir(filepath.Dir(rel))
	if err != nil {
		return nil, err
	}
	fd, err := unix.Openat(parent.fd, filepath.Base(rel), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return nil, fmt.Errorf("%s is a symlink or not a directory", t.path(rel))
		}
		return nil, &fs.PathError{Op: "open", Path: t.path(rel), Err: err}
	}
	id, err := fstatIdentity(fd)
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	id = t.adjust(rel, id)
	if id.Dev != t.rootID.Dev {
		unix.Close(fd)
		return nil, fmt.Errorf("%s %w", t.path(rel), errCrossesMount)
	}
	if want, ok := t.expect[rel]; ok && (want.Dev != id.Dev || want.Ino != id.Ino) {
		unix.Close(fd)
		return nil, fmt.Errorf("%s was replaced since the inventory", t.path(rel))
	}
	d := &pinnedDir{rel: rel, fd: fd, id: id}
	t.dirs[rel] = d
	return d, nil
}

// statAt returns the identity of rel's final component without following it.
func (t *pinnedTree) statAt(rel string) (fileIdentity, error) {
	parent, err := t.dir(filepath.Dir(rel))
	if err != nil {
		return fileIdentity{}, err
	}
	return t.statIn(parent, filepath.Base(rel), rel)
}

func (t *pinnedTree) statIn(parent *pinnedDir, name, rel string) (fileIdentity, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(parent.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fileIdentity{}, &fs.PathError{Op: "lstat", Path: filepath.Join(t.path(parent.rel), name), Err: err}
	}
	return t.adjust(rel, identityFromStat(&st)), nil
}

// linked confirms that every pinned directory from rel up to the root is
// still the entry of that name in its pinned parent (not moved or replaced).
func (t *pinnedTree) linked(rel string) error {
	rel, err := cleanTreeRel(rel)
	if err != nil {
		return err
	}
	for ; rel != "."; rel = filepath.Dir(rel) {
		d, ok := t.dirs[rel]
		if !ok {
			continue
		}
		parent, ok := t.dirs[filepath.Dir(rel)]
		if !ok {
			return fmt.Errorf("%s: parent folder is not pinned", t.path(rel))
		}
		id, err := t.statIn(parent, filepath.Base(rel), rel)
		if err != nil {
			return fmt.Errorf("folder %s is no longer present: %w", t.path(rel), err)
		}
		if id.Dev != d.id.Dev || id.Ino != d.id.Ino {
			return fmt.Errorf("folder %s was moved or replaced", t.path(rel))
		}
	}
	return nil
}

// fdPathHook replaces the kernel path lookup in tests.
var fdPathHook func(fd int) (string, error)

// currentPath returns the current path of a pinned directory when it can be
// established reliably: either it is still linked at its original path, or
// the kernel-reported path of its descriptor resolves to the same object.
// Otherwise ok is false and callers must say the location is unknown.
func (t *pinnedTree) currentPath(d *pinnedDir) (string, bool) {
	if t.linked(d.rel) == nil {
		return t.path(d.rel), true
	}
	resolve := fdPath
	if fdPathHook != nil {
		resolve = fdPathHook
	}
	candidate, err := resolve(d.fd)
	if err != nil || !filepath.IsAbs(candidate) {
		return "", false
	}
	fi, err := os.Lstat(candidate)
	if err != nil || !fi.IsDir() {
		return "", false
	}
	id, err := identityOf(fi)
	if err != nil || id.Dev != d.id.Dev || id.Ino != d.id.Ino {
		return "", false
	}
	// Report it under the root's own spelling when it is inside the root
	// (the kernel returns the canonical path, e.g. without symlinked parents).
	if resolvedRoot, err := filepath.EvalSymlinks(t.root); err == nil && pathIsInside(resolvedRoot, candidate) {
		if rel, err := filepath.Rel(resolvedRoot, candidate); err == nil {
			return filepath.Join(t.root, rel), true
		}
	}
	return candidate, true
}

// openFile opens rel read-only without following a final symlink. O_NONBLOCK
// prevents a swapped-in FIFO from blocking; it does not affect regular files.
func (t *pinnedTree) openFile(rel string) (*os.File, error) {
	parent, err := t.dir(filepath.Dir(rel))
	if err != nil {
		return nil, err
	}
	fd, err := unix.Openat(parent.fd, filepath.Base(rel), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: t.path(rel), Err: err}
	}
	return os.NewFile(uintptr(fd), t.path(rel)), nil
}

func (t *pinnedTree) readlinkAt(rel string) (string, error) {
	parent, err := t.dir(filepath.Dir(rel))
	if err != nil {
		return "", err
	}
	return t.readlinkIn(parent, filepath.Base(rel))
}

func (t *pinnedTree) readlinkIn(parent *pinnedDir, name string) (string, error) {
	for size := 256; ; size *= 2 {
		buf := make([]byte, size)
		n, err := unix.Readlinkat(parent.fd, name, buf)
		if err != nil {
			return "", &fs.PathError{Op: "readlink", Path: filepath.Join(t.path(parent.rel), name), Err: err}
		}
		if n < size {
			return string(buf[:n]), nil
		}
	}
}

// fsyncDir fsyncs a pinned directory through its descriptor.
func (t *pinnedTree) fsyncDir(rel string) error {
	d, err := t.dir(rel)
	if err != nil {
		return err
	}
	if destinationSyncHook != nil {
		if err := destinationSyncHook(t.path(d.rel)); err != nil {
			return err
		}
	}
	return unix.Fsync(d.fd)
}

func fstatIdentity(fd int) (fileIdentity, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fileIdentity{}, err
	}
	return identityFromStat(&st), nil
}

func identityFromStat(st *unix.Stat_t) fileIdentity {
	return fileIdentity{
		Dev:     uint64(st.Dev),
		Ino:     uint64(st.Ino),
		Size:    st.Size,
		MtimeNs: int64(st.Mtim.Sec)*1_000_000_000 + int64(st.Mtim.Nsec),
		CtimeNs: int64(st.Ctim.Sec)*1_000_000_000 + int64(st.Ctim.Nsec),
		Nlink:   uint64(st.Nlink),
		Mode:    fileModeFromUnix(uint32(st.Mode)),
		Uid:     st.Uid,
		Gid:     st.Gid,
	}
}

func fileModeFromUnix(mode uint32) os.FileMode {
	m := os.FileMode(mode & 0o777)
	switch mode & unix.S_IFMT {
	case unix.S_IFDIR:
		m |= os.ModeDir
	case unix.S_IFLNK:
		m |= os.ModeSymlink
	case unix.S_IFIFO:
		m |= os.ModeNamedPipe
	case unix.S_IFSOCK:
		m |= os.ModeSocket
	case unix.S_IFCHR:
		m |= os.ModeDevice | os.ModeCharDevice
	case unix.S_IFBLK:
		m |= os.ModeDevice
	}
	if mode&unix.S_ISUID != 0 {
		m |= os.ModeSetuid
	}
	if mode&unix.S_ISGID != 0 {
		m |= os.ModeSetgid
	}
	if mode&unix.S_ISVTX != 0 {
		m |= os.ModeSticky
	}
	return m
}

// readXattrsFd reads all extended attributes through an open descriptor.
func readXattrsFd(fd int) (map[string][]byte, error) {
	out := map[string][]byte{}
	size, err := unix.Flistxattr(fd, nil)
	if err != nil {
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
			return out, nil
		}
		return nil, err
	}
	if size == 0 {
		return out, nil
	}
	buf := make([]byte, size)
	size, err = unix.Flistxattr(fd, buf)
	if err != nil {
		return nil, err
	}
	for _, name := range strings.Split(string(buf[:size]), "\x00") {
		if name == "" {
			continue
		}
		vsize, err := unix.Fgetxattr(fd, name, nil)
		if err != nil {
			return nil, fmt.Errorf("read xattr %s: %w", name, err)
		}
		value := make([]byte, vsize)
		if vsize > 0 {
			vsize, err = unix.Fgetxattr(fd, name, value)
			if err != nil {
				return nil, fmt.Errorf("read xattr %s: %w", name, err)
			}
			value = value[:vsize]
		}
		out[name] = value
	}
	return out, nil
}
