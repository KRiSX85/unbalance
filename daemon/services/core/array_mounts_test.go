package core

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/ini.v1"

	"unbalance/daemon/common"
	"unbalance/daemon/domain"
)

// Regression tests for the data-disk mount check in the array gate: a disk
// can report DISK_OK while its filesystem is not mounted, and an existing
// /mnt/diskN folder is then only a folder on Unraid's RAM root filesystem.

type diskFixture struct{ name, kind, status string }

func disksIni(t *testing.T, disks ...diskFixture) *ini.File {
	t.Helper()
	var b strings.Builder
	for _, d := range disks {
		fmt.Fprintf(&b, "[%q]\nname=%q\ntype=%q\nstatus=%q\n", d.name, d.name, d.kind, d.status)
	}
	file, err := ini.Load([]byte(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	return file
}

// unraidMounts follows the layout of an Unraid 7 host: a RAM root filesystem,
// array disks on /dev/mdNp1, pools, and the user-share FUSE mounts.
func unraidMounts(diskLines ...string) string {
	lines := []string{
		"1 1 0:2 / / rw shared:1 - rootfs rootfs rw,size=65800000k",
		"25 1 0:23 / /mnt/disks rw,relatime shared:9 - tmpfs tmpfs rw,size=1024k",
		"26 1 0:24 / /mnt/remotes rw,relatime shared:10 - tmpfs tmpfs rw,size=1024k",
		"60 1 0:50 / /mnt/data_cache rw,noatime shared:40 - zfs data_cache rw,xattr",
	}
	lines = append(lines, diskLines...)
	lines = append(lines,
		"90 1 0:60 / /mnt/user0 rw,nosuid,nodev,noatime shared:70 - fuse.shfs shfs rw",
		"91 1 0:61 / /mnt/user rw,nosuid,nodev,noatime shared:71 - fuse.shfs shfs rw")
	return strings.Join(lines, "\n") + "\n"
}

func xfsMount(n int) string {
	return fmt.Sprintf("%d 1 9:%d / /mnt/disk%d rw,noatime,nouuid shared:%d - xfs /dev/md%dp1 rw,attr2,inode64", 40+n, n, n, 20+n, n)
}

func okDisks(n int) []diskFixture {
	disks := []diskFixture{{"parity", "Parity", "DISK_OK"}}
	for i := 1; i <= n; i++ {
		disks = append(disks, diskFixture{fmt.Sprintf("disk%d", i), "Data", "DISK_OK"})
	}
	return append(disks, diskFixture{"data_cache", "Cache", "DISK_OK"}, diskFixture{"flash", "Flash", "DISK_OK"})
}

func TestMountedDataDisksPass(t *testing.T) {
	many := []string{}
	for i := 1; i <= 18; i++ {
		many = append(many, xfsMount(i))
	}
	cases := map[string]struct {
		disks  []diskFixture
		mounts []string
	}{
		"18 XFS disks":                   {okDisks(18), many},
		"older device name without p1":   {okDisks(1), []string{"41 1 9:1 / /mnt/disk1 rw - xfs /dev/md1 rw"}},
		"encrypted":                      {okDisks(1), []string{"41 1 254:0 / /mnt/disk1 rw shared:2 master:1 - xfs /dev/mapper/md1p1 rw"}},
		"btrfs":                          {okDisks(1), []string{"41 1 0:44 / /mnt/disk1 rw - btrfs /dev/md1p1 rw,space_cache=v2"}},
		"ZFS array disk (pool is disk1)": {okDisks(1), []string{"41 1 0:44 / /mnt/disk1 rw - zfs disk1 rw,xattr"}},
		"empty slots are ignored": {
			append(okDisks(1), diskFixture{"disk2", "Data", "DISK_NP"}, diskFixture{"parity2", "Parity", "DISK_NP"}),
			[]string{xfsMount(1)},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := dataDiskMountIssues(disksIni(t, tc.disks...), unraidMounts(tc.mounts...)); len(got) != 0 {
				t.Fatalf("mounted disks must pass, got %v", got)
			}
		})
	}
}

func TestUnverifiedDataDiskMountsAreReported(t *testing.T) {
	cases := map[string]struct{ disk2, want string }{
		"not mounted":                       {"", "disk2: not mounted at /mnt/disk2"},
		"RAM filesystem mounted there":      {"42 1 0:70 / /mnt/disk2 rw - tmpfs tmpfs rw", "disk2: /mnt/disk2 is not"},
		"another array disk mounted there":  {"42 1 9:1 / /mnt/disk2 rw - xfs /dev/md1p1 rw", "disk2: /mnt/disk2 is not"},
		"disk 20 is not disk 2":             {"42 1 9:20 / /mnt/disk2 rw - xfs /dev/md20p1 rw", "disk2: /mnt/disk2 is not"},
		"unassigned device mounted there":   {"42 1 8:17 / /mnt/disk2 rw - xfs /dev/sdb1 rw", "disk2: /mnt/disk2 is not"},
		"another ZFS pool mounted there":    {"42 1 0:71 / /mnt/disk2 rw - zfs data_cache rw", "disk2: /mnt/disk2 is not"},
		"only a folder of the disk (bind)":  {"42 1 9:2 /data /mnt/disk2 rw - xfs /dev/md2p1 rw", "disk2: /mnt/disk2 is not"},
		"mounted elsewhere only":            {"42 1 9:2 / /mnt/disks/disk2 rw - xfs /dev/md2p1 rw", "disk2: not mounted at /mnt/disk2"},
		"similar name mounted, not disk2":   {"42 1 9:22 / /mnt/disk22 rw - xfs /dev/md22p1 rw", "disk2: not mounted at /mnt/disk2"},
		"something mounted on top of it":    {xfsMount(2) + "\n92 42 0:72 / /mnt/disk2 rw - tmpfs tmpfs rw", "disk2: /mnt/disk2 has more than one mount"},
		"truncated line":                    {"42 1 9:2 / /mnt/disk2 rw shared:22 -", "disk2: not mounted at /mnt/disk2"},
		"line without the source separator": {"42 1 9:2 / /mnt/disk2 rw shared:22 xfs /dev/md2p1 rw", "disk2: not mounted at /mnt/disk2"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := dataDiskMountIssues(disksIni(t, okDisks(2)...), unraidMounts(xfsMount(1), tc.disk2))
			if len(got) != 1 || !strings.HasPrefix(got[0], tc.want) {
				t.Fatalf("got %v want one issue starting %q", got, tc.want)
			}
		})
	}
	t.Run("every affected disk is named", func(t *testing.T) {
		got := dataDiskMountIssues(disksIni(t, okDisks(4)...), unraidMounts(xfsMount(1), xfsMount(3)))
		if len(got) != 2 || !strings.HasPrefix(got[0], "disk2:") || !strings.HasPrefix(got[1], "disk4:") {
			t.Fatalf("got %v", got)
		}
	})
	t.Run("data disk with an unexpected name", func(t *testing.T) {
		got := dataDiskMountIssues(disksIni(t, diskFixture{"array1", "Data", "DISK_OK"}), unraidMounts(xfsMount(1)))
		if len(got) != 1 || !strings.HasPrefix(got[0], "array1:") {
			t.Fatalf("got %v", got)
		}
	})
}

