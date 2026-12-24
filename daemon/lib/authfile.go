package lib

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

// Credential files (settings with the password hash, sessions, the setup code)
// are written and removed only through the functions below:
//
//   - The directory is opened once and every step is relative to that
//     descriptor, so replacing a path component afterwards has no effect.
//   - At that moment the opened directory is compared, by device and inode,
//     with the directories of the official instance (ProtectDirs). A process
//     with its own data directory is refused there however it arrived: through
//     a symlink, another path to the same directory, or a component replaced
//     after start-up.
//   - The new content goes to a randomly named file created exclusively, never
//     through an existing file or link, and is renamed over the final name. If
//     that name is a link, the link is replaced and its target left alone.
//   - A private file also needs a directory that only this user can enter, and
//     never replaces or removes content its owner does not recognize.

var (
	protectedMu   sync.RWMutex
	protectedDirs []string
)

// ProtectDirs names directories this process must never write credentials to.
// The official instance protects none.
func ProtectDirs(dirs ...string) {
	protectedMu.Lock()
	defer protectedMu.Unlock()
	protectedDirs = append([]string(nil), dirs...)
}

// authFileHook runs between opening the directory and using it. Tests only.
var authFileHook func(stage string)

// WriteAuthFile atomically replaces location, readable by its owner only.
func WriteAuthFile(location string, data []byte) error {
	return withAuthDir(location, false, true, func(dir int, name string) error {
		return replaceAt(dir, name, data)
	})
}

// WritePrivateFile is WriteAuthFile inside a private directory, which is
// created when missing. An existing file is replaced only if recognize accepts
// its content.
func WritePrivateFile(location string, data []byte, recognize func([]byte) bool) error {
	return withAuthDir(location, true, true, func(dir int, name string) error {
		if _, err := recognizeAt(dir, name, recognize); err != nil {
			return err
		}
		return replaceAt(dir, name, data)
	})
}

// RemovePrivateFile removes location if recognize accepts its content. A
// missing file or directory is not an error.
func RemovePrivateFile(location string, recognize func([]byte) bool) error {
	err := withAuthDir(location, true, false, func(dir int, name string) error {
		exists, err := recognizeAt(dir, name, recognize)
		if err != nil || !exists {
			return err
		}
		return unix.Unlinkat(dir, name, 0)
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func withAuthDir(location string, private, create bool, use func(dir int, name string) error) error {
	if location == "" {
		return errors.New("no file configured")
	}
	location, err := filepath.Abs(location)
	if err != nil {
		return err
	}
	dirPath, name := filepath.Split(location)
	dirPath = filepath.Clean(dirPath)

	var dir int
	if private {
		dir, err = openPrivateDir(dirPath, create)
	} else {
		dir, err = openDir(unix.AT_FDCWD, dirPath)
	}
	if err != nil {
		return fmt.Errorf("directory %s: %w", dirPath, err)
	}
	defer unix.Close(dir)
	if err := refuseProtected(dir); err != nil {
		return fmt.Errorf("directory %s: %w", dirPath, err)
	}
	if authFileHook != nil {
		authFileHook("directory-open")
	}
	if err := use(dir, name); err != nil {
		return fmt.Errorf("%s: %w", location, err)
	}
	return nil
}

func openDir(at int, path string) (int, error) {
	return unix.Openat(at, path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

// openPrivateDir opens path, creating only its last component, and requires it
// to be a real directory that belongs to this user and is closed to everybody
// else.
func openPrivateDir(path string, create bool) (int, error) {
	parent, err := unix.Open(filepath.Dir(path), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	defer unix.Close(parent)
	if create {
		if err := refuseProtected(parent); err != nil {
			return -1, err
		}
		if err := unix.Mkdirat(parent, filepath.Base(path), 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
			return -1, err
		}
	}
	dir, err := openDir(parent, filepath.Base(path))
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return -1, errors.New("is a link or not a directory")
		}
		return -1, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(dir, &st); err != nil {
		unix.Close(dir)
		return -1, err
	}
	if int(st.Uid) != os.Geteuid() || uint32(st.Mode)&0o077 != 0 {
		unix.Close(dir)
		return -1, fmt.Errorf("must belong to this user and be closed to others (owner %d, mode %o)", st.Uid, uint32(st.Mode)&0o777)
	}
	return dir, nil
}

type fileID struct{ dev, ino uint64 }

func idOf(st *unix.Stat_t) fileID { return fileID{uint64(st.Dev), uint64(st.Ino)} }

// refuseProtected fails if dir is, or lies beneath, a protected directory. It
// climbs from the open descriptor, not from a path. Anything it cannot
// establish is refused.
func refuseProtected(dir int) error {
	protectedMu.RLock()
	defer protectedMu.RUnlock()
	protected := map[fileID]string{}
	for _, path := range protectedDirs {
		var st unix.Stat_t
		if err := unix.Stat(path, &st); err != nil {
			if errors.Is(err, unix.ENOENT) {
				continue // the official instance is not installed here
			}
			return fmt.Errorf("unable to check %s: %w", path, err)
		}
		protected[idOf(&st)] = path
	}
	if len(protected) == 0 {
		return nil
	}

	current, err := unix.Dup(dir)
	if err != nil {
		return err
	}
	unix.CloseOnExec(current)
	defer func() { unix.Close(current) }()
	var previous fileID
	for depth := 0; depth < 256; depth++ {
		var st unix.Stat_t
		if err := unix.Fstat(current, &st); err != nil {
			return err
		}
		id := idOf(&st)
		if path, ok := protected[id]; ok {
			return fmt.Errorf("belongs to the official instance (%s)", path)
		}
		if id == previous {
			return nil // ".." of the root is the root
		}
		previous = id
		up, err := unix.Openat(current, "..", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("unable to check parent directories: %w", err)
		}
		unix.Close(current)
		current = up
	}
	return errors.New("too many parent directories")
}

// recognizeAt reports whether name exists. It fails unless an existing entry is
// a small regular file that is empty or whose content recognize accepts.
func recognizeAt(dir int, name string, recognize func([]byte) bool) (bool, error) {
	const limit = 256
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return true, fmt.Errorf("existing entry left alone: %w", err)
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return true, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return true, errors.New("existing entry left alone: not a file this program wrote")
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return true, err
	}
	if len(data) > 0 && !recognize(data) {
		return true, errors.New("existing entry left alone: not a file this program wrote")
	}
	return true, nil
}

func replaceAt(dir int, name string, data []byte) error {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	tmp := ".unbalanced-" + hex.EncodeToString(random[:]) + ".tmp"
	fd, err := unix.Openat(dir, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), tmp)
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = unix.Renameat(dir, tmp, dir, name)
	}
	if err != nil {
		_ = unix.Unlinkat(dir, tmp, 0)
		return err
	}
	_ = unix.Fsync(dir) // not supported by every filesystem
	return nil
}
