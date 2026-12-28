package core

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"unbalance/daemon/common"
	"unbalance/daemon/domain"
)

// Regression tests for Mover detection when a process command line cannot be
// read: a vanished process is ignored, anything else fails closed. All tests
// use a fake /proc in a temp directory.

const moverTestSelf = 500

const (
	stockMoverCmdline  = "/bin/bash /usr/local/sbin/mover start"
	moverTuningCmdline = "/bin/bash /usr/local/emhttp/plugins/ca.mover.tuning/age_mover start"
)

// setProcReadError makes reads of pid's cmdline return next(call) (1-based);
// a nil result reads the real fixture. It returns the number of reads seen.
func setProcReadError(t *testing.T, root, pid string, next func(call int32) error) *int32 {
	t.Helper()
	target := filepath.Join(root, pid, "cmdline")
	var calls int32
	prev := procReadFile
	procReadFile = func(path string) ([]byte, error) {
		if path == target {
			if err := next(atomic.AddInt32(&calls, 1)); err != nil {
				return nil, &fs.PathError{Op: "read", Path: path, Err: err}
			}
		}
		return prev(path)
	}
	t.Cleanup(func() { procReadFile = prev })
	return &calls
}

func alwaysErr(err error) func(int32) error { return func(int32) error { return err } }

func ordinaryProcs(t *testing.T) string {
	t.Helper()
	proc := t.TempDir()
	writeFakeProc(t, proc, 1, "/sbin/init")
	writeFakeProc(t, proc, 77, "/usr/sbin/smbd -D")
	return proc
}

func noPIDFile(t *testing.T) string { return filepath.Join(t.TempDir(), "mover.pid") }

func TestMoverVanishedProcessIsIgnored(t *testing.T) {
	for name, errno := range map[string]error{"ENOENT": syscall.ENOENT, "ESRCH": syscall.ESRCH} {
		t.Run(name, func(t *testing.T) {
			proc := ordinaryProcs(t)
			writeFakeProc(t, proc, 200, "/bin/sleep 1")
			setProcReadError(t, proc, "200", alwaysErr(errno))
			if active, info := detectMover(proc, noPIDFile(t), moverTestSelf); active {
				t.Fatalf("a process that exited must not block: %q", info)
			}
		})
	}
	t.Run("failing then vanished", func(t *testing.T) {
		proc := ordinaryProcs(t)
		writeFakeProc(t, proc, 200, "/bin/sleep 1")
		setProcReadError(t, proc, "200", func(call int32) error {
			if call == 1 {
				return syscall.EIO
			}
			return syscall.ESRCH
		})
		if active, info := detectMover(proc, noPIDFile(t), moverTestSelf); active {
			t.Fatalf("a process that exits during retry must not block: %q", info)
		}
	})
}

func TestMoverPersistentReadFailureFailsClosed(t *testing.T) {
	for name, errno := range map[string]error{"EACCES": syscall.EACCES, "EPERM": syscall.EPERM, "EIO": syscall.EIO} {
		t.Run(name, func(t *testing.T) {
			proc := ordinaryProcs(t)
			writeFakeProc(t, proc, 200, stockMoverCmdline)
			setProcReadError(t, proc, "200", alwaysErr(errno))
			active, info := detectMover(proc, noPIDFile(t), moverTestSelf)
			if !active || !strings.Contains(info, "cannot be ruled out") || !strings.Contains(info, "200") || !strings.Contains(info, errno.Error()) {
				t.Fatalf("must fail closed naming the pid and error, got %v %q", active, info)
			}
		})
	}
	t.Run("real permission failure", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses file permissions")
		}
		proc := ordinaryProcs(t)
		writeFakeProc(t, proc, 200, stockMoverCmdline)
		if err := os.Chmod(filepath.Join(proc, "200", "cmdline"), 0); err != nil {
			t.Fatal(err)
		}
		if active, info := detectMover(proc, noPIDFile(t), moverTestSelf); !active || !strings.Contains(info, "permission denied") {
			t.Fatalf("must fail closed, got %v %q", active, info)
		}
	})
	t.Run("pid file names the unreadable process", func(t *testing.T) {
		proc := ordinaryProcs(t)
		writeFakeProc(t, proc, 200, stockMoverCmdline)
		pidFile := noPIDFile(t)
		mustWriteFile(t, pidFile, "200\n")
		setProcReadError(t, proc, "200", alwaysErr(syscall.EACCES))
		if active, info := detectMover(proc, pidFile, moverTestSelf); !active || !strings.Contains(info, "200") {
			t.Fatalf("must fail closed, got %v %q", active, info)
		}
	})
	t.Run("pid file itself unreadable", func(t *testing.T) {
		// A directory in its place gives a real non-ENOENT read error.
		if active, info := detectMover(ordinaryProcs(t), t.TempDir(), moverTestSelf); !active || !strings.Contains(info, "cannot be ruled out") {
			t.Fatalf("must fail closed, got %v %q", active, info)
		}
	})
	t.Run("empty process list", func(t *testing.T) {
		if active, info := detectMover(t.TempDir(), noPIDFile(t), moverTestSelf); !active || !strings.Contains(info, "cannot be ruled out") {
			t.Fatalf("a process list with no processes is not evidence that Mover is idle, got %v %q", active, info)
		}
	})
}

