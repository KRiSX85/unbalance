//go:build darwin

package core

import (
	"bytes"
	"unsafe"

	"golang.org/x/sys/unix"
)

// fdPath asks the kernel for a directory descriptor's current path
// (fcntl F_GETPATH). The caller must confirm the answer.
func fdPath(fd int) (string, error) {
	var buf [unix.PathMax]byte
	_, _, errno := unix.Syscall(unix.SYS_FCNTL, uintptr(fd), unix.F_GETPATH, uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return "", errno
	}
	if i := bytes.IndexByte(buf[:], 0); i >= 0 {
		return string(buf[:i]), nil
	}
	return string(buf[:]), nil
}
