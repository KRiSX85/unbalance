package core

import (
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"unbalance/daemon/common"
	"unbalance/daemon/domain"
)

// Regression tests for the Stage 3C PREPARE response: sourceDisks must name
// the disks the move transfers FROM, and executable (plan feasibility) is
// distinct from canExecuteNow (current permission).

// splitShowBundle models a real Gather plan for a show split across disks.
// Each candidate VDisk's Bin holds the items that would move ONTO that disk,
// i.e. items located on the other disks. The old derivation read the
// non-target Bins and so reported the target as a source.
func splitShowBundle(showPath, targetDisk string, sourceDisks []string, moveBytes uint64) autoGatherCanonicalBundle {
	all := append([]string{targetDisk}, sourceDisks...)
	vdisks := map[string]*domain.VDisk{}
	for _, candidate := range all {
		path := "/mnt/" + candidate
		bin := &domain.Bin{}
		for _, other := range all {
			if other == candidate {
				continue
			}
			loc := "/mnt/" + other
			bin.Items = append(bin.Items, &domain.Item{Location: loc, Name: "Season 02", Path: loc + "/" + showPath + "/Season 02", Size: moveBytes})
			bin.Size += moveBytes
		}
		vdisks[path] = &domain.VDisk{Path: path, Bin: bin}
	}
	targets := []domain.AutoGatherCanonicalTarget{{
		DiskName: targetDisk, DiskPath: "/mnt/" + targetDisk,
		IsPhysicalArrayDisk: true, CanonicalEligible: true,
		MeetsPreferredFreeFloor: true, CanonicalBytesToMove: vdisks["/mnt/"+targetDisk].Bin.Size,
		FreeBytes: gib(50), ProjectedFreeBytes: gib(40),
	}}
	for _, src := range sourceDisks {
		targets = append(targets, domain.AutoGatherCanonicalTarget{DiskName: src, DiskPath: "/mnt/" + src, IsPhysicalArrayDisk: true})
	}
	return autoGatherCanonicalBundle{
		Result: domain.AutoGatherCanonicalPlanResult{
			ShowPath:                   showPath,
			CanonicalRecommendedTarget: targetDisk,
			CanonicalMoveBytes:         vdisks["/mnt/"+targetDisk].Bin.Size,
			CanonicalTargets:           targets,
		},
		Plan: &domain.Plan{ChosenFolders: []string{showPath}, VDisks: vdisks},
	}
}

func newCoreForSplitShow(t *testing.T, showPath, target string, sources []string) *Core {
	t.Helper()
	c := newCoreForRealTest()
	disks := []*domain.Disk{}
	for _, name := range append([]string{target}, sources...) {
		disks = append(disks, &domain.Disk{Name: name, Path: "/mnt/" + name, Type: "Data", Size: gib(100), Free: gib(50)})
	}
	c.state.Unraid.Disks = disks
	prev := autoGatherRealCanonicalHook
	autoGatherRealCanonicalHook = func(c *Core, path, stage2 string, stage2Move uint64) (autoGatherCanonicalBundle, bool) {
		return splitShowBundle(showPath, target, sources, gib(1)), false
	}
	t.Cleanup(func() { autoGatherRealCanonicalHook = prev })
	return c
}