func TestMoverManyUnreadableProcessesDoNotMultiplyRetries(t *testing.T) {
	proc := ordinaryProcs(t)
	const n = 200
	for i := 0; i < n; i++ {
		writeFakeProc(t, proc, 1000+i, "/bin/other")
	}
	var reads int32
	prev := procReadFile
	procReadFile = func(path string) ([]byte, error) {
		if strings.HasPrefix(path, filepath.Join(proc, "1")+"0") || strings.HasPrefix(path, filepath.Join(proc, "11")) {
			atomic.AddInt32(&reads, 1)
			return nil, &fs.PathError{Op: "read", Path: path, Err: syscall.EACCES}
		}
		return prev(path)
	}
	t.Cleanup(func() { procReadFile = prev })
	if active, _ := detectMover(proc, noPIDFile(t), moverTestSelf); !active {
		t.Fatal("must fail closed")
	}
	if want := int32(n + procReadAttempts - 1); atomic.LoadInt32(&reads) != want {
		t.Fatalf("only the first failure is retried: reads=%d want %d", reads, want)
	}
}

func TestMoverTransientReadFailureIsRetried(t *testing.T) {
	once := func(call int32) error {
		if call == 1 {
			return syscall.EIO
		}
		return nil
	}
	t.Run("ordinary process", func(t *testing.T) {
		proc := ordinaryProcs(t)
		calls := setProcReadError(t, proc, "77", once)
		if active, info := detectMover(proc, noPIDFile(t), moverTestSelf); active || atomic.LoadInt32(calls) != 2 {
			t.Fatalf("one failed read of an ordinary process must not block: %v %q calls=%d", active, info, atomic.LoadInt32(calls))
		}
	})
	t.Run("Mover", func(t *testing.T) {
		proc := ordinaryProcs(t)
		writeFakeProc(t, proc, 200, stockMoverCmdline)
		setProcReadError(t, proc, "200", once)
		if active, info := detectMover(proc, noPIDFile(t), moverTestSelf); !active || !strings.Contains(info, "Mover is running (pid 200") {
			t.Fatalf("Mover must be found on the second read, got %v %q", active, info)
		}
	})
}

func TestBothMoverVariantsDetected(t *testing.T) {
	for name, cmdline := range map[string]string{"stock": stockMoverCmdline, "Mover Tuning": moverTuningCmdline} {
		t.Run(name, func(t *testing.T) {
			proc := ordinaryProcs(t)
			writeFakeProc(t, proc, 456, cmdline)
			if active, info := detectMover(proc, noPIDFile(t), moverTestSelf); !active || !strings.Contains(info, "Mover is running (pid 456") {
				t.Fatalf("got %v %q", active, info)
			}
		})
		t.Run(name+" beside an unreadable process", func(t *testing.T) {
			// The definite answer is reported in preference to the uncertain one.
			proc := ordinaryProcs(t)
			writeFakeProc(t, proc, 200, "/bin/other")
			writeFakeProc(t, proc, 456, cmdline)
			setProcReadError(t, proc, "200", alwaysErr(syscall.EACCES))
			if active, info := detectMover(proc, noPIDFile(t), moverTestSelf); !active || !strings.Contains(info, "Mover is running (pid 456") {
				t.Fatalf("got %v %q", active, info)
			}
		})
	}
}

