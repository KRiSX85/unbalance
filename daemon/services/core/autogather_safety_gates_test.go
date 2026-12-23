package core

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/ini.v1"

	"unbalance/daemon/common"
	"unbalance/daemon/domain"
)

// ---------- helpers ----------

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return cond()
}

func setArrayGateHook(t *testing.T, hook func(c *Core) domain.AutoGatherArrayGate) {
	t.Helper()
	prev := autoGatherArrayGateHook
	autoGatherArrayGateHook = hook
	t.Cleanup(func() { autoGatherArrayGateHook = prev })
}

func busyGate(reason string) func(c *Core) domain.AutoGatherArrayGate {
	return func(c *Core) domain.AutoGatherArrayGate {
		return domain.AutoGatherArrayGate{Busy: true, Reason: reason}
	}
}

// installControlledShowHooks configures a Stage 3D session over `shows` split
// shows. planFor builds each show's plan; exec runs instead of rsync.
func installControlledShowHooks(
	t *testing.T,
	shows int,
	planFor func(showPath string) *domain.Plan,
	exec func(c *Core, plan *domain.Plan, targetPath string) gatherExecResult,
) {
	t.Helper()
	prevScan := autoGatherControlledScanHook
	prevRefresh := autoGatherControlledRefreshHook
	prevRescore := autoGatherControlledRescoreHook
	prevCanonical := autoGatherControlledCanonicalHook
	prevBuild := autoGatherControlledBuildPlanHook
	prevExec := autoGatherControlledExecuteHook
	prevVerify := autoGatherControlledVerifyHook
	t.Cleanup(func() {
		autoGatherControlledScanHook = prevScan
		autoGatherControlledRefreshHook = prevRefresh
		autoGatherControlledRescoreHook = prevRescore
		autoGatherControlledCanonicalHook = prevCanonical
		autoGatherControlledBuildPlanHook = prevBuild
		autoGatherControlledExecuteHook = prevExec
		autoGatherControlledVerifyHook = prevVerify
	})

	autoGatherControlledRefreshHook = func(c *Core) *domain.Unraid { return c.state.Unraid }
	autoGatherControlledScanHook = func(c *Core) domain.AutoGatherScanResult {
		list := []domain.AutoGatherShow{}
		for i := 0; i < shows; i++ {
			list = append(list, domain.AutoGatherShow{
				Name: "Show", Path: "data/media/tv/Show" + string(rune('A'+i)), Status: domain.AutoGatherStatusSplit,
				Split: true, Ready: true, RecommendedTargetDisk: "disk1", MoveRequiredBytes: 100,
				TotalVideoBytes: 100, TotalBytes: 100,
			})
		}
		return domain.AutoGatherScanResult{LibraryPath: "data/media/tv", Shows: list}
	}
	autoGatherControlledRescoreHook = func(c *Core, base domain.AutoGatherScanResult, unraid *domain.Unraid) domain.AutoGatherScanResult {
		return base
	}
	autoGatherControlledCanonicalHook = func(c *Core, show domain.AutoGatherShow) domain.AutoGatherCanonicalPlanResult {
		return domain.AutoGatherCanonicalPlanResult{
			ShowPath: show.Path, CanonicalRecommendedTarget: "disk1",
			Stage2TargetStillCanonicalEligible: true, CanonicalMoveBytes: 100,
			CanonicalTargets: []domain.AutoGatherCanonicalTarget{
				{DiskName: "disk1", DiskPath: "/mnt/disk1", IsPhysicalArrayDisk: true, CanonicalEligible: true, MeetsPreferredFreeFloor: true, CanonicalBytesToMove: 100, FreeBytes: gib(50), ProjectedFreeBytes: gib(40)},
			},
		}
	}
	autoGatherControlledBuildPlanHook = func(c *Core, path string) (*domain.Plan, error) {
		return planFor(path), nil
	}
	autoGatherControlledExecuteHook = exec
	autoGatherControlledVerifyHook = func(c *Core, sp, td string) domain.AutoGatherRealVerification {
		return domain.AutoGatherRealVerification{Passed: true, TargetDisk: td}
	}
}

func arrayOnlyPlan(path string) *domain.Plan {
	return stubRealCanonicalBundle(path, "disk1", 100).Plan
}

// planWithPoolItem adds a cache-pool-resident item to the target Bin.
func planWithPoolItem(path string) *domain.Plan {
	plan := stubRealCanonicalBundle(path, "disk1", 100).Plan
	bin := plan.VDisks["/mnt/disk1"].Bin
	bin.Items = append(bin.Items, &domain.Item{Location: "/mnt/data_cache", Name: "Season 5", Path: path + "/Season 5", Size: 10})
	bin.Size += 10
	return plan
}

func controlledTerminal(c *Core) bool {
	switch c.GetAutoGatherControlledState().Phase {
	case domain.AutoGatherControlledPhaseCompleted, domain.AutoGatherControlledPhaseStopped, domain.AutoGatherControlledPhaseFailed:
		return true
	}
	return false
}

