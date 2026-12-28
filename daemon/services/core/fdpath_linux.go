//go:build linux

package core

import (
	"fmt"
	"os"
)

// fdPath asks the kernel for a directory descriptor's current path. The
// caller must confirm the answer (it is a hint, not proof).
func fdPath(fd int) (string, error) {
	return os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
}
