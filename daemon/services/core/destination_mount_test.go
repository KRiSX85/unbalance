package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"unbalance/daemon/common"
	"unbalance/daemon/domain"
)

// Regressions for the destination mount identity carried by real Auto Gather
// transfers. The show below needs two rsync commands (disk2 and disk3 to
// disk8), runs through the production execution path, and rsync always copies
// correct content, so only the mount identity can keep a source.

// fakeMounts is a mutable kernel mount list for a set of temp disk roots.
type fakeMounts struct {
	t    *testing.T
	root string
	path string

	mu  sync.Mutex
	dst string // mountinfo line(s) for disk8
	id  string // mount ID that opening disk8 resolves to
	err error  // error identifying an open descriptor
}

const admittedDisk8 = "48 1 9:8 / %s rw,noatime - xfs /dev/md8p1 rw"

func newFakeMounts(t *testing.T, root string) *fakeMounts {
	t.Helper()
	m := &fakeMounts{t: t, root: root, path: filepath.Join(t.TempDir(), "mountinfo")}
	prevRoot, prevPath, prevID := arrayMountRoot, mountInfoPath, fdMountID
	arrayMountRoot, mountInfoPath = root, m.path
	fdMountID = func(int) (string, error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.id, m.err
	}
	t.Cleanup(func() { arrayMountRoot, mountInfoPath, fdMountID = prevRoot, prevPath, prevID })
	m.set("48", admittedDisk8)
	return m
}

// set replaces disk8's mount; %s in line is the mount point.
func (m *fakeMounts) set(id, line string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.id, m.dst = id, line
	if strings.Contains(line, "%s") {
		m.dst = fmt.Sprintf(line, filepath.Join(m.root, "disk8"))
	}
	if err := writeFileAtomic(m.path, []byte(unraidMounts(m.dst)), 0o644); err != nil {
		m.t.Error(err)
	}
}

// mountChanges are the ways the backing filesystem can stop being the admitted
// one while /mnt/disk8 still exists and holds the copied files.
var mountChanges = map[string]func(m *fakeMounts){
	"unmounted, plain folder left":   func(m *fakeMounts) { m.set("1", "") },
	"RAM filesystem mounted instead": func(m *fakeMounts) { m.set("90", "90 1 0:80 / %s rw - tmpfs tmpfs rw") },
	"RAM filesystem, same mount ID":  func(m *fakeMounts) { m.set("48", "48 1 0:80 / %s rw - tmpfs tmpfs rw") },
	"same source, other device":      func(m *fakeMounts) { m.set("48", "48 1 9:9 / %s rw - xfs /dev/md8p1 rw") },
	"same disk remounted":            func(m *fakeMounts) { m.set("99", "99 1 9:8 / %s rw,noatime - xfs /dev/md8p1 rw") },
	"covered by another mount":       func(m *fakeMounts) { m.set("90", admittedDisk8+"\n90 48 0:80 / /covered rw - tmpfs tmpfs rw") },
	"mount list unreadable":          func(m *fakeMounts) { mustRemove(m.t, m.path) },
	"mount list empty":               func(m *fakeMounts) { mustWriteFile(m.t, m.path, "") },
	"descriptor cannot be identified": func(m *fakeMounts) {
		m.mu.Lock()
		m.err = errors.New("fdinfo unavailable")
		m.mu.Unlock()
	},
}

func mustRemove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Error(err)
	}
}

type mountShow struct {
	h          *opHarness
	mounts     *fakeMounts
	plan       *domain.Plan
	target     string
	srcA, srcB string
}

func newMountShow(t *testing.T) *mountShow {
	t.Helper()
	h := newOpHarness(t, "disk2", "disk3", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1", "e02.mkv": "a2"})
	seedSource(t, h.roots["disk3"], showB, map[string]string{"e01.mkv": "b1"})
	target := h.roots["disk8"]
	return &mountShow{
		h: h, mounts: newFakeMounts(t, filepath.Dir(target)), target: target,
		srcA: filepath.Join(h.roots["disk2"], showA), srcB: filepath.Join(h.roots["disk3"], showB),
		plan: &domain.Plan{VDisks: map[string]*domain.VDisk{target: {Path: target, Bin: &domain.Bin{Size: 2, Items: []*domain.Item{
			{Location: h.roots["disk2"], Path: showA, Size: 1},
			{Location: h.roots["disk3"], Path: showB, Size: 1},
		}}}}},
	}
}

func (s *mountShow) execute() (gatherExecResult, *domain.Operation) {
	res := s.h.c.executeGatherPlanRealSync(s.plan, s.target)
	return res, lastHistoryOperation(s.h)
}

func lastHistoryOperation(h *opHarness) *domain.Operation {
	if len(h.c.state.History.Order) == 0 {
		return nil
	}
	return h.c.state.History.Items[h.c.state.History.Order[0]]
}

func assertSourceKept(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		if !exists(filepath.Join(dir, name)) {
			t.Fatalf("source %s was deleted", filepath.Join(dir, name))
		}
	}
}

