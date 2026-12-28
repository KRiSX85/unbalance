//go:build linux

package core

import "golang.org/x/sys/unix"

// renameNoReplace renames within one directory without ever replacing an
// existing entry. A filesystem without RENAME_NOREPLACE fails the call
// (fail closed: nothing is deleted).
func renameNoReplace(dirfd int, from, to string) error {
	return unix.Renameat2(dirfd, from, dirfd, to, unix.RENAME_NOREPLACE)
}
