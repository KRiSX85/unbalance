package core

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sort"

	"golang.org/x/sys/unix"
)

// fileIdentity captures what is needed to prove a source entry is the same
// object, unmodified, between inventory and deletion. ctime changes on any
// content or metadata write, so it catches same-second, same-size rewrites
// that size+mtime alone would miss.
type fileIdentity struct {
	Dev     uint64
	Ino     uint64
	Size    int64
	MtimeNs int64
	CtimeNs int64
	Nlink   uint64
	Mode    os.FileMode
	Uid     uint32
	Gid     uint32
}

func identityOf(fi os.FileInfo) (fileIdentity, error) {
	id := fileIdentity{
		Size:    fi.Size(),
		MtimeNs: fi.ModTime().UnixNano(),
		Mode:    fi.Mode(),
	}
	if err := fillPlatformIdentity(fi, &id); err != nil {
		return fileIdentity{}, err
	}
	return id, nil
}

// sameObjectUnchanged is the exact identity test used before every unlink.
func (a fileIdentity) sameObjectUnchanged(b fileIdentity) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Size == b.Size &&
		a.MtimeNs == b.MtimeNs && a.CtimeNs == b.CtimeNs && a.Mode.Type() == b.Mode.Type()
}

// readXattrs returns all extended attributes of path without following a
// final symlink. ACLs are stored as system.posix_acl_* xattrs on Linux and are
// therefore included. Filesystems without xattr support return an empty map.
func readXattrs(path string) (map[string][]byte, error) {
	out := map[string][]byte{}
	size, err := unix.Llistxattr(path, nil)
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
	size, err = unix.Llistxattr(path, buf)
	if err != nil {
		return nil, err
	}
	for _, name := range bytes.Split(buf[:size], []byte{0}) {
		if len(name) == 0 {
			continue
		}
		attr := string(name)
		vsize, err := unix.Lgetxattr(path, attr, nil)
		if err != nil {
			return nil, fmt.Errorf("read xattr %s: %w", attr, err)
		}
		value := make([]byte, vsize)
		if vsize > 0 {
			vsize, err = unix.Lgetxattr(path, attr, value)
			if err != nil {
				return nil, fmt.Errorf("read xattr %s: %w", attr, err)
			}
			value = value[:vsize]
		}
		out[attr] = value
	}
	return out, nil
}

// missingOrDifferentXattrs lists source xattrs absent from, or different at,
// the destination. Extra destination xattrs are allowed.
func missingOrDifferentXattrs(src, dst map[string][]byte) []string {
	diffs := make([]string, 0)
	for name, value := range src {
		got, ok := dst[name]
		if !ok {
			diffs = append(diffs, name+" missing")
			continue
		}
		if !bytes.Equal(value, got) {
			diffs = append(diffs, name+" differs")
		}
	}
	sort.Strings(diffs)
	return diffs
}
