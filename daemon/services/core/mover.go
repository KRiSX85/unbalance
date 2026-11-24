package core

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

// moverActive reports whether an Unraid Mover run is in progress.
func moverActive() (bool, string) {
	if moverActiveHook != nil {
		return moverActiveHook()
	}
	return detectMover("/proc", moverPIDFile, os.Getpid())
}

// detectMover checks the stock Mover PID file and then scans process command
// lines under procRoot. It fails closed: if processes cannot be inspected,
// Mover is assumed to be running so that real Auto Gather work does not start.
func detectMover(procRoot, pidFile string, selfPID int) (bool, string) {
	if data, err := os.ReadFile(pidFile); err == nil {
		if pid, convErr := strconv.Atoi(strings.TrimSpace(string(data))); convErr == nil && pid > 0 && pid != selfPID {
			if cmdline, ok := readProcCmdline(procRoot, pid); ok && strings.Contains(cmdline, "mover") {
				return true, fmt.Sprintf("Mover is running (pid %d from %s)", pid, pidFile)
			}
		}
	}

	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return true, fmt.Sprintf("unable to inspect processes for Mover activity: %s", err)
	}
	for _, entry := range entries {
		pid, convErr := strconv.Atoi(entry.Name())
		if convErr != nil || pid <= 0 || pid == selfPID {
			continue
		}
		cmdline, ok := readProcCmdline(procRoot, pid)
		if !ok {
			continue
		}
		if isMoverCmdline(cmdline) {
			return true, fmt.Sprintf("Mover is running (pid %d: %s)", pid, truncateForReason(cmdline, 120))
		}
	}
	return false, ""
}

func isMoverCmdline(cmdline string) bool {
	for _, marker := range moverCmdlineMarkers {
		if strings.Contains(cmdline, marker) {
			return true
		}
	}
	return false
}

// readProcCmdline returns /proc/<pid>/cmdline with NUL separators replaced by
// spaces. Kernel threads and exited processes have no usable cmdline.
func readProcCmdline(procRoot string, pid int) (string, bool) {
	data, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cmdline"))
	if err != nil || len(data) == 0 {
		return "", false
	}
	return strings.TrimSpace(strings.ReplaceAll(string(data), "\x00", " ")), true
}

func truncateForReason(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