// useMountInfo points the production check at a fixture file.
func useMountInfo(t *testing.T, content string) (path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "mountinfo")
	mustWriteFile(t, path, content)
	prev := mountInfoPath
	mountInfoPath = path
	t.Cleanup(func() { mountInfoPath = prev })
	return path
}

func TestArrayHealthMissingMountInformationFailsClosed(t *testing.T) {
	file := disksIni(t, okDisks(2)...)
	useMountInfo(t, "")
	if got := arrayHealthIssues(file); len(got) == 0 || !strings.Contains(got[0], "disk1") {
		t.Fatalf("an empty mount list must block: %v", got)
	}
	mountInfoPath = filepath.Join(t.TempDir(), "missing")
	if got := arrayHealthIssues(file); len(got) != 1 || !strings.Contains(got[0], "data disk mounts cannot be verified") {
		t.Fatalf("an unreadable mount list must block: %v", got)
	}
}

func TestArrayHealthKeepsDiskStatusIssues(t *testing.T) {
	useMountInfo(t, unraidMounts(xfsMount(1), xfsMount(2)))
	disks := okDisks(2)
	if got := arrayHealthIssues(disksIni(t, disks...)); len(got) != 0 {
		t.Fatalf("healthy mounted array must pass: %v", got)
	}
	disks[0].status, disks[2].status = "DISK_DSBL", "DISK_INVALID" // parity, disk2
	got := strings.Join(arrayHealthIssues(disksIni(t, disks...)), "|")
	if got != "disk2: DISK_INVALID|parity: DISK_DSBL" {
		t.Fatalf("status issues must be unchanged: %q", got)
	}
	if got := arrayHealthIssues(nil); len(got) == 0 {
		t.Fatal("missing disks.ini must still fail closed")
	}
}