func TestPrepareSourceDisksNameTheTransferSource(t *testing.T) {
	const show = "data/media/tv/Split"
	cases := []struct {
		name    string
		target  string
		sources []string
	}{
		{"target disk8, source disk10", "disk8", []string{"disk10"}},
		{"target disk10, source disk8", "disk10", []string{"disk8"}},
		{"three disks", "disk8", []string{"disk10", "disk3"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newCoreForSplitShow(t, show, tc.target, tc.sources)
			prep := c.PrepareAutoGatherReal(domain.AutoGatherRealPrepareRequest{ShowPath: show})
			if prep.Error != "" {
				t.Fatalf("prepare failed: %s", prep.Error)
			}
			want := append([]string(nil), tc.sources...)
			sortStrings(want)
			if prep.CanonicalTargetDisk != tc.target {
				t.Fatalf("target=%s want %s", prep.CanonicalTargetDisk, tc.target)
			}
			if !reflect.DeepEqual(prep.SourceDisks, want) {
				t.Fatalf("sourceDisks=%v want %v (must never include the target)", prep.SourceDisks, want)
			}
			for _, d := range prep.SourceDisks {
				if d == tc.target {
					t.Fatalf("target %s listed as a source", d)
				}
			}
			if prep.PlanFingerprint == nil || !reflect.DeepEqual(prep.PlanFingerprint.SourceDisks, prep.SourceDisks) {
				t.Fatalf("fingerprint sources %v must equal response %v", prep.PlanFingerprint, prep.SourceDisks)
			}
			for _, item := range prep.PlanFingerprint.Items {
				if item.SourceDisk == tc.target {
					t.Fatalf("fingerprint item transfers from the target: %+v", item)
				}
			}
			c.autoGatherMu.RLock()
			stored := c.autoGatherRealPrepared
			c.autoGatherMu.RUnlock()
			if stored == nil || !reflect.DeepEqual(stored.SourceDisks, want) {
				t.Fatalf("stored preparation sources=%v want %v", stored, want)
			}
		})
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func TestPrepareExecutableVersusCanExecuteNowUnderGlobalDryRun(t *testing.T) {
	const show = "data/media/tv/Split"
	c := newCoreForSplitShow(t, show, "disk8", []string{"disk10"})
	c.ctx.DryRun = true

	prep := c.PrepareAutoGatherReal(domain.AutoGatherRealPrepareRequest{ShowPath: show})
	if prep.Error != "" {
		t.Fatalf("prepare failed: %s", prep.Error)
	}
	if !prep.Executable {
		t.Fatal("executable (plan feasibility) stays true under Global Dry Run for compatibility")
	}
	if prep.CanExecuteNow || !containsSubstring(prep.ExecutionBlockedReasons, "Global Dry Run is enabled") {
		t.Fatalf("canExecuteNow must be false with the reason listed: %v %v", prep.CanExecuteNow, prep.ExecutionBlockedReasons)
	}

	// The server still refuses independently of the advisory flag.
	if _, err := c.ExecuteAutoGatherReal(domain.AutoGatherRealExecuteRequest{PreparationID: prep.PreparationID, ShowPath: show, Confirm: true}); err == nil || !strings.Contains(err.Error(), "dry-run") {
		t.Fatalf("EXECUTE must refuse under Global Dry Run: %v", err)
	}

	// The status snapshot follows the live setting.
	c.ctx.DryRun = false
	state := c.GetAutoGatherRealState()
	if state.Prepared == nil || !state.Prepared.CanExecuteNow || len(state.Prepared.ExecutionBlockedReasons) != 0 {
		t.Fatalf("with dry run off and nothing else blocking, canExecuteNow must be true: %+v", state.Prepared)
	}
	c.ctx.DryRun = true
	state = c.GetAutoGatherRealState()
	if state.Prepared.CanExecuteNow {
		t.Fatal("re-enabling Global Dry Run must clear canExecuteNow in the snapshot")
	}
}

func TestPrepareCanExecuteNowTrueWhenNothingBlocks(t *testing.T) {
	const show = "data/media/tv/Split"
	c := newCoreForSplitShow(t, show, "disk8", []string{"disk10"})
	prep := c.PrepareAutoGatherReal(domain.AutoGatherRealPrepareRequest{ShowPath: show})
	if prep.Error != "" || !prep.Executable || !prep.CanExecuteNow || len(prep.ExecutionBlockedReasons) != 0 {
		t.Fatalf("%+v", prep)
	}
}

func TestPrepareCanExecuteNowReportsBusyAndExpired(t *testing.T) {
	const show = "data/media/tv/Split"
	c := newCoreForSplitShow(t, show, "disk8", []string{"disk10"})
	prep := c.PrepareAutoGatherReal(domain.AutoGatherRealPrepareRequest{ShowPath: show})
	if prep.Error != "" {
		t.Fatal(prep.Error)
	}

	c.state.Status = common.OpScatterMove
	state := c.GetAutoGatherRealState()
	if state.Prepared.CanExecuteNow || !containsSubstring(state.Prepared.ExecutionBlockedReasons, "busy") {
		t.Fatalf("busy daemon must block: %+v", state.Prepared.ExecutionBlockedReasons)
	}
	c.state.Status = common.OpNeutral

	c.autoGatherMu.Lock()
	c.autoGatherRealPrepared.ExpiresAt = "2000-01-01T00:00:00Z"
	c.autoGatherMu.Unlock()
	state = c.GetAutoGatherRealState()
	if state.Prepared != nil && state.Prepared.CanExecuteNow {
		t.Fatal("an expired preparation must not report canExecuteNow")
	}
}

func containsSubstring(list []string, substr string) bool {
	for _, s := range list {
		if strings.Contains(s, substr) {
			return true
		}
	}
	return false
}

// ---------- fail-closed readiness, sampled outside the mutex ----------

func TestCanExecuteNowFollowsLiveArrayGate(t *testing.T) {
	const show = "data/media/tv/Split"
	c := newCoreForSplitShow(t, show, "disk8", []string{"disk10"})
	var gate atomic.Value
	gate.Store(domain.AutoGatherArrayGate{State: "STARTED"})
	var sampledUnderLock atomic.Bool
	prev := autoGatherArrayGateHook
	autoGatherArrayGateHook = func(c *Core) domain.AutoGatherArrayGate {
		if c.autoGatherMu.TryLock() {
			c.autoGatherMu.Unlock()
		} else {
			sampledUnderLock.Store(true)
		}
		return gate.Load().(domain.AutoGatherArrayGate)
	}
	t.Cleanup(func() { autoGatherArrayGateHook = prev })

	prep := c.PrepareAutoGatherReal(domain.AutoGatherRealPrepareRequest{ShowPath: show})
	if prep.Error != "" || !prep.CanExecuteNow {
		t.Fatalf("ready array: %+v", prep)
	}
	cases := []struct{ name, reason string }{
		{"mover", "Mover is running"},
		{"parity running", "parity check or rebuild in progress"},
		{"parity paused", "parity check paused"},
		{"array state unavailable", "array state unavailable: unable to load var.ini"},
	}
	for _, tc := range cases {
		gate.Store(domain.AutoGatherArrayGate{Busy: true, Reason: tc.reason})
		state := c.GetAutoGatherRealState()
		if state.Prepared == nil || state.Prepared.CanExecuteNow || !containsSubstring(state.Prepared.ExecutionBlockedReasons, tc.reason) {
			t.Fatalf("%s: canExecuteNow must be false with the reason: %+v", tc.name, state.Prepared)
		}
	}
	gate.Store(domain.AutoGatherArrayGate{Busy: true, Reason: "Mover is running"})
	if _, err := c.ExecuteAutoGatherReal(domain.AutoGatherRealExecuteRequest{PreparationID: prep.PreparationID, ShowPath: show, Confirm: true}); err == nil {
		t.Fatal("EXECUTE must remain authoritative and refuse while Mover runs")
	}
	gate.Store(domain.AutoGatherArrayGate{State: "STARTED"})
	if state := c.GetAutoGatherRealState(); state.Prepared == nil || !state.Prepared.CanExecuteNow {
		t.Fatalf("ready again: %+v", state.Prepared)
	}
	if sampledUnderLock.Load() {
		t.Fatal("the array gate must never be sampled while autoGatherMu is held")
	}
}

func TestSnapshotWithoutReadinessSampleFailsClosed(t *testing.T) {
	const show = "data/media/tv/Split"
	c := newCoreForSplitShow(t, show, "disk8", []string{"disk10"})
	if prep := c.PrepareAutoGatherReal(domain.AutoGatherRealPrepareRequest{ShowPath: show}); prep.Error != "" {
		t.Fatal(prep.Error)
	}
	c.autoGatherMu.Lock()
	snap := c.snapshotAutoGatherRealLocked()
	c.autoGatherMu.Unlock()
	if snap.Prepared == nil || snap.Prepared.CanExecuteNow || !containsSubstring(snap.Prepared.ExecutionBlockedReasons, "readiness has not been checked") {
		t.Fatalf("no readiness sample means not ready: %+v", snap.Prepared)
	}
}