func onRsync(t *testing.T, after func(run int)) {
	t.Helper()
	prev := rsyncRunHook
	run := 0
	rsyncRunHook = func(c *Core, op *domain.Operation, cmd *domain.Command, args []string) (uint64, error) {
		n, err := prev(c, op, cmd, args)
		run++
		after(run)
		return n, err
	}
	t.Cleanup(func() { rsyncRunHook = prev })
}

func TestAutoGatherUnchangedMountCompletesWholeShow(t *testing.T) {
	s := newMountShow(t)
	res, op := s.execute()
	if res.outcome != gatherExecSuccess || len(s.h.runs()) != 2 {
		t.Fatalf("unchanged mount must succeed: %+v runs=%v", res, s.h.runs())
	}
	for _, dir := range []string{s.srcA, s.srcB} {
		if exists(dir) {
			t.Fatalf("verified source must be removed: %s", dir)
		}
	}
	for _, cmd := range op.Commands {
		if cmd.Status != common.CmdCompleted || cmd.Transferred != cmd.Size || cmd.Retained != 0 {
			t.Fatalf("accounting must be unchanged: %+v", cmd)
		}
	}
}

func TestAutoGatherMountChangedBetweenCommandsStopsShow(t *testing.T) {
	for name, change := range mountChanges {
		t.Run(name, func(t *testing.T) {
			s := newMountShow(t)
			var once sync.Once
			setVerifiedDeleteHook(t, func(stage, rel string) {
				if stage == "after-removal" { // command 1 is completely finished
					once.Do(func() { change(s.mounts) })
				}
			})
			res, op := s.execute()
			if len(s.h.runs()) != 1 {
				t.Fatalf("rsync must not run on a changed destination: %v", s.h.runs())
			}
			assertSourceKept(t, s.srcB, "e01.mkv")
			if exists(filepath.Join(s.target, showB)) {
				t.Fatal("nothing may be written to the changed destination")
			}
			if res.outcome != gatherExecUncertain || !strings.Contains(res.reason, "destination disk") {
				t.Fatalf("the show must fail with the reason: %+v", res)
			}
			if op.Commands[0].Status != common.CmdCompleted || op.Commands[1].Status != common.CmdStopped || op.Commands[1].Transferred != 0 {
				t.Fatalf("statuses must be honest: %+v %+v", op.Commands[0], op.Commands[1])
			}
		})
	}
}

func TestAutoGatherMountChangedDuringRsyncKeepsSource(t *testing.T) {
	for name, change := range mountChanges {
		t.Run(name, func(t *testing.T) {
			s := newMountShow(t)
			onRsync(t, func(run int) {
				if run == 1 {
					change(s.mounts) // the copy is complete and its content is correct
				}
			})
			res, op := s.execute()
			assertSourceKept(t, s.srcA, "e01.mkv", "e02.mkv")
			assertSourceKept(t, s.srcB, "e01.mkv")
			if len(s.h.runs()) != 1 || res.outcome != gatherExecUncertain || !strings.Contains(res.reason, "destination disk") {
				t.Fatalf("show must stop and fail: %+v runs=%v", res, s.h.runs())
			}
			cmd := op.Commands[0]
			if cmd.Status != common.CmdFlagged || cmd.Removed != 0 || cmd.Retained == 0 || cmd.Transferred != cmd.Size {
				t.Fatalf("completed rsync bytes are kept, nothing removed: %+v", cmd)
			}
		})
	}
}

func TestAutoGatherMountChangedAfterVerificationKeepsSource(t *testing.T) {
	// Every point between a successful content check and the first unlink.
	for _, stage := range []string{"after-verify", "before-dir-sync", "before-unlink", "before-quarantine", "after-quarantine"} {
		for name, change := range mountChanges {
			t.Run(stage+"/"+name, func(t *testing.T) {
				s := newMountShow(t)
				var once sync.Once
				setVerifiedDeleteHook(t, func(at, rel string) {
					if at == stage {
						once.Do(func() { change(s.mounts) })
					}
				})
				res, op := s.execute()
				assertSourceKept(t, s.srcA, "e01.mkv", "e02.mkv")
				assertSourceKept(t, s.srcB, "e01.mkv")
				if left := quarantineFilesUnder(t, s.h.roots["disk2"]); len(left) != 0 {
					t.Fatalf("quarantined names must be restored: %v", left)
				}
				if cmd := op.Commands[0]; cmd.Status != common.CmdFlagged || cmd.Removed != 0 {
					t.Fatalf("nothing may be removed: %+v", cmd)
				}
				if res.outcome != gatherExecUncertain || !strings.Contains(res.reason, "destination disk") || len(s.h.runs()) != 1 {
					t.Fatalf("show must fail with the reason: %+v runs=%v", res, s.h.runs())
				}
			})
		}
	}
}