func TestMoverKernelThreadsAndZombiesAreNotUncertain(t *testing.T) {
	proc := ordinaryProcs(t)
	mustMkdirAll(t, filepath.Join(proc, "2"))
	mustWriteFile(t, filepath.Join(proc, "2", "cmdline"), "") // readable, empty
	if active, info := detectMover(proc, noPIDFile(t), moverTestSelf); active {
		t.Fatalf("an empty command line must not block: %q", info)
	}
}

// ---------- through the real array gate to Auto Gather ----------

// useRealMoverGate runs the production gate and detector over a fake /proc,
// with an otherwise healthy array, and returns a switch that makes one
// process unreadable.
func useRealMoverGate(t *testing.T) (setUnreadable func(bool)) {
	t.Helper()
	proc := ordinaryProcs(t)
	writeFakeProc(t, proc, 200, "/bin/other")
	var unreadable atomic.Bool
	setProcReadError(t, proc, "200", func(int32) error {
		if unreadable.Load() {
			return syscall.EACCES
		}
		return nil
	})
	pidFile := noPIDFile(t)

	setArrayGateHook(t, nil)
	prevMover, prevRefresh := moverActiveHook, autoGatherStrictRefreshHook
	moverActiveHook = func() (bool, string) { return detectMover(proc, pidFile, moverTestSelf) }
	autoGatherStrictRefreshHook = func(c *Core) (*domain.Unraid, error) {
		healthy := domain.Unraid{}
		if c.state.Unraid != nil {
			healthy = *c.state.Unraid
		}
		healthy.State, healthy.ResyncKnown = "STARTED", true
		return &healthy, nil
	}
	t.Cleanup(func() { moverActiveHook, autoGatherStrictRefreshHook = prevMover, prevRefresh })
	return unreadable.Store
}

func TestUnreadableProcessReachesArrayGate(t *testing.T) {
	setUnreadable := useRealMoverGate(t)
	c := newCoreForRealTest()
	if g := c.AutoGatherArrayGate(); g.Busy {
		t.Fatalf("readable processes and a healthy array must pass: %+v", g)
	}
	setUnreadable(true)
	if g := c.AutoGatherArrayGate(); !g.Busy || !strings.Contains(g.Reason, "cannot be ruled out") || !strings.Contains(g.Reason, "200") {
		t.Fatalf("the inspection failure must reach the gate: %+v", g)
	}
}

func TestUnreadableProcessBlocksStage3C(t *testing.T) {
	setUnreadable := useRealMoverGate(t)
	c := newCoreForRealTest()
	const show = "data/media/tv/A"
	defer installRealCanonicalStub(show, "disk1", 100)()
	var executed int32
	prevExec := autoGatherRealExecuteHook
	autoGatherRealExecuteHook = func(c *Core, plan *domain.Plan, targetPath string) gatherExecResult {
		atomic.AddInt32(&executed, 1)
		return gatherExecResult{outcome: gatherExecSuccess}
	}
	t.Cleanup(func() { autoGatherRealExecuteHook = prevExec })

	setUnreadable(true)
	if prep := c.PrepareAutoGatherReal(domain.AutoGatherRealPrepareRequest{ShowPath: show}); !strings.Contains(prep.Error, "cannot be ruled out") {
		t.Fatalf("PREPARE must be refused: %q", prep.Error)
	}
	setUnreadable(false)
	prep := c.PrepareAutoGatherReal(domain.AutoGatherRealPrepareRequest{ShowPath: show})
	if prep.Error != "" || !prep.CanExecuteNow {
		t.Fatalf("PREPARE must succeed once readable: %+v", prep)
	}
	setUnreadable(true)
	if st := c.GetAutoGatherRealState(); st.Prepared == nil || st.Prepared.CanExecuteNow || !containsSubstring(st.Prepared.ExecutionBlockedReasons, "cannot be ruled out") {
		t.Fatalf("canExecuteNow must fail closed: %+v", st.Prepared)
	}
	st, err := c.ExecuteAutoGatherReal(domain.AutoGatherRealExecuteRequest{PreparationID: prep.PreparationID, ShowPath: show, Confirm: true})
	if err == nil || !strings.Contains(st.Error, "cannot be ruled out") {
		t.Fatalf("EXECUTE must be refused: err=%v state=%+v", err, st)
	}
	time.Sleep(50 * time.Millisecond)
	if atomic.LoadInt32(&executed) != 0 {
		t.Fatal("nothing may be transferred")
	}
}

