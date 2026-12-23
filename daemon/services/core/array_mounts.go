package core

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/ini.v1"

	"unbalance/daemon/domain"
)

// A data disk can report DISK_OK while its filesystem is not mounted. If a
// /mnt/diskN folder exists anyway (for example recreated by a container), it is
// only a folder on Unraid's RAM root filesystem: it looks like it has free
// space, and media moved there is lost at the next reboot. The array gate
// therefore requires every assigned data disk to be mounted from its own array
// device, according to the kernel's mount list. Folder existence is never
// considered.

// mountInfoPath and arrayMountRoot are variables only so tests can replace them.
var (
	mountInfoPath  = "/proc/self/mountinfo"
	arrayMountRoot = "/mnt"
)

var dataDiskName = regexp.MustCompile(`^disk([1-9][0-9]*)$`)

// arrayHealthIssues returns every reason the array's disks are not fit for
// real Auto Gather work: disk status first, then data-disk mounts.
func arrayHealthIssues(file *ini.File) []string {
	issues := arrayDiskIssuesFromIni(file)
	if file == nil {
		return issues
	}
	mountInfo, err := os.ReadFile(mountInfoPath)
	if err != nil {
		return append(issues, fmt.Sprintf("data disk mounts cannot be verified: %s", err))
	}
	return append(issues, dataDiskMountIssues(file, string(mountInfo))...)
}

// dataDiskMountIssues names each assigned data disk that is not verifiably
// mounted at /mnt/diskN from its own array device. Only the exact status
// DISK_NP (an empty slot) is ignored.
func dataDiskMountIssues(file *ini.File, mountInfo string) []string {
	mounts := parseMountInfo(mountInfo)
	issues := make([]string, 0)
	for _, section := range file.Sections() {
		name := section.Key("name").String()
		if name == "" || section.Key("type").String() != "Data" || section.Key("status").String() == "DISK_NP" {
			continue
		}
		path := filepath.Join(arrayMountRoot, name)
		found := mounts[path]
		switch {
		case len(found) == 0:
			issues = append(issues, fmt.Sprintf("%s: not mounted at %s", name, path))
		case len(found) > 1:
			issues = append(issues, fmt.Sprintf("%s: %s has more than one mount; the disk cannot be verified", name, path))
		case !isArrayDiskMount(name, found[0]):
			issues = append(issues, fmt.Sprintf("%s: %s is not this array disk (mounted from %s, type %s)", name, path, found[0].Source, found[0].FsType))
		}
	}
	return issues
}

// isArrayDiskMount reports whether m is the whole filesystem of array disk
// name. Unraid mounts disk N from /dev/mdNp1 (/dev/mdN before 6.12), or the
// same name under /dev/mapper when encrypted. A ZFS array disk is a pool named
// after the disk.
func isArrayDiskMount(name string, m domain.MountIdentity) bool {
	match := dataDiskName.FindStringSubmatch(name)
	if match == nil || m.Root != "/" {
		return false
	}
	if m.FsType == "zfs" {
		return m.Source == name
	}
	device := strings.TrimPrefix(strings.TrimPrefix(m.Source, "/dev/"), "mapper/")
	return strings.HasPrefix(m.Source, "/dev/") && (device == "md"+match[1] || device == "md"+match[1]+"p1")
}

// parseMountInfo indexes /proc/self/mountinfo by mount point. Lines without
// the fields needed to identify a mount are skipped, so a disk described only
// by such a line counts as not mounted. See proc_pid_mountinfo(5):
//
//	id parent major:minor root mountpoint options [optional...] - type source options
func parseMountInfo(mountInfo string) map[string][]domain.MountIdentity {
	mounts := map[string][]domain.MountIdentity{}
	for _, line := range strings.Split(mountInfo, "\n") {
		before, after, ok := strings.Cut(line, " - ")
		left, right := strings.Fields(before), strings.Fields(after)
		if !ok || len(left) < 6 || len(right) < 2 {
			continue
		}
		mounts[left[4]] = append(mounts[left[4]], domain.MountIdentity{
			ID: left[0], Device: left[2], Root: left[3], FsType: right[0], Source: right[1],
		})
	}
	return mounts
}