func TestAutoGatherChangedMountIsNotHashed(t *testing.T) {
	s := newMountShow(t)
	onRsync(t, func(run int) { mountChanges["unmounted, plain folder left"](s.mounts) })
	var hashed atomic.Int32
	setContentHashHook(t, func(side, path string, chunk int) error {
		hashed.Add(1)
		return nil
	})
	s.execute()
	if n := hashed.Load(); n != 0 {
		t.Fatalf("content on the wrong filesystem proves nothing and must not be read: %d reads", n)
	}
	assertSourceKept(t, s.srcA, "e01.mkv", "e02.mkv")
}

func TestAutoGatherMountChangeKeepsEmptySourceFolders(t *testing.T) {
	s := newMountShow(t)
	empty := "data/media/tv/ShowA/Extras"
	mustMkdirAll(t, filepath.Join(s.h.roots["disk2"], empty))
	s.plan.VDisks[s.target].Bin.Items[0].Path = empty // no files, so no per-file check
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "after-verify" {
			mountChanges["unmounted, plain folder left"](s.mounts)
		}
	})
	res, op := s.execute()
	if !exists(filepath.Join(s.h.roots["disk2"], empty)) || op.Commands[0].Removed != 0 || res.outcome != gatherExecUncertain {
		t.Fatalf("nothing may be removed: %+v %+v", res, op.Commands[0])
	}
}

func TestAutoGatherMountChangedPartWayThroughRemovalHalts(t *testing.T) {
	s := newMountShow(t)
	setVerifiedDeleteHook(t, func(stage, rel string) {
		if stage == "before-unlink" && filepath.Base(rel) == "e02.mkv" {
			mountChanges["unmounted, plain folder left"](s.mounts)
		}
	})
	_, op := s.execute()
	assertSourceKept(t, s.srcA, "e02.mkv")
	if exists(filepath.Join(s.srcA, "e01.mkv")) || op.Commands[0].Removed != 1 || !strings.Contains(op.Commands[0].Reason, "partial deletion: removed 1 of") {
		t.Fatalf("partial removal must be reported honestly: %+v", op.Commands[0])
	}
	if len(s.h.runs()) != 1 {
		t.Fatalf("the show must stop: %v", s.h.runs())
	}
}

func TestAutoGatherNotAdmittedWithoutMountIdentity(t *testing.T) {
	for name, change := range mountChanges {
		if name == "same disk remounted" || name == "same source, other device" {
			continue // valid mounts of disk 8 at admission time
		}
		t.Run(name, func(t *testing.T) {
			s := newMountShow(t)
			change(s.mounts)
			res, _ := s.execute()
			if res.outcome != gatherExecUncertain || !strings.Contains(res.reason, "destination") || len(s.h.runs()) != 0 {
				t.Fatalf("must be refused before any rsync: %+v runs=%v", res, s.h.runs())
			}
			assertSourceKept(t, s.srcA, "e01.mkv", "e02.mkv")
			assertSourceKept(t, s.srcB, "e01.mkv")
		})
	}
}

