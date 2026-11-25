package core

import (
	"fmt"
	"strings"

	"unbalance/daemon/domain"
)

// historyActionBlockedReason enforces Global Dry Run server-side for actions
// started from History (Replay, Scatter Validate, Remove Source). These act on
// a stored operation and would otherwise perform real transfers or source
// deletion regardless of the current Global Dry Run setting; the UI hiding
// their buttons is not a safeguard.
//
// It returns "" when the action may proceed.
func (c *Core) historyActionBlockedReason(action string, original domain.Operation) string {
	if c.ctx == nil || c.ctx.DryRun {
		return fmt.Sprintf("Global Dry Run is enabled; %s would perform real transfers or source deletion", action)
	}
	if original.DryRun {
		return fmt.Sprintf("%s is not allowed for a dry-run operation", action)
	}
	if rsyncArgsMayRequestDryRun(original.RsyncArgs) {
		return fmt.Sprintf("%s refused: the stored operation's rsync arguments request a dry run", action)
	}
	return ""
}

// rsyncArgsMayRequestDryRun reports whether stored rsync arguments contain
// --dry-run or a short-option cluster that may include -n. It deliberately
// errs towards true: a false positive only refuses a History action.
func rsyncArgsMayRequestDryRun(args []string) bool {
	for _, arg := range args {
		arg = strings.TrimSpace(arg)
		if arg == "--dry-run" || strings.HasPrefix(arg, "--dry-run=") {
			return true
		}
		if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.Contains(arg[1:], "n") {
			return true
		}
	}
	return false
}
