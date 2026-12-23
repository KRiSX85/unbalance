//go:build linux

package core

import (
	"fmt"
	"os"
	"strings"
)

// readFdMountID returns the kernel mount ID that an open descriptor belongs
// to (the same ID as the first field of /proc/self/mountinfo).
func readFdMountID(fd int) (string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, "mnt_id:"); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value), nil
		}
	}
	return "", fmt.Errorf("no mount ID reported for descriptor %d", fd)
}