// operationResponse is the body GET /api/operation returns (the handler
// serializes GetOperation directly).
func operationResponse(t *testing.T, c *Core) string {
	t.Helper()
	data, err := json.Marshal(c.GetOperation())
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestAutoGatherRefusedAdmissionPublishesNoOperation(t *testing.T) {
	s := newMountShow(t)
	mountChanges["unmounted, plain folder left"](s.mounts)
	res, _ := s.execute()
	if res.outcome != gatherExecUncertain || !strings.Contains(res.reason, "destination disk mount cannot be confirmed") {
		t.Fatalf("admission must be refused: %+v", res)
	}
	if got := operationResponse(t, s.h.c); got != "null" {
		t.Fatalf("a refused operation must not stay active: %s", got)
	}
	if len(s.h.runs()) != 0 || len(s.h.c.state.History.Items) != 0 || len(s.h.c.state.History.Order) != 0 {
		t.Fatalf("no rsync and no History entry: runs=%v history=%v", s.h.runs(), s.h.c.state.History.Order)
	}
	if s.h.c.state.Status != common.OpNeutral || s.h.c.autoGatherRealExec {
		t.Fatalf("ownership must be released: status=%d exec=%v", s.h.c.state.Status, s.h.c.autoGatherRealExec)
	}

	// Nothing is left behind that would affect the next, healthy attempt.
	s.mounts.set("48", admittedDisk8)
	if res, _ := s.execute(); res.outcome != gatherExecSuccess || len(s.h.runs()) != 2 {
		t.Fatalf("a later attempt must run normally: %+v runs=%v", res, s.h.runs())
	}
}

func TestAutoGatherAdmittedOperationIsPublishedWhileItRuns(t *testing.T) {
	s := newMountShow(t)
	var during []string
	onRsync(t, func(run int) { during = append(during, operationResponse(t, s.h.c)) })
	res, op := s.execute()
	if res.outcome != gatherExecSuccess || len(during) != 2 {
		t.Fatalf("must run normally: %+v rsync calls=%d", res, len(during))
	}
	for i, body := range during {
		if !strings.Contains(body, op.ID) || !strings.Contains(body, showA) || !strings.Contains(body, showB) {
			t.Fatalf("command %d: the running operation must be visible: %s", i+1, body)
		}
	}
	if got := operationResponse(t, s.h.c); got != "null" || len(s.h.c.state.History.Order) != 1 {
		t.Fatalf("a finished operation moves to History: active=%s history=%v", got, s.h.c.state.History.Order)
	}
}

func TestAutoGatherCommandWithoutIdentityIsRefused(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1"})
	h.c.autoGatherRealExec = true
	t.Cleanup(func() { h.c.autoGatherRealExec = false })
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA})
	h.run(t, op, "Move")
	if len(h.runs()) != 0 || op.Commands[0].Status != common.CmdStopped || !strings.Contains(op.Commands[0].Reason, "destination disk") {
		t.Fatalf("a real Auto Gather command without an identity must not run: %+v runs=%v", op.Commands[0], h.runs())
	}
}

// Verified deletion must check the folder it actually opened, not only the path.
func TestPinnedDestinationOnAnotherMountIsRefused(t *testing.T) {
	s := newMountShow(t)
	admitted, err := destinationMount(s.target)
	if err != nil {
		t.Fatal(err)
	}
	if err := simulateRsync(s.h.roots["disk2"], showA, s.target, false); err != nil {
		t.Fatal(err)
	}
	cmd := &domain.Command{Src: s.h.roots["disk2"], Dst: s.target, Entry: showA}
	// The path resolves to the admitted mount, but the folder pinned for
	// verification belongs to another one. destinationMount asks first and the
	// pinned root second at each check.
	calls := 0
	fdMountID = func(int) (string, error) {
		calls++
		if calls%2 == 0 {
			return "77", nil
		}
		return "48", nil
	}
	res, err := verifiedRemoveSource(cmd, deletionOptions{NoSnapshot: true, DestMount: &admitted})
	if err != nil {
		t.Fatal(err)
	}
	if res.Complete() || len(res.Removed) != 0 || !retainedContains(res, "destination disk") {
		t.Fatalf("a pinned folder on another mount must be refused: %+v", res)
	}
	assertSourceKept(t, s.srcA, "e01.mkv", "e02.mkv")
}

func TestManualMoveAndHistoryDoNotUseMountIdentity(t *testing.T) {
	h := newOpHarness(t, "disk2", "disk8")
	seedSource(t, h.roots["disk2"], showA, map[string]string{"e01.mkv": "a1"})
	m := newFakeMounts(t, filepath.Dir(h.roots["disk8"]))
	mustRemove(t, m.path) // no mount information at all
	op := h.moveOp(common.OpGatherMove, false, "disk8", [2]string{"disk2", showA})
	h.run(t, op, "Move")
	if op.Commands[0].Status != common.CmdCompleted || exists(filepath.Join(h.roots["disk2"], showA)) {
		t.Fatalf("manual Move behaviour must be unchanged: %+v", op.Commands[0])
	}

	op.Commands[0].DstMount = &domain.MountIdentity{ID: "48", Source: "/dev/md8p1"}
	data, err := json.Marshal(op)
	if err != nil || strings.Contains(string(data), "md8p1") {
		t.Fatalf("the identity must never be written to history: %v %s", err, data)
	}
	if replay, err := cloneOperation(*op); err != nil || replay.Commands[0].DstMount != nil {
		t.Fatalf("a replay must not inherit an old identity: %v", err)
	}
}
