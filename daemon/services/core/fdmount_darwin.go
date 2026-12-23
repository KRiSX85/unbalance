//go:build darwin

package core

import "errors"

// readFdMountID is unavailable on darwin, which is supported for developer
// tests only; real Auto Gather transfers fail closed there.
func readFdMountID(int) (string, error) {
	return "", errors.New("mount identity is only available on Linux")
}
