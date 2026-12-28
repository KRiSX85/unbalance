package core

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"unbalance/daemon/domain"
)

// destinationPreflight is the shared pre-transfer check for Move operations
// (manual Gather/Scatter and Auto Gather). rsync -a overwrites a destination
// file whose size or mtime differs, so a differing duplicate would silently
// replace the destination's version before any deletion check could run.
type destinationPreflight struct {
	Conflicts []string
	// Source is the identity of every source entry captured BEFORE rsync
	// starts; deletion requires each entry to be unchanged since then.
	Source map[string]fileIdentity
}

func (p destinationPreflight) Summary() string {
	const maxShown = 3
	shown := p.Conflicts
	more := ""
	if len(shown) > maxShown {
		more = fmt.Sprintf(" and %d more", len(shown)-maxShown)
		shown = shown[:maxShown]
	}
	return fmt.Sprintf("destination conflict: %s%s", strings.Join(shown, "; "), more)
}

// preflightDestination walks the source item (never following symlinks) and
// classifies each destination counterpart. It is read-only.
func preflightDestination(command *domain.Command) (destinationPreflight, error) {
	result := destinationPreflight{Source: map[string]fileIdentity{}}
	paths, err := safeCommandPaths(command)
	if err != nil {
		return result, err
	}
	// A quarantine file selected directly (or a path inside a quarantine-named
	// folder) is never an ordinary source item.
	if quarantineComponent(paths.Entry) != "" {
		result.Conflicts = append(result.Conflicts, fmt.Sprintf("%s: selected item is an abandoned quarantine file from an interrupted deletion (or inside one); it is never transferred or deleted automatically", paths.SrcPath))
		return result, nil
	}
	// Abandoned quarantine files from an interrupted deletion must be dealt
	// with by the operator first: never transfer or act on them.
	leftovers, err := findQuarantineLeftovers(paths.SrcRoot, paths.Entry)
	if err != nil {
		return result, err
	}
	for _, path := range leftovers {
		result.Conflicts = append(result.Conflicts, fmt.Sprintf("%s: abandoned quarantine file from an interrupted deletion (inspect it, then rename it back or remove it manually)", path))
	}
	if len(leftovers) > 0 {
		return result, nil
	}
	dstCache := map[string]error{}
	err = filepath.WalkDir(paths.SrcPath, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		sfi, err := os.Lstat(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(paths.SrcRoot, path)
		if err != nil {
			return err
		}
		id, err := identityOf(sfi)
		if err != nil {
			return err
		}
		result.Source[rel] = id
		dstPath := filepath.Join(paths.DstRoot, rel)
		if err := destinationPathSafe(paths.DstRoot, dstPath, dstCache); err != nil {
			if os.IsNotExist(err) {
				return nil // parent absent: everything below is new
			}
			result.Conflicts = append(result.Conflicts, fmt.Sprintf("%s: destination path unsafe (%s)", dstPath, err))
			return nil
		}
		dfi, err := os.Lstat(dstPath)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			result.Conflicts = append(result.Conflicts, fmt.Sprintf("%s: unable to inspect (%s)", dstPath, err))
			return nil
		}

		srcType := sfi.Mode().Type()
		dstType := dfi.Mode().Type()
		if srcType != dstType {
			result.Conflicts = append(result.Conflicts, fmt.Sprintf("%s: destination is a different type", dstPath))
			return nil
		}
		switch {
		case sfi.Mode().IsRegular():
			if sfi.Size() != dfi.Size() || sfi.ModTime().Unix() != dfi.ModTime().Unix() {
				result.Conflicts = append(result.Conflicts, fmt.Sprintf("%s: a different file already exists at the destination", dstPath))
			}
			// A same-size, same-mtime file is a possible duplicate: rsync may
			// skip it, and verified deletion hashes it like every other file.
		case sfi.Mode()&os.ModeSymlink != 0:
			srcLink, err1 := os.Readlink(path)
			dstLink, err2 := os.Readlink(dstPath)
			if err1 != nil || err2 != nil || srcLink != dstLink {
				result.Conflicts = append(result.Conflicts, fmt.Sprintf("%s: a different symlink already exists at the destination", dstPath))
			}
		}
		return nil
	})
	if err != nil {
		return result, err
	}
	return result, nil
}

// autoGatherDestinationConflictsHook replaces the plan-level preflight in
// tests that use synthetic /mnt plans.
var autoGatherDestinationConflictsHook func(plan *domain.Plan, targetPath string) []string

// planDestinationConflicts runs the same shared preflight over every item an
// Auto Gather plan would transfer to targetPath, so a show can be skipped
// before any rsync starts instead of failing mid-session.
func planDestinationConflicts(plan *domain.Plan, targetPath string) []string {
	if autoGatherDestinationConflictsHook != nil {
		return autoGatherDestinationConflictsHook(plan, targetPath)
	}
	if plan == nil {
		return []string{"missing gather plan"}
	}
	vdisk := plan.VDisks[targetPath]
	if vdisk == nil || vdisk.Bin == nil {
		return nil
	}
	conflicts := make([]string, 0)
	for _, item := range vdisk.Bin.Items {
		if item == nil {
			continue
		}
		command := &domain.Command{
			Src:   item.Location,
			Dst:   targetPath + string(filepath.Separator),
			Entry: normalizeGatherTransferEntry(item.Path),
		}
		pre, err := preflightDestination(command)
		if err != nil {
			conflicts = append(conflicts, fmt.Sprintf("%s: unable to check destination (%s)", filepath.Join(item.Location, command.Entry), err))
			continue
		}
		conflicts = append(conflicts, pre.Conflicts...)
	}
	return conflicts
}

func destinationConflictReason(conflicts []string) string {
	return destinationPreflight{Conflicts: conflicts}.Summary()
}
