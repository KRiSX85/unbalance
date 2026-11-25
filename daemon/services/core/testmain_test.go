package core

import (
	"fmt"
	"os"
	"testing"

	"unbalance/daemon/domain"
)

// TestMain installs safe defaults for hooks that would otherwise read the
// real host (/var/local/emhttp, /proc). Tests that exercise the array gate,
// Mover detection or strict refresh override these locally and restore them.
func TestMain(m *testing.M) {
	autoGatherArrayGateHook = defaultTestArrayGate
	autoGatherStrictRefreshHook = defaultTestStrictRefresh
	moverActiveHook = func() (bool, string) { return false, "" }
	// Auto Gather tests use synthetic /mnt plans that do not exist on disk;
	// destination preflight is exercised with temp dirs in dedicated tests.
	autoGatherDestinationConflictsHook = func(plan *domain.Plan, targetPath string) []string { return nil }
	// Temp source and destination roots share one filesystem in tests;
	// production requires different devices (see verified_delete.go).
	allowSameFilesystemRoots = true
	os.Exit(m.Run())
}

func defaultTestArrayGate(c *Core) domain.AutoGatherArrayGate {
	return domain.AutoGatherArrayGate{Busy: false, State: "STARTED"}
}

// defaultTestStrictRefresh mirrors the historical test behaviour of
// refreshUnraid on a non-Unraid host: the state the test configured.
func defaultTestStrictRefresh(c *Core) (*domain.Unraid, error) {
	if c == nil || c.state == nil || c.state.Unraid == nil {
		return nil, fmt.Errorf("no test array state configured")
	}
	return c.state.Unraid, nil
}