// ---------- array health parsing ----------

func TestArrayDiskIssuesFromIni(t *testing.T) {
	file, err := ini.Load([]byte(`
["parity"]
name="parity"
type="Parity"
status="DISK_OK"
["parity2"]
name="parity2"
type="Parity"
status="DISK_NP"
["disk1"]
name="disk1"
type="Data"
status="DISK_OK"
["disk2"]
name="disk2"
type="Data"
status="DISK_DSBL"
["disk3"]
name="disk3"
type="Data"
status="DISK_NP_DSBL"
["disk4"]
name="disk4"
type="Data"
status="DISK_INVALID"
["data_cache"]
name="data_cache"
type="Cache"
status="DISK_DSBL"
["flash"]
name="flash"
type="Flash"
status="DISK_OK"
`))
	if err != nil {
		t.Fatal(err)
	}
	got := arrayDiskIssuesFromIni(file)
	want := []string{"disk2: DISK_DSBL", "disk3: DISK_NP_DSBL", "disk4: DISK_INVALID"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("issues=%v want %v (empty DISK_NP slot and pool/flash must be ignored)", got, want)
	}
}

func TestArrayDiskIssuesReportsDisabledParity(t *testing.T) {
	file, err := ini.Load([]byte("[\"parity\"]\nname=\"parity\"\ntype=\"Parity\"\nstatus=\"DISK_DSBL\"\n" +
		"[\"disk1\"]\nname=\"disk1\"\ntype=\"Data\"\nstatus=\"DISK_OK\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := arrayDiskIssuesFromIni(file); len(got) != 1 || got[0] != "parity: DISK_DSBL" {
		t.Fatalf("disabled parity must be reported, got %v", got)
	}
}

func TestArrayDiskIssuesFailClosedWithoutDataDisks(t *testing.T) {
	cases := map[string]string{
		"no data sections": "[\"parity\"]\nname=\"parity\"\ntype=\"Parity\"\nstatus=\"DISK_OK\"\n" +
			"[\"data_cache\"]\nname=\"data_cache\"\ntype=\"Cache\"\nstatus=\"DISK_OK\"\n",
		"only empty data slots": "[\"disk1\"]\nname=\"disk1\"\ntype=\"Data\"\nstatus=\"DISK_NP\"\n",
		"renamed type":          "[\"disk1\"]\nname=\"disk1\"\ntype=\"ArrayData\"\nstatus=\"DISK_OK\"\n",
		"empty file":            "",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			file, err := ini.Load([]byte(content))
			if err != nil {
				t.Fatal(err)
			}
			got := arrayDiskIssuesFromIni(file)
			if len(got) == 0 || !strings.Contains(strings.Join(got, "|"), "no assigned array data disks") {
				t.Fatalf("must fail closed, got %v", got)
			}
		})
	}
	if got := arrayDiskIssuesFromIni(nil); len(got) == 0 {
		t.Fatal("nil disks.ini must fail closed")
	}
	reason := arrayBusyReason(&domain.Unraid{State: "STARTED", ResyncKnown: true, ArrayDiskIssues: arrayDiskIssuesFromIni(nil)}, false, "")
	if reason == "" {
		t.Fatal("gate must block when disk health cannot be confirmed")
	}
}

func TestResyncStateFromIni(t *testing.T) {
	cases := []struct {
		name      string
		content   string
		resync    uint64
		pos       uint64
		wantKnown bool
	}{
		{"idle (TheBehemoth 7.3.4)", "mdState=\"STARTED\"\nmdResync=\"0\"\nmdResyncPos=\"0\"\nmdResyncAction=\"check P Q\"\n", 0, 0, true},
		{"running", "mdResync=\"19531825100\"\nmdResyncPos=\"123456\"\n", 19531825100, 123456, true},
		{"paused shape (pos only)", "mdResync=\"0\"\nmdResyncPos=\"123456\"\n", 0, 123456, true},
		{"mdResync missing", "mdResyncPos=\"0\"\n", 0, 0, false},
		{"mdResyncPos missing", "mdResync=\"0\"\n", 0, 0, false},
		{"both missing", "mdState=\"STARTED\"\n", 0, 0, false},
		{"empty value", "mdResync=\"\"\nmdResyncPos=\"0\"\n", 0, 0, false},
		{"non-numeric", "mdResync=\"running\"\nmdResyncPos=\"0\"\n", 0, 0, false},
		{"negative", "mdResync=\"0\"\nmdResyncPos=\"-1\"\n", 0, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			file, err := ini.Load([]byte(tc.content))
			if err != nil {
				t.Fatal(err)
			}
			resync, pos, known := resyncStateFromIni(file)
			if known != tc.wantKnown {
				t.Fatalf("known=%v want %v", known, tc.wantKnown)
			}
			if known && (resync != tc.resync || pos != tc.pos) {
				t.Fatalf("resync=%d pos=%d want %d/%d", resync, pos, tc.resync, tc.pos)
			}
			u := &domain.Unraid{State: "STARTED", Resync: resync, ResyncPos: pos, ResyncKnown: known}
			busy := arrayBusyReason(u, false, "") != ""
			wantBusy := !tc.wantKnown || tc.resync > 0 || tc.pos > 0
			if busy != wantBusy {
				t.Fatalf("busy=%v want %v (reason %q)", busy, wantBusy, arrayBusyReason(u, false, ""))
			}
		})
	}
	if _, _, known := resyncStateFromIni(nil); known {
		t.Fatal("nil var.ini must be unknown")
	}
}

