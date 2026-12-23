package core

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"unbalance/daemon/domain"
)

// Destination mount identity for real Auto Gather transfers.
//
// The array gate proves the disks are mounted before a show starts, but a show
// can need several rsync commands. If the destination disk were unmounted in
// between, /mnt/diskN could be a plain folder on the RAM root filesystem: rsync
// would fill it, the content would verify, and deleting the source would leave
// the only copy in memory.
//
// So the exact mount is recorded when the show's commands are created and
// checked against the kernel's current state immediately before each rsync,
// when verified deletion opens the destination, and at every destination check
// up to each unlink. Any difference, or any failure to establish it, keeps the
// source. Remounting the same disk also counts as a change.

// fdMountID is replaced in tests.
var fdMountID = readFdMountID

// destinationMount returns the identity of the array-disk mount that path
// currently resolves to. It fails unless path is /mnt/diskN, exactly one mount
// is listed there, it is disk N's own array device, and opening path really
// reaches that mount (so a mount hidden beneath another is not accepted).
func destinationMount(path string) (domain.MountIdentity, error) {
	none := domain.MountIdentity{}
	path = filepath.Clean(path)
	name := filepath.Base(path)
	if path != filepath.Join(arrayMountRoot, name) {
		return none, fmt.Errorf("%s is not an array disk path", path)
	}

	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return none, fmt.Errorf("unable to open %s: %w", path, err)
	}
	defer unix.Close(fd)
	id, err := fdMountID(fd)
	if err != nil {
		return none, fmt.Errorf("unable to identify the mount of %s: %w", path, err)
	}

	mountInfo, err := os.ReadFile(mountInfoPath)
	if err != nil {
		return none, fmt.Errorf("unable to read the mount list: %w", err)
	}
	found := parseMountInfo(string(mountInfo))[path]
	switch {
	case len(found) == 0:
		return none, fmt.Errorf("%s is not mounted", path)
	case len(found) > 1:
		return none, fmt.Errorf("%s has more than one mount", path)
	case !isArrayDiskMount(name, found[0]):
		return none, fmt.Errorf("%s is not this array disk (mounted from %s, type %s)", path, found[0].Source, found[0].FsType)
	case found[0].ID != id:
		return none, fmt.Errorf("%s resolves to mount %s, not the listed mount %s", path, id, found[0].ID)
	}
	return found[0], nil
}

// admitDestinationMount records the destination's current mount on every
// command of a real Auto Gather operation. The operation must not run if it
// cannot be established.
func admitDestinationMount(operation *domain.Operation, targetPath string) error {
	admitted, err := destinationMount(targetPath)
	if err != nil {
		return err
	}
	for _, command := range operation.Commands {
		command.DstMount = &admitted
	}
	return nil
}

// destinationMountProblem returns "" when command may transfer now. Manual
// operations carry no admitted mount and are unaffected; a real Auto Gather
// command without one is refused.
func (c *Core) destinationMountProblem(command *domain.Command) string {
	if command.DstMount != nil {
		return admittedMountChanged(command.Dst, *command.DstMount)
	}
	if c.autoGatherRealExec {
		return "the destination disk mount was not admitted for this transfer"
	}
	return ""
}

// admittedMountChanged returns "" when path is still exactly the admitted
// mount, otherwise the reason it is not.
func admittedMountChanged(path string, admitted domain.MountIdentity) string {
	current, err := destinationMount(path)
	if err != nil {
		return "the destination disk admitted for this transfer cannot be confirmed: " + err.Error()
	}
	if current != admitted {
		return fmt.Sprintf("the destination disk was remounted or replaced since this transfer was admitted (mount %s %s %s, was mount %s %s %s)",
			current.ID, current.Device, current.Source, admitted.ID, admitted.Device, admitted.Source)
	}
	return ""
}