// The folder's existence must not matter. Here the folder really exists or
// not under a temp mount root; only the mount list decides.
func TestExistingFolderIsNotEvidenceOfAMount(t *testing.T) {
	for _, folder := range []bool{false, true} {
		t.Run(fmt.Sprintf("folder exists=%v", folder), func(t *testing.T) {
			root := t.TempDir()
			prev := arrayMountRoot
			arrayMountRoot = root
			t.Cleanup(func() { arrayMountRoot = prev })
			if folder {
				mustMkdirAll(t, filepath.Join(root, "disk1"))
			}
			if got := dataDiskMountIssues(disksIni(t, okDisks(1)...), unraidMounts()); len(got) != 1 || !strings.HasPrefix(got[0], "disk1: not mounted at "+root) {
				t.Fatalf("got %v", got)
			}
			mounted := fmt.Sprintf("41 1 9:1 / %s rw - xfs /dev/md1p1 rw", filepath.Join(root, "disk1"))
			if got := dataDiskMountIssues(disksIni(t, okDisks(1)...), unraidMounts(mounted)); len(got) != 0 {
				t.Fatalf("mounted must pass: %v", got)
			}
		})
	}
}

// ---------- through the real gate to every Auto Gather path ----------

// useMountGate runs the production gate with disk health taken from fixtures;
// the returned switch unmounts disk2, which keeps reporting DISK_OK.
func useMountGate(t *testing.T) (setUnmounted func(bool)) {
	t.Helper()
	path := useMountInfo(t, unraidMounts(xfsMount(1), xfsMount(2)))
	file := disksIni(t, okDisks(2)...)
	setArrayGateHook(t, nil)
	prev := autoGatherStrictRefreshHook
	autoGatherStrictRefreshHook = func(c *Core) (*domain.Unraid, error) {
		u := domain.Unraid{}
		if c.state.Unraid != nil {
			u = *c.state.Unraid
		}
		u.State, u.ResyncKnown = "STARTED", true
		u.ArrayDiskIssues = arrayHealthIssues(file)
		return &u, nil
	}
	t.Cleanup(func() { autoGatherStrictRefreshHook = prev })
	return func(unmounted bool) {
		content := unraidMounts(xfsMount(1), xfsMount(2))
		if unmounted {
			content = unraidMounts(xfsMount(1))
		}
		// Replace atomically: the gate may be reading from another goroutine.
		if err := writeFileAtomic(path, []byte(content), 0o644); err != nil {
			t.Error(err)
		}
	}
}

const unmountedReason = "array disk not healthy: disk2: not mounted at /mnt/disk2"

func TestUnmountedDiskReachesArrayGate(t *testing.T) {
	setUnmounted := useMountGate(t)
	c := newCoreForRealTest()
	if g := c.AutoGatherArrayGate(); g.Busy {
		t.Fatalf("healthy mounted array must pass: %+v", g)
	}
	setUnmounted(true)
	if g := c.AutoGatherArrayGate(); !g.Busy || !strings.Contains(g.Reason, unmountedReason) || len(g.DiskIssues) != 1 {
		t.Fatalf("unmounted disk must block and be named: %+v", g)
	}
}

func TestUnmountedDiskBlocksPrepareAndExecute(t *testing.T) {
	setUnmounted := useMountGate(t)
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

	setUnmounted(true)
	if prep := c.PrepareAutoGatherReal(domain.AutoGatherRealPrepareRequest{ShowPath: show}); !strings.Contains(prep.Error, unmountedReason) {
		t.Fatalf("PREPARE must be refused: %q", prep.Error)
	}
	setUnmounted(false)
	prep := c.PrepareAutoGatherReal(domain.AutoGatherRealPrepareRequest{ShowPath: show})
	if prep.Error != "" || !prep.CanExecuteNow {
		t.Fatalf("PREPARE must succeed when mounted: %+v", prep)
	}
	setUnmounted(true)
	if st := c.GetAutoGatherRealState(); st.Prepared == nil || st.Prepared.CanExecuteNow || !containsSubstring(st.Prepared.ExecutionBlockedReasons, unmountedReason) {
		t.Fatalf("canExecuteNow must be false: %+v", st.Prepared)
	}
	st, err := c.ExecuteAutoGatherReal(domain.AutoGatherRealExecuteRequest{PreparationID: prep.PreparationID, ShowPath: show, Confirm: true})
	if err == nil || !strings.Contains(st.Error, unmountedReason) {
		t.Fatalf("EXECUTE must be refused: err=%v state=%+v", err, st)
	}
	time.Sleep(50 * time.Millisecond)
	if atomic.LoadInt32(&executed) != 0 {
		t.Fatal("nothing may be transferred")
	}
}

