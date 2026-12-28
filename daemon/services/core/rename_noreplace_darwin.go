//go:build darwin

package core

import "golang.org/x/sys/unix"

// renameNoReplace renames within one directory without ever replacing an
// existing entry (darwin is supported for developer tests only).
func renameNoReplace(dirfd int, from, to string) error {
	return unix.RenameatxNp(dirfd, from, dirfd, to, unix.RENAME_EXCL)
}