// ---------- gate policy ----------

func TestArrayBusyReason(t *testing.T) {
	healthy := func() *domain.Unraid { return &domain.Unraid{State: "STARTED", ResyncKnown: true} }
	cases := []struct {
		name  string
		u     *domain.Unraid
		mover bool
		want  string // substring; "" means not busy
	}{
		{"healthy idle", healthy(), false, ""},
		{"nil state", nil, false, "unavailable"},
		{"stopped array", &domain.Unraid{State: "STOPPED"}, false, "not started"},
		{"empty state", &domain.Unraid{}, false, "not started"},
		{"resync state unknown", &domain.Unraid{State: "STARTED"}, false, "incomplete"},
		{"parity running", &domain.Unraid{State: "STARTED", ResyncKnown: true, Resync: 19531825100, ResyncPos: 1000}, false, "parity"},
		{"parity paused (pos only)", &domain.Unraid{State: "STARTED", ResyncKnown: true, ResyncPos: 1000}, false, "running or paused"},
		{"resync only", &domain.Unraid{State: "STARTED", ResyncKnown: true, Resync: 5}, false, "parity"},
		{"disk disabled", &domain.Unraid{State: "STARTED", ResyncKnown: true, ArrayDiskIssues: []string{"disk7: DISK_DSBL"}}, false, "disk7: DISK_DSBL"},
		{"mover", healthy(), true, "Mover"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := arrayBusyReason(tc.u, tc.mover, "")
			if tc.want == "" {
				if got != "" {
					t.Fatalf("expected not busy, got %q", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("reason=%q want substring %q", got, tc.want)
			}
		})
	}
}

func TestArrayGateUsesStrictRefreshAndMover(t *testing.T) {
	setArrayGateHook(t, nil) // exercise the real gate
	prevRefresh := autoGatherStrictRefreshHook
	prevMover := moverActiveHook
	t.Cleanup(func() {
		autoGatherStrictRefreshHook = prevRefresh
		moverActiveHook = prevMover
	})
	c := newCoreForRealTest()
	moverActiveHook = func() (bool, string) { return false, "" }

	autoGatherStrictRefreshHook = func(c *Core) (*domain.Unraid, error) {
		return &domain.Unraid{State: "STARTED", ResyncKnown: true}, nil
	}
	if g := c.AutoGatherArrayGate(); g.Busy {
		t.Fatalf("healthy array must not be busy: %+v", g)
	}

	autoGatherStrictRefreshHook = func(c *Core) (*domain.Unraid, error) {
		return nil, fmt.Errorf("unable to load var.ini")
	}
	if g := c.AutoGatherArrayGate(); !g.Busy || !strings.Contains(g.Reason, "unavailable") || !strings.Contains(g.Reason, "var.ini") {
		t.Fatalf("refresh error must be busy and never fall back to cached state: %+v", g)
	}

	autoGatherStrictRefreshHook = func(c *Core) (*domain.Unraid, error) {
		return &domain.Unraid{State: "STARTED", ResyncKnown: true, ResyncPos: 42}, nil
	}
	if g := c.AutoGatherArrayGate(); !g.Busy || g.ResyncPos != 42 {
		t.Fatalf("paused parity check must block: %+v", g)
	}

	autoGatherStrictRefreshHook = func(c *Core) (*domain.Unraid, error) {
		return &domain.Unraid{State: "STARTED"}, nil // resync fields absent
	}
	if g := c.AutoGatherArrayGate(); !g.Busy || !strings.Contains(g.Reason, "incomplete") {
		t.Fatalf("unknown parity state must block: %+v", g)
	}

	autoGatherStrictRefreshHook = func(c *Core) (*domain.Unraid, error) {
		return &domain.Unraid{State: "STARTED", ResyncKnown: true}, nil
	}
	moverActiveHook = func() (bool, string) { return true, "Mover is running (pid 9)" }
	if g := c.AutoGatherArrayGate(); !g.Busy || !g.Mover || !strings.Contains(g.Reason, "pid 9") {
		t.Fatalf("mover must block: %+v", g)
	}
}

// ---------- Mover detection ----------

func writeFakeProc(t *testing.T, root string, pid int, cmdline string) {
	t.Helper()
	dir := filepath.Join(root, fmt.Sprint(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(strings.ReplaceAll(cmdline, " ", "\x00")+"\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDetectMover(t *testing.T) {
	const self = 500

	t.Run("no mover", func(t *testing.T) {
		proc := t.TempDir()
		writeFakeProc(t, proc, 1, "/sbin/init")
		writeFakeProc(t, proc, 77, "/usr/bin/rsync -avPR -X data/media/tv/Show/Season 1 /mnt/disk8/")
		if active, info := detectMover(proc, filepath.Join(t.TempDir(), "mover.pid"), self); active {
			t.Fatalf("unexpected mover: %s", info)
		}
	})

	t.Run("stock pidfile live", func(t *testing.T) {
		proc := t.TempDir()
		pidFile := filepath.Join(t.TempDir(), "mover.pid")
		writeFakeProc(t, proc, 123, "/bin/bash /usr/local/sbin/mover start")
		os.WriteFile(pidFile, []byte("123\n"), 0o644)
		if active, info := detectMover(proc, pidFile, self); !active || !strings.Contains(info, "123") {
			t.Fatalf("expected mover via pidfile, got %v %q", active, info)
		}
	})

	t.Run("stale pidfile", func(t *testing.T) {
		proc := t.TempDir()
		pidFile := filepath.Join(t.TempDir(), "mover.pid")
		writeFakeProc(t, proc, 1, "/sbin/init") // a real /proc always lists processes
		os.WriteFile(pidFile, []byte("999"), 0o644)
		if active, info := detectMover(proc, pidFile, self); active {
			t.Fatalf("stale pidfile must not count: %q", info)
		}
	})

	t.Run("pidfile reused by other process", func(t *testing.T) {
		proc := t.TempDir()
		pidFile := filepath.Join(t.TempDir(), "mover.pid")
		writeFakeProc(t, proc, 321, "/usr/sbin/smbd")
		os.WriteFile(pidFile, []byte("321"), 0o644)
		if active, info := detectMover(proc, pidFile, self); active {
			t.Fatalf("PID reuse must not count: %q", info)
		}
	})

	t.Run("mover tuning without pidfile", func(t *testing.T) {
		proc := t.TempDir()
		writeFakeProc(t, proc, 456, "/bin/bash /usr/local/emhttp/plugins/ca.mover.tuning/mover start")
		if active, info := detectMover(proc, filepath.Join(t.TempDir(), "mover.pid"), self); !active || !strings.Contains(info, "456") {
			t.Fatalf("expected Mover Tuning detection, got %v %q", active, info)
		}
	})

	t.Run("self excluded", func(t *testing.T) {
		proc := t.TempDir()
		writeFakeProc(t, proc, self, "/usr/local/sbin/mover")
		if active, _ := detectMover(proc, filepath.Join(t.TempDir(), "mover.pid"), self); active {
			t.Fatal("own process must be excluded")
		}
	})

	t.Run("proc unreadable fails closed", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "no-proc")
		if active, info := detectMover(missing, filepath.Join(t.TempDir(), "mover.pid"), self); !active || !strings.Contains(info, "unable to inspect") {
			t.Fatalf("must fail closed, got %v %q", active, info)
		}
	})
}

// ---------- scheduler ----------

func TestScheduleSkipsWhenArrayBusy(t *testing.T) {
	c, clock := newCoreForScheduleTest(t)
	if _, err := c.SetAutoGatherSchedule(domain.AutoGatherScheduleSetRequest{
		Enabled: true, Hour: 3, Minute: 0, Weekdays: []int{int(time.Monday)}, MaxShows: 1, MaxBytes: autoGatherScheduleDefaultBytes, Confirm: true,
	}); err != nil {
		t.Fatal(err)
	}
	setArrayGateHook(t, busyGate("parity check, sync or rebuild is running or paused (mdResync=0, mdResyncPos=7)"))
	clock.Set(time.Date(2026, 8, 24, 3, 0, 5, 0, time.Local))
	c.evaluateAutoGatherSchedule()
	st := c.GetAutoGatherScheduleStatus()
	if st.LastResult != domain.ScheduleResultSkippedArrayBusy || !strings.Contains(st.LastResultDetail, "parity") {
		t.Fatalf("lastResult=%q detail=%q", st.LastResult, st.LastResultDetail)
	}
	if c.isAutoGatherControlledActive() || c.autoGatherControlledRun != nil {
		t.Fatal("must not start Stage 3D while the array is busy")
	}
	// Same minute: occurrence already claimed, no retry.
	setArrayGateHook(t, defaultTestArrayGate)
	c.evaluateAutoGatherSchedule()
	if got := c.GetAutoGatherScheduleStatus().LastResult; got != domain.ScheduleResultSkippedArrayBusy {
		t.Fatalf("must not retry the same occurrence, got %q", got)
	}
}

func TestScheduleDoesNotStartWhenClaimCannotPersist(t *testing.T) {
	c, clock := newCoreForScheduleTest(t)
	if _, err := c.SetAutoGatherSchedule(domain.AutoGatherScheduleSetRequest{
		Enabled: true, Hour: 3, Minute: 0, Weekdays: []int{int(time.Monday)}, MaxShows: 1, MaxBytes: autoGatherScheduleDefaultBytes, Confirm: true,
	}); err != nil {
		t.Fatal(err)
	}
	// Point the schedule's data dir at a regular file so writes fail.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.ctx.Paths.DataDir = blocker
	clock.Set(time.Date(2026, 8, 24, 3, 0, 5, 0, time.Local))
	c.evaluateAutoGatherSchedule()
	st := c.GetAutoGatherScheduleStatus()
	if st.LastResult != domain.ScheduleResultStartFailed || !strings.Contains(st.LastResultDetail, "persist") {
		t.Fatalf("lastResult=%q detail=%q", st.LastResult, st.LastResultDetail)
	}
	if c.autoGatherControlledRun != nil {
		t.Fatal("must not start when the occurrence claim cannot be persisted")
	}
}

// ---------- Stage 3D ----------

func TestControlledStartRefusedWhenArrayBusy(t *testing.T) {
	c := newCoreForControlledTest(t)
	setArrayGateHook(t, busyGate("Mover is running (pid 1)"))
	st, err := c.StartAutoGatherControlled(domain.AutoGatherControlledStartRequest{Confirm: true, MaxShows: 1, MaxBytes: gib(1)})
	if err == nil || !strings.Contains(st.Error, "Mover") {
		t.Fatalf("expected refusal, err=%v state=%+v", err, st)
	}
	if c.autoGatherControlledRun != nil || c.state.Status != common.OpNeutral {
		t.Fatal("refused start must leave no session and neutral status")
	}
	if controlledMarkerExists(c) {
		t.Fatal("refused start must not write a marker")
	}
}

func TestControlledEndsCleanlyWhenArrayBecomesBusyBetweenShows(t *testing.T) {
	c := newCoreForControlledTest(t)
	var executed int32
	installControlledShowHooks(t, 3, arrayOnlyPlan, func(c *Core, plan *domain.Plan, tp string) gatherExecResult {
		atomic.AddInt32(&executed, 1)
		return gatherExecResult{outcome: gatherExecSuccess, moveBytes: 100}
	})
	setArrayGateHook(t, func(c *Core) domain.AutoGatherArrayGate {
		if atomic.LoadInt32(&executed) >= 1 {
			return domain.AutoGatherArrayGate{Busy: true, Reason: "Mover is running (pid 42)"}
		}
		return domain.AutoGatherArrayGate{State: "STARTED"}
	})

	if _, err := c.StartAutoGatherControlled(domain.AutoGatherControlledStartRequest{Confirm: true, MaxShows: 3, MaxBytes: gib(50)}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if !waitForCondition(t, 3*time.Second, func() bool { return controlledTerminal(c) }) {
		t.Fatal("session did not end")
	}
	final := c.GetAutoGatherControlledState()
	if final.Phase != domain.AutoGatherControlledPhaseStopped {
		t.Fatalf("phase=%q want stopped (failure=%q)", final.Phase, final.FailureReason)
	}
	if !strings.Contains(final.EndReason, "array busy") || !strings.Contains(final.EndReason, "pid 42") {
		t.Fatalf("endReason=%q", final.EndReason)
	}
	if got := atomic.LoadInt32(&executed); got != 1 {
		t.Fatalf("exactly one show may run before the gate closes, got %d", got)
	}
	if len(final.Completed) != 1 {
		t.Fatalf("completed=%d want 1", len(final.Completed))
	}
	if !waitForCondition(t, time.Second, func() bool { return !controlledMarkerExists(c) }) {
		t.Fatal("clean early end must remove the session marker")
	}
	if c.state.Status != common.OpNeutral {
		t.Fatalf("status=%d want neutral", c.state.Status)
	}
}

func TestControlledStrictRefreshErrorPreventsExecution(t *testing.T) {
	c := newCoreForControlledTest(t)
	var executed int32
	installControlledShowHooks(t, 2, arrayOnlyPlan, func(c *Core, plan *domain.Plan, tp string) gatherExecResult {
		atomic.AddInt32(&executed, 1)
		return gatherExecResult{outcome: gatherExecSuccess, moveBytes: 100}
	})
	// Use the real strict refresh path (no controlled refresh hook) and make it fail.
	autoGatherControlledRefreshHook = nil
	prev := autoGatherStrictRefreshHook
	autoGatherStrictRefreshHook = func(c *Core) (*domain.Unraid, error) { return nil, fmt.Errorf("disks.ini unreadable") }
	t.Cleanup(func() { autoGatherStrictRefreshHook = prev })

	if _, err := c.StartAutoGatherControlled(domain.AutoGatherControlledStartRequest{Confirm: true, MaxShows: 2, MaxBytes: gib(50)}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if !waitForCondition(t, 3*time.Second, func() bool { return controlledTerminal(c) }) {
		t.Fatal("session did not end")
	}
	final := c.GetAutoGatherControlledState()
	if final.Phase != domain.AutoGatherControlledPhaseFailed {
		t.Fatalf("phase=%q want failed", final.Phase)
	}
	if atomic.LoadInt32(&executed) != 0 {
		t.Fatal("no show may execute on unreadable array state")
	}
}

func TestControlledSkipsShowsWithPoolSources(t *testing.T) {
	c := newCoreForControlledTest(t)
	var executed []string
	var mu = make(chan struct{}, 1)
	mu <- struct{}{}
	installControlledShowHooks(t, 2, func(path string) *domain.Plan {
		if strings.HasSuffix(path, "ShowA") {
			return planWithPoolItem(path)
		}
		return arrayOnlyPlan(path)
	}, func(c *Core, plan *domain.Plan, tp string) gatherExecResult {
		<-mu
		executed = append(executed, plan.ChosenFolders[0])
		mu <- struct{}{}
		return gatherExecResult{outcome: gatherExecSuccess, moveBytes: 100}
	})

	if _, err := c.StartAutoGatherControlled(domain.AutoGatherControlledStartRequest{Confirm: true, MaxShows: 2, MaxBytes: gib(50)}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if !waitForCondition(t, 3*time.Second, func() bool { return controlledTerminal(c) }) {
		t.Fatal("session did not end")
	}
	final := c.GetAutoGatherControlledState()
	if final.Phase != domain.AutoGatherControlledPhaseCompleted {
		t.Fatalf("phase=%q failure=%q", final.Phase, final.FailureReason)
	}
	<-mu
	defer func() { mu <- struct{}{} }()
	for _, p := range executed {
		if strings.HasSuffix(p, "ShowA") {
			t.Fatalf("show with pool-resident content must never execute: %v", executed)
		}
	}
	foundSkip := false
	for _, rec := range final.Skipped {
		if strings.HasSuffix(rec.ShowPath, "ShowA") && strings.Contains(rec.Reason, "data_cache") && strings.Contains(rec.Reason, "Mover") {
			foundSkip = true
		}
	}
	if !foundSkip {
		t.Fatalf("expected a pool-source skip record, got %+v", final.Skipped)
	}
	if len(final.Completed) != 1 {
		t.Fatalf("completed=%d want 1 (ShowB)", len(final.Completed))
	}
}

func TestControlledStartRefusedWhenMarkerCannotPersist(t *testing.T) {
	c := newCoreForControlledTest(t)
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.ctx.DataDir = blocker
	st, err := c.StartAutoGatherControlled(domain.AutoGatherControlledStartRequest{Confirm: true, MaxShows: 1, MaxBytes: gib(1)})
	if err == nil || !strings.Contains(st.Error, "marker") {
		t.Fatalf("expected refusal, err=%v state=%+v", err, st)
	}
	if c.autoGatherControlledRun != nil || c.state.Status != common.OpNeutral {
		t.Fatal("refused start must roll back session and status")
	}
}

func TestControlledMarkerWriteIsAtomic(t *testing.T) {
	c := newCoreForControlledMarkerTest(t)
	c.autoGatherControlledRun = &domain.AutoGatherControlledState{Phase: domain.AutoGatherControlledPhaseRunning, SessionID: "s1"}
	if err := c.writeAutoGatherControlledMarker(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.autoGatherControlledMarkerPath() + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temp file must not remain: %v", err)
	}
	marker, ok := c.readAutoGatherControlledMarker()
	if !ok || marker.SessionID != "s1" {
		t.Fatalf("marker=%+v ok=%v", marker, ok)
	}
}

// ---------- Stage 3C ----------

func TestStage3CPrepareAndExecuteRefusedWhenArrayBusy(t *testing.T) {
	c := newCoreForRealTest()
	defer installRealCanonicalStub("data/media/tv/A", "disk1", 100)()
	var executed int32
	prevExec := autoGatherRealExecuteHook
	autoGatherRealExecuteHook = func(c *Core, plan *domain.Plan, targetPath string) gatherExecResult {
		atomic.AddInt32(&executed, 1)
		return gatherExecResult{outcome: gatherExecSuccess}
	}
	t.Cleanup(func() { autoGatherRealExecuteHook = prevExec })

	setArrayGateHook(t, busyGate("array disk not healthy: disk7: DISK_DSBL"))
	prep := c.PrepareAutoGatherReal(domain.AutoGatherRealPrepareRequest{ShowPath: "data/media/tv/A"})
	if !strings.Contains(prep.Error, "DISK_DSBL") {
		t.Fatalf("prepare must be refused, got %q", prep.Error)
	}

	// Prepare while ready, then the array becomes busy before Execute.
	setArrayGateHook(t, defaultTestArrayGate)
	prep = c.PrepareAutoGatherReal(domain.AutoGatherRealPrepareRequest{ShowPath: "data/media/tv/A"})
	if prep.Error != "" {
		t.Fatalf("prepare: %s", prep.Error)
	}
	setArrayGateHook(t, busyGate("Mover is running (pid 5)"))
	st, err := c.ExecuteAutoGatherReal(domain.AutoGatherRealExecuteRequest{PreparationID: prep.PreparationID, ShowPath: "data/media/tv/A", Confirm: true})
	if err == nil || !strings.Contains(st.Error, "Mover") {
		t.Fatalf("execute must be refused, err=%v state=%+v", err, st)
	}
	time.Sleep(100 * time.Millisecond)
	if atomic.LoadInt32(&executed) != 0 {
		t.Fatal("no rsync may run while the array is busy")
	}
}

func TestStage3CRevalidationGateBlocksAsyncExecution(t *testing.T) {
	c := newCoreForRealTest()
	defer installRealCanonicalStub("data/media/tv/A", "disk1", 100)()
	var executed int32
	prevExec := autoGatherRealExecuteHook
	autoGatherRealExecuteHook = func(c *Core, plan *domain.Plan, targetPath string) gatherExecResult {
		atomic.AddInt32(&executed, 1)
		return gatherExecResult{outcome: gatherExecSuccess}
	}
	t.Cleanup(func() { autoGatherRealExecuteHook = prevExec })

	prep := c.PrepareAutoGatherReal(domain.AutoGatherRealPrepareRequest{ShowPath: "data/media/tv/A"})
	if prep.Error != "" {
		t.Fatalf("prepare: %s", prep.Error)
	}
	// Ready for the synchronous Execute check, busy for the async revalidation.
	var calls int32
	setArrayGateHook(t, func(c *Core) domain.AutoGatherArrayGate {
		if atomic.AddInt32(&calls, 1) == 1 {
			return domain.AutoGatherArrayGate{State: "STARTED"}
		}
		return domain.AutoGatherArrayGate{Busy: true, Reason: "parity check, sync or rebuild is running or paused"}
	})
	if _, err := c.ExecuteAutoGatherReal(domain.AutoGatherRealExecuteRequest{PreparationID: prep.PreparationID, ShowPath: "data/media/tv/A", Confirm: true}); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !waitForCondition(t, 2*time.Second, func() bool {
		return c.GetAutoGatherRealState().Phase == domain.AutoGatherRealPhaseFailed
	}) {
		t.Fatalf("phase=%q", c.GetAutoGatherRealState().Phase)
	}
	if !strings.Contains(c.GetAutoGatherRealState().Error, "parity") {
		t.Fatalf("error=%q", c.GetAutoGatherRealState().Error)
	}
	if atomic.LoadInt32(&executed) != 0 {
		t.Fatal("no rsync may run when revalidation finds the array busy")
	}
}

func TestStage3CPrepareRefusesPoolSources(t *testing.T) {
	c := newCoreForRealTest()
	prev := autoGatherRealCanonicalHook
	autoGatherRealCanonicalHook = func(c *Core, showPath, stage2Target string, stage2Move uint64) (autoGatherCanonicalBundle, bool) {
		b := stubRealCanonicalBundle(showPath, "disk1", 100)
		b.Plan = planWithPoolItem(showPath)
		return b, false
	}
	t.Cleanup(func() { autoGatherRealCanonicalHook = prev })
	prep := c.PrepareAutoGatherReal(domain.AutoGatherRealPrepareRequest{ShowPath: "data/media/tv/A"})
	if !strings.Contains(prep.Error, "data_cache") {
		t.Fatalf("prepare must refuse pool sources, got %q", prep.Error)
	}
}

func TestNonArraySourceDisks(t *testing.T) {
	if got := nonArraySourceDisks(arrayOnlyPlan("data/media/tv/A"), "/mnt/disk1"); len(got) != 0 {
		t.Fatalf("array-only plan: %v", got)
	}
	if got := nonArraySourceDisks(planWithPoolItem("data/media/tv/A"), "/mnt/disk1"); len(got) != 1 || got[0] != "data_cache" {
		t.Fatalf("pool plan: %v", got)
	}
	if got := nonArraySourceDisks(nil, "/mnt/disk1"); got != nil {
		t.Fatalf("nil plan: %v", got)
	}
}

// ---------- failure classification ----------

func TestClassifyGatherRealResultDistinguishesFailureFromStop(t *testing.T) {
	op := &domain.Operation{Commands: []*domain.Command{
		{Status: common.CmdStopped, Reason: "exit status 11 : Error in file I/O"},
	}}
	res := classifyGatherRealResult(op, 100, false)
	if res.outcome != gatherExecUncertain || !strings.Contains(res.reason, "file I/O") {
		t.Fatalf("rsync failure must be a failure with its reason, got %+v", res)
	}
	res = classifyGatherRealResult(op, 100, true)
	if res.outcome != gatherExecCancelled {
		t.Fatalf("requested stop must remain a cancellation, got %+v", res)
	}
	empty := &domain.Operation{Commands: []*domain.Command{{Status: common.CmdStopped}}}
	if res := classifyGatherRealResult(empty, 100, false); res.outcome != gatherExecUncertain || res.reason == "" {
		t.Fatalf("missing reason still needs a failure reason, got %+v", res)
	}
}

func TestStage3CRsyncFailureIsReportedAsFailed(t *testing.T) {
	c := newCoreForRealTest()
	defer installRealCanonicalStub("data/media/tv/A", "disk1", 100)()
	prevExec := autoGatherRealExecuteHook
	autoGatherRealExecuteHook = func(c *Core, plan *domain.Plan, targetPath string) gatherExecResult {
		op := &domain.Operation{Commands: []*domain.Command{{Status: common.CmdStopped, Reason: "No space left on device (rsync exit code 11)"}}}
		return classifyGatherRealResult(op, 100, c.autoGatherRealShouldStop())
	}
	t.Cleanup(func() { autoGatherRealExecuteHook = prevExec })

	prep := c.PrepareAutoGatherReal(domain.AutoGatherRealPrepareRequest{ShowPath: "data/media/tv/A"})
	if prep.Error != "" {
		t.Fatalf("prepare: %s", prep.Error)
	}
	if _, err := c.ExecuteAutoGatherReal(domain.AutoGatherRealExecuteRequest{PreparationID: prep.PreparationID, ShowPath: "data/media/tv/A", Confirm: true}); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !waitForCondition(t, 2*time.Second, func() bool {
		p := c.GetAutoGatherRealState().Phase
		return p == domain.AutoGatherRealPhaseFailed || p == domain.AutoGatherRealPhaseStopped
	}) {
		t.Fatal("did not finish")
	}
	st := c.GetAutoGatherRealState()
	if st.Phase != domain.AutoGatherRealPhaseFailed || !strings.Contains(st.Error, "No space left") {
		t.Fatalf("phase=%q error=%q (rsync failure must not look like a user stop)", st.Phase, st.Error)
	}
}

func TestControlledRsyncFailureIsReportedAsFailed(t *testing.T) {
	c := newCoreForControlledTest(t)
	installControlledShowHooks(t, 1, arrayOnlyPlan, func(c *Core, plan *domain.Plan, tp string) gatherExecResult {
		op := &domain.Operation{Commands: []*domain.Command{{Status: common.CmdStopped, Reason: "Error in file I/O (rsync exit code 11)"}}}
		return classifyGatherRealResult(op, 100, c.autoGatherRealShouldStop())
	})
	if _, err := c.StartAutoGatherControlled(domain.AutoGatherControlledStartRequest{Confirm: true, MaxShows: 1, MaxBytes: gib(50)}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if !waitForCondition(t, 3*time.Second, func() bool { return controlledTerminal(c) }) {
		t.Fatal("session did not end")
	}
	final := c.GetAutoGatherControlledState()
	if final.Phase != domain.AutoGatherControlledPhaseFailed || !strings.Contains(final.FailureReason, "file I/O") {
		t.Fatalf("phase=%q failure=%q", final.Phase, final.FailureReason)
	}
}

func TestScheduledSessionEndedByArrayBusyIsRecordedWithReason(t *testing.T) {
	c, clock := newCoreForScheduleTest(t)
	c.state.Unraid = newCoreForRealTest().state.Unraid
	if _, err := c.SetAutoGatherSchedule(domain.AutoGatherScheduleSetRequest{
		Enabled: true, Hour: 3, Minute: 0, Weekdays: []int{int(time.Monday)}, MaxShows: 3, MaxBytes: autoGatherScheduleDefaultBytes, Confirm: true,
	}); err != nil {
		t.Fatal(err)
	}
	var executed int32
	installControlledShowHooks(t, 3, arrayOnlyPlan, func(c *Core, plan *domain.Plan, tp string) gatherExecResult {
		atomic.AddInt32(&executed, 1)
		return gatherExecResult{outcome: gatherExecSuccess, moveBytes: 100}
	})
	setArrayGateHook(t, func(c *Core) domain.AutoGatherArrayGate {
		if atomic.LoadInt32(&executed) >= 1 {
			return domain.AutoGatherArrayGate{Busy: true, Reason: "Mover is running (pid 77)"}
		}
		return domain.AutoGatherArrayGate{State: "STARTED"}
	})

	clock.Set(time.Date(2026, 8, 24, 3, 0, 5, 0, time.Local))
	c.evaluateAutoGatherSchedule()
	if !waitForCondition(t, 5*time.Second, func() bool {
		return c.GetAutoGatherScheduleStatus().LastResult == domain.ScheduleResultStopped
	}) {
		st := c.GetAutoGatherScheduleStatus()
		t.Fatalf("lastResult=%q detail=%q", st.LastResult, st.LastResultDetail)
	}
	detail := c.GetAutoGatherScheduleStatus().LastResultDetail
	if !strings.Contains(detail, "array busy") || !strings.Contains(detail, "pid 77") || strings.Contains(detail, "operator requested") {
		t.Fatalf("detail=%q", detail)
	}
}