func TestUnmountedDiskBlocksControlledStart(t *testing.T) {
	useMountGate(t)(true)
	c := newCoreForControlledTest(t)
	st, err := c.StartAutoGatherControlled(domain.AutoGatherControlledStartRequest{Confirm: true, MaxShows: 1, MaxBytes: gib(1)})
	if err == nil || !strings.Contains(st.Error, unmountedReason) {
		t.Fatalf("expected refusal: err=%v state=%+v", err, st)
	}
	if c.autoGatherControlledRun != nil || c.state.Status != common.OpNeutral || controlledMarkerExists(c) {
		t.Fatal("a refused start must leave no session, status or marker")
	}
}

func TestDiskUnmountedMidRunEndsControlledRunBeforeNextShow(t *testing.T) {
	setUnmounted := useMountGate(t)
	c := newCoreForControlledTest(t)
	var executed int32
	installControlledShowHooks(t, 3, arrayOnlyPlan, func(c *Core, plan *domain.Plan, tp string) gatherExecResult {
		atomic.AddInt32(&executed, 1)
		setUnmounted(true)
		return gatherExecResult{outcome: gatherExecSuccess, moveBytes: 100}
	})
	if _, err := c.StartAutoGatherControlled(domain.AutoGatherControlledStartRequest{Confirm: true, MaxShows: 3, MaxBytes: gib(50)}); err != nil {
		t.Fatal(err)
	}
	if !waitForCondition(t, 3*time.Second, func() bool { return controlledTerminal(c) }) {
		t.Fatal("session did not end")
	}
	final := c.GetAutoGatherControlledState()
	if atomic.LoadInt32(&executed) != 1 || final.Phase != domain.AutoGatherControlledPhaseStopped || !strings.Contains(final.EndReason, unmountedReason) {
		t.Fatalf("executed=%d phase=%q endReason=%q", atomic.LoadInt32(&executed), final.Phase, final.EndReason)
	}
	waitForCondition(t, time.Second, func() bool { return !controlledMarkerExists(c) })
}

func TestUnmountedDiskSkipsScheduledRun(t *testing.T) {
	useMountGate(t)(true)
	c, clock := newCoreForScheduleTest(t)
	if _, err := c.SetAutoGatherSchedule(domain.AutoGatherScheduleSetRequest{
		Enabled: true, Hour: 3, Minute: 0, Weekdays: []int{int(time.Monday)}, MaxShows: 1, MaxBytes: autoGatherScheduleDefaultBytes, Confirm: true,
	}); err != nil {
		t.Fatal(err)
	}
	clock.Set(time.Date(2026, 8, 24, 3, 0, 5, 0, time.Local))
	c.evaluateAutoGatherSchedule()
	st := c.GetAutoGatherScheduleStatus()
	if st.LastResult != domain.ScheduleResultSkippedArrayBusy || !strings.Contains(st.LastResultDetail, unmountedReason) || c.autoGatherControlledRun != nil {
		t.Fatalf("result=%q detail=%q", st.LastResult, st.LastResultDetail)
	}
}

// Parity and Mover checks still apply when every disk is mounted.
func TestMountCheckPreservesParityAndMoverGates(t *testing.T) {
	useMountGate(t)
	c := newCoreForRealTest()
	inner := autoGatherStrictRefreshHook
	prevMover := moverActiveHook
	t.Cleanup(func() { moverActiveHook = prevMover })

	moverActiveHook = func() (bool, string) { return true, "Mover is running (pid 9)" }
	if g := c.AutoGatherArrayGate(); !g.Busy || !strings.Contains(g.Reason, "pid 9") {
		t.Fatalf("Mover must still block: %+v", g)
	}
	moverActiveHook = prevMover
	autoGatherStrictRefreshHook = func(c *Core) (*domain.Unraid, error) {
		u, err := inner(c)
		u.ResyncPos = 42
		return u, err
	}
	if g := c.AutoGatherArrayGate(); !g.Busy || !strings.Contains(g.Reason, "parity") {
		t.Fatalf("paused parity must still block: %+v", g)
	}
}