func TestUnreadableProcessBlocksControlledStart(t *testing.T) {
	useRealMoverGate(t)(true)
	c := newCoreForControlledTest(t)
	st, err := c.StartAutoGatherControlled(domain.AutoGatherControlledStartRequest{Confirm: true, MaxShows: 1, MaxBytes: gib(1)})
	if err == nil || !strings.Contains(st.Error, "cannot be ruled out") {
		t.Fatalf("expected refusal: err=%v state=%+v", err, st)
	}
	if c.autoGatherControlledRun != nil || c.state.Status != common.OpNeutral || controlledMarkerExists(c) {
		t.Fatal("a refused start must leave no session, status or marker")
	}
}

func TestUnreadableProcessEndsControlledRunBeforeNextShow(t *testing.T) {
	setUnreadable := useRealMoverGate(t)
	c := newCoreForControlledTest(t)
	var executed int32
	installControlledShowHooks(t, 3, arrayOnlyPlan, func(c *Core, plan *domain.Plan, tp string) gatherExecResult {
		atomic.AddInt32(&executed, 1)
		setUnreadable(true) // from now on Mover cannot be ruled out
		return gatherExecResult{outcome: gatherExecSuccess, moveBytes: 100}
	})
	if _, err := c.StartAutoGatherControlled(domain.AutoGatherControlledStartRequest{Confirm: true, MaxShows: 3, MaxBytes: gib(50)}); err != nil {
		t.Fatal(err)
	}
	if !waitForCondition(t, 3*time.Second, func() bool { return controlledTerminal(c) }) {
		t.Fatal("session did not end")
	}
	final := c.GetAutoGatherControlledState()
	if atomic.LoadInt32(&executed) != 1 || final.Phase != domain.AutoGatherControlledPhaseStopped || !strings.Contains(final.EndReason, "cannot be ruled out") {
		t.Fatalf("executed=%d phase=%q endReason=%q", atomic.LoadInt32(&executed), final.Phase, final.EndReason)
	}
	waitForCondition(t, time.Second, func() bool { return !controlledMarkerExists(c) })
}

func TestUnreadableProcessSkipsScheduledRun(t *testing.T) {
	useRealMoverGate(t)(true)
	c, clock := newCoreForScheduleTest(t)
	if _, err := c.SetAutoGatherSchedule(domain.AutoGatherScheduleSetRequest{
		Enabled: true, Hour: 3, Minute: 0, Weekdays: []int{int(time.Monday)}, MaxShows: 1, MaxBytes: autoGatherScheduleDefaultBytes, Confirm: true,
	}); err != nil {
		t.Fatal(err)
	}
	clock.Set(time.Date(2026, 8, 24, 3, 0, 5, 0, time.Local))
	c.evaluateAutoGatherSchedule()
	st := c.GetAutoGatherScheduleStatus()
	if st.LastResult != domain.ScheduleResultSkippedArrayBusy || !strings.Contains(st.LastResultDetail, "cannot be ruled out") || c.autoGatherControlledRun != nil {
		t.Fatalf("result=%q detail=%q", st.LastResult, st.LastResultDetail)
	}
}
