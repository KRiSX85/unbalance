package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const moverPIDFile = "/var/run/mover.pid"

// moverCmdlineMarkers identify Mover entry points: the stock Unraid mover
// script (which writes /var/run/mover.pid) and the Mover Tuning plugin, whose
// wrapper keeps no PID file of its own. The parent script stays alive for the
// whole move, so matching it covers rsync/move children too.
var moverCmdlineMarkers = []string{
	"/usr/local/sbin/mover",
	"plugins/ca.mover.tuning/",
}

// moverActiveHook replaces Mover detection in tests.
var moverActiveHook func() (bool, string)

// procReadFile reads one process file; tests replace it to inject errors.
var procReadFile = os.ReadFile

// moverActive reports whether an Unraid Mover run is in progress.
func moverActive() (bool, string) {
	if moverActiveHook != nil {
		return moverActiveHook()
	}
	return detectMover("/proc", moverPIDFile, os.Getpid())
}

// detectMover checks the stock Mover PID file and then scans process command
// lines under procRoot. A process that exits while it is being inspected is
// ignored. Anything else that prevents inspection fails closed: Mover is
// assumed to be running so that real Auto Gather work does not start. A Mover
// process that is positively identified is reported in preference to an
// inspection failure.
func detectMover(procRoot, pidFile string, selfPID int) (bool, string) {
	uncertain := ""
	noteUncertain := func(format string, args ...any) {
		if uncertain == "" {
			uncertain = "Mover activity cannot be ruled out: " + fmt.Sprintf(format, args...)
		}
	}

	data, err := procReadFile(pidFile)
	if err == nil {
		if pid, convErr := strconv.Atoi(strings.TrimSpace(string(data))); convErr == nil && pid > 0 && pid != selfPID {
			cmdline, readErr := readProcCmdline(procRoot, pid, procReadAttempts)
			if readErr != nil {
				noteUncertain("unable to inspect process %d named in %s: %s", pid, pidFile, readErr)
			} else if strings.Contains(cmdline, "mover") {
				return true, fmt.Sprintf("Mover is running (pid %d from %s)", pid, pidFile)
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		noteUncertain("unable to read the Mover PID file: %s", err)
	}

	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return true, fmt.Sprintf("unable to inspect processes for Mover activity: %s", err)
	}
	processes := 0
	for _, entry := range entries {
		pid, convErr := strconv.Atoi(entry.Name())
		if convErr != nil || pid <= 0 {
			continue
		}
		processes++
		if pid == selfPID {
			continue
		}
		attempts := procReadAttempts
		if uncertain != "" {
			attempts = 1 // already blocked; only a positive match adds anything
		}
		cmdline, readErr := readProcCmdline(procRoot, pid, attempts)
		if readErr != nil {
			noteUncertain("unable to inspect process %d: %s", pid, readErr)
			continue
		}
		if isMoverCmdline(cmdline) {
			return true, fmt.Sprintf("Mover is running (pid %d: %s)", pid, truncateForReason(cmdline, 120))
		}
	}
	if processes == 0 {
		// At least this daemon must be listed, so procRoot is not usable.
		noteUncertain("no processes are listed in %s", procRoot)
	}
	return uncertain != "", uncertain
}

func isMoverCmdline(cmdline string) bool {
	for _, marker := range moverCmdlineMarkers {
		if strings.Contains(cmdline, marker) {
			return true
		}
	}
	return false
}

// A failed read is retried briefly, so only a persistent failure is reported.
const (
	procReadAttempts   = 3
	procReadRetryDelay = 10 * time.Millisecond
)

// readProcCmdline returns /proc/<pid>/cmdline with NUL separators replaced by
// spaces. It returns "" without an error for a process that has exited (ENOENT
// or ESRCH) and for kernel threads and zombies, whose command line is empty.
// An error means the process may still exist but could not be inspected.
func readProcCmdline(procRoot string, pid, attempts int) (string, error) {
	path := filepath.Join(procRoot, strconv.Itoa(pid), "cmdline")
	for attempt := 1; ; attempt++ {
		data, err := procReadFile(path)
		if err == nil {
			return strings.TrimSpace(strings.ReplaceAll(string(data), "\x00", " ")), nil
		}
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ESRCH) {
			return "", nil
		}
		if attempt >= attempts {
			return "", err
		}
		time.Sleep(procReadRetryDelay)
	}
}

func truncateForReason(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
