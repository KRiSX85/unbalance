//go:build darwin

package core

import (
	"fmt"
	"os"
	"syscall"
)

// Darwin support exists so the safety tests run on developer Macs; Unraid is Linux.
func fillPlatformIdentity(fi os.FileInfo, id *fileIdentity) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return fmt.Errorf("no stat data for %s", fi.Name())
	}
	id.Dev = uint64(st.Dev)
	id.Ino = uint64(st.Ino)
	id.Nlink = uint64(st.Nlink)
	id.Uid = st.Uid
	id.Gid = st.Gid
	id.CtimeNs = st.Ctimespec.Sec*1_000_000_000 + st.Ctimespec.Nsec
	return nil
}
