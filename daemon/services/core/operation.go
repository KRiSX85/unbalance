package core

import (
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"unbalance/daemon/common"
	"unbalance/daemon/domain"
	"unbalance/daemon/lib"
	"unbalance/daemon/logger"

	"github.com/teris-io/shortid"
)

const (
	defaultSpeedWindow = 90 * time.Second
	maxSpeedWindow     = 10 * time.Minute
)

// publishOperationSocket sends Gather/Scatter transfer websocket events unless
// Stage 3B is executing a dry-run show. Auto Gather has its own REST status
// API; reusing transfer:started/ended here would hijack the UI onto History
// or the generic Gather transfer page.
func (c *Core) publishOperationSocket(packet *domain.Packet) {
	if c.autoGatherDryRunExec || c.autoGatherRealExec {
		return
	}
	if c.ctx == nil || c.ctx.Hub == nil {
		return
	}
	c.ctx.Hub.Pub(packet, "socket:broadcast")
}

func (c *Core) runOperation(opName string) {
	logger.Blue("running %s operation ...", opName)

	operation := c.state.Operation
	if err := validateRsyncArgs(operation.RsyncArgs); err != nil {
		logger.Yellow("operation:rsync-args:blocked:%s", err)
		c.publishOperationError("unable to start %s operation: %s", opName, err)
		c.state.Status = common.OpNeutral
		c.state.Operation = nil
		return
	}

	operation.Started = time.Now()
	// The generic Stop latch is cleared at admission (clearStopLatchForAdmission),
	// never here and never per item: a Stop accepted after admission, or while
	// an item is being verified or deleted, stops the operation before the
	// next item.

	if c.ctx.NotifyTransfer == 2 {
		c.notifyCommandsToRun(opName, operation)
	}

	operation.Line = "Waiting to collect stats ..."
	packet := &domain.Packet{Topic: common.EventTransferStarted, Payload: operation}
	c.publishOperationSocket(packet)

	commandsExecuted := make([]string, 0)

	for _, command := range operation.Commands {
		// Cooperative Stop before each item, for every operation kind.
		if c.stopped.Load() || c.runStopRequested() {
			command.Status = common.CmdStopped
			command.Reason = "stopped by the user"
			cmd := fmt.Sprintf(`rsync %s %s %s`, operation.RsyncStrArgs, strconv.Quote(command.Entry), strconv.Quote(command.Dst))
			c.commandInterrupted(opName, operation, command, cmd, fmt.Errorf("exit status 99"), 0, commandsExecuted)
			return
		}

		paths, err := c.validateCommandForExecution(command)
		if err != nil {
			cmd := fmt.Sprintf(`rsync %s %s %s`, operation.RsyncStrArgs, strconv.Quote(command.Entry), strconv.Quote(command.Dst))
			c.commandInterrupted(opName, operation, command, cmd, fmt.Errorf("unsafe command path: %w", err), 0, commandsExecuted)
			return
		}

		command.Src = paths.SrcRoot
		command.Dst = paths.DstRoot
		command.Entry = paths.Entry

		cmd := fmt.Sprintf(`rsync %s %s %s`, operation.RsyncStrArgs, strconv.Quote(paths.Entry), strconv.Quote(paths.DstRoot))

		// Shared destination preflight for Move operations (manual Gather/
		// Scatter and Auto Gather): a differing file already at the destination
		// would be overwritten by rsync, so the item is not transferred at all.
		var deleteOpts deletionOptions
		if isMoveOperation(operation) {
			pre, preErr := preflightDestination(command)
			if preErr != nil || len(pre.Conflicts) > 0 {
				reason := pre.Summary()
				if preErr != nil {
					reason = "destination preflight failed: " + preErr.Error()
				}
				command.Status = common.CmdFlagged
				command.Reason = reason
				operation.Line = fmt.Sprintf("skipping %s: %s", filepath.Join(paths.SrcRoot, paths.Entry), reason)
				logger.Yellow("%s", operation.Line)
				c.publishOperationSocket(&domain.Packet{Topic: common.EventTransferProgress, Payload: operation})
				continue
			}
			deleteOpts = deletionOptions{PreTransfer: pre.Source, Cancel: c.verificationStopRequested, DestMount: command.DstMount}
		}

		logger.Blue("command started: (src: %s) %s ", paths.SrcRoot, cmd)

		operation.Line = cmd
		packet := &domain.Packet{Topic: common.EventTransferProgress, Payload: operation}
		c.publishOperationSocket(packet)

		cmdTransferred, err := c.runCommand(operation, command)
		if err != nil {
			c.commandInterrupted(opName, operation, command, cmd, err, cmdTransferred, commandsExecuted)
			return
		}

		outcome := c.commandCompleted(operation, command, deleteOpts)

		commandsExecuted = append(commandsExecuted, cmd)

		if outcome == deletionCancelled {
			// Stop arrived during verification: the whole item was retained.
			// rsync had completed, so its transferred bytes are kept.
			c.verificationStopped(opName, operation, command, cmd, commandsExecuted)
			return
		}
		if outcome == deletionHalted {
			// A source entry changed during deletion: a writer is active, so
			// no further items are transferred or deleted in this operation.
			c.operationHaltedAfterDeletion(opName, operation, command, commandsExecuted)
			return
		}
	}

	c.operationCompleted(opName, operation, commandsExecuted)
}

func isMoveOperation(operation *domain.Operation) bool {
	return operation != nil && (operation.OpKind == common.OpGatherMove || operation.OpKind == common.OpScatterMove)
}

// verificationStopped ends an operation whose Stop arrived while a completed
// item was being verified. Unlike commandInterrupted it does not add or reset
// transfer counts: commandCompleted already accounted for the finished rsync.
func (c *Core) verificationStopped(opName string, operation *domain.Operation, command *domain.Command, cmd string, commandsExecuted []string) {
	operation.Finished = time.Now()
	subject := fmt.Sprintf("unbalanced - %s operation INTERRUPTED", strings.ToUpper(opName))
	headline := fmt.Sprintf("Operation stopped during verification of %s: %s", filepath.Join(command.Src, command.Entry), command.Reason)
	logger.Yellow("%s", headline)
	c.publishOperationSocket(&domain.Packet{Topic: common.EventOperationError, Payload: fmt.Sprintf("%s operation was stopped during verification; the item's source was kept. Check log (%s) for details.", opName, c.ctx.Paths.LogFile)})

	percent, _, _ := progress(operation.BytesToTransfer, operation.BytesTransferred, operation.Finished.Sub(operation.Started))
	speed := c.calculateSpeed(operation)
	operation.Completed = percent
	operation.Speed = speed
	operation.Remaining = remainingAtSpeed(operation.BytesToTransfer, operation.BytesTransferred, speed)
	operation.DeltaTransfer = 0

	c.endOperation(subject, headline, commandsExecuted, operation)
}

// operationHaltedAfterDeletion ends an operation whose verified deletion
// halted part-way. The halted command keeps its Flagged status and reason.
func (c *Core) operationHaltedAfterDeletion(opName string, operation *domain.Operation, command *domain.Command, commandsExecuted []string) {
	operation.Finished = time.Now()
	subject := fmt.Sprintf("unbalanced - %s operation INTERRUPTED", strings.ToUpper(opName))
	headline := fmt.Sprintf("Operation stopped: source deletion halted for %s: %s", filepath.Join(command.Src, command.Entry), command.Reason)
	logger.Yellow("%s", headline)
	c.publishOperationSocket(&domain.Packet{Topic: common.EventOperationError, Payload: fmt.Sprintf("%s operation was stopped because a source file changed during deletion. Check log (%s) for details.", opName, c.ctx.Paths.LogFile)})

	percent, _, _ := progress(operation.BytesToTransfer, operation.BytesTransferred, operation.Finished.Sub(operation.Started))
	speed := c.calculateSpeed(operation)
	operation.Completed = percent
	operation.Speed = speed
	operation.Remaining = remainingAtSpeed(operation.BytesToTransfer, operation.BytesTransferred, speed)

	c.endOperation(subject, headline, commandsExecuted, operation)
}

func (c *Core) runCommand(operation *domain.Operation, command *domain.Command) (uint64, error) {
	paths, err := c.validateCommandForExecution(command)
	if err != nil {
		return 0, fmt.Errorf("unsafe command path: %w", err)
	}

	command.Src = paths.SrcRoot
	command.Dst = paths.DstRoot
	command.Entry = paths.Entry

	args := append(
		operation.RsyncArgs,
		paths.Entry,
		paths.DstRoot,
	)

	// Last check before rsync writes anything: a real Auto Gather destination
	// must still be exactly the mount admitted for this show.
	if problem := c.destinationMountProblem(command); problem != "" {
		command.Reason = problem
		return 0, fmt.Errorf("transfer not started: %s", problem)
	}

	// Test-only substitute for the rsync process (no /proc monitoring needed).
	if rsyncRunHook != nil {
		return rsyncRunHook(c, operation, command, args)
	}

	// start rsync command
	cmd, err := lib.StartRsync(paths.SrcRoot, args...)
	if err != nil {
		return 0, err
	}
	if cmd != nil && cmd.Process != nil {
		c.noteControlledRsyncChild(cmd.Process.Pid, paths.Entry)
		defer c.clearControlledRsyncChild()
	}

	// give some time for /proc/pid to come alive
	time.Sleep(500 * time.Millisecond)

	// monitor rsync progress
	retcode, transferred := c.monitorRsync(operation, command, cmd.Process.Pid)

	// 99 is a magic number meaning the user clicked on the stop operation button
	if retcode == 99 {
		logger.Blue("command:received:StopCommand")
		err = lib.KillRsync(cmd)
		if err != nil {
			logger.Yellow("command:kill:error(%s)", err)
		}

		command.Status = common.CmdStopped
		command.Reason = "stopped by the user"
		return transferred, fmt.Errorf("exit status %d", retcode)
	}

	command.Status = common.CmdCompleted

	// end rsync process
	exitCode, err := lib.EndRsync(cmd)
	if err != nil {
		logger.Yellow("command:end:error(%s)", err)
		command.Status = common.CmdStopped
		if exitCode != 0 {
			command.Reason = rsyncExitReason(exitCode)
		} else {
			command.Reason = err.Error()
		}
	}

	logger.Blue("command:retcode(%d):exitcode(%d)", retcode, exitCode)

	// 23: "Partial transfer due to error"
	// 13: "Errors with program diagnostics"
	if exitCode == 23 || exitCode == 13 {
		err = nil
		command.Status = common.CmdFlagged
		command.Reason = rsyncExitReason(exitCode)
	}

	return transferred, err
}

func (c *Core) monitorRsync(operation *domain.Operation, command *domain.Command, procPid int) (int, uint64) {
	var transferred uint64
	var current string
	var retcode int
	var zombie bool
	var err error

	start := time.Now()
	display := true

	pid := strconv.Itoa(procPid)

	procStat := "/proc/" + pid + "/stat"
	procIo := "/proc/" + pid + "/io"
	procFd := "/proc/" + pid + "/fd/3"

	for {
		// A generic Stop, or a Stop for the Auto Gather run that owns this operation.
		if c.stopped.Load() || c.runStopRequested() {
			retcode = 99
			break
		}

		// isZombie
		zombie, retcode, err = isZombie(procStat)
		if err != nil {
			logger.Yellow("isZombie:err(%s)", err)
			break
		}

		// pid finished processing, exit the loop and Wait on the pid, to finish it properly
		if zombie {
			break
		}

		// throttle both /proc consumption and messaging to the front end
		time.Sleep(time.Duration(c.ctx.RefreshRate) * time.Millisecond)

		// getReadBytes
		transferred, err = getReadBytes(procIo)
		if err != nil {
			logger.Yellow("getReadBytes:err(%s):xfer(%d)", err, transferred)
			break
		}

		// getCurrentTransfer
		current, err = getCurrentTransfer(procFd, filepath.Join(command.Src, command.Entry))
		if err != nil {
			continue
		}

		// on the first loop (and every 10 min after that, arbitrarily), display the file currently being transferred
		if display {
			logger.Blue("monitor:transfer:(%s)", current)
			start = time.Now()
		}
		display = time.Since(start) >= time.Minute*10

		// update progress stats
		transferred = lib.Min(transferred, command.Size)

		bytesTransferred := operation.BytesTransferred + transferred
		percent, _, _ := progress(operation.BytesToTransfer, bytesTransferred, time.Since(operation.Started))

		c.updateSamples(operation, bytesTransferred)
		speed := c.calculateSpeed(operation)

		operation.Line = current
		operation.Completed = percent
		operation.Speed = speed
		operation.Remaining = remainingAtSpeed(operation.BytesToTransfer, bytesTransferred, speed)
		operation.DeltaTransfer = transferred
		command.Transferred = transferred
		command.Status = common.CmdInProgress

		packet := &domain.Packet{Topic: common.EventTransferProgress, Payload: operation}
		c.publishOperationSocket(packet)
	}

	return retcode, transferred
}

func (c *Core) commandInterrupted(opName string, operation *domain.Operation, command *domain.Command, cmd string, err error, cmdTransferred uint64, commandsExecuted []string) {
	operation.Finished = time.Now()
	elapsed := time.Since(operation.Started)

	subject := fmt.Sprintf("unbalanced - %s operation INTERRUPTED", strings.ToUpper(opName))
	reason := err.Error() + " : " + getError(err.Error(), reRsync, rsyncErrors)
	headline := fmt.Sprintf("Command Interrupted: %s (%s)", cmd, reason)

	// persist the reason, so history can show why the command failed
	if command.Reason == "" {
		command.Reason = reason
	}

	command.Status = common.CmdStopped

	logger.Yellow("%s", headline)
	packet := &domain.Packet{Topic: common.EventOperationError, Payload: fmt.Sprintf("%s operation was interrupted. Check log (%s) for additional details.", opName, c.ctx.Paths.LogFile)}
	c.publishOperationSocket(packet)

	operation.BytesTransferred += cmdTransferred
	percent, _, _ := progress(operation.BytesToTransfer, operation.BytesTransferred, elapsed)

	speed := c.calculateSpeed(operation)

	operation.Completed = percent
	operation.Speed = speed
	operation.Remaining = remainingAtSpeed(operation.BytesToTransfer, operation.BytesTransferred, speed)
	operation.DeltaTransfer = cmdTransferred
	command.Transferred = cmdTransferred

	c.endOperation(subject, headline, commandsExecuted, operation)
}

// rsyncRunHook replaces rsync execution in tests. It must set command.Status
// (CmdCompleted, CmdFlagged or CmdStopped) like runCommand does.
var rsyncRunHook func(c *Core, operation *domain.Operation, command *domain.Command, args []string) (uint64, error)

// deletionOutcome tells runOperation whether it may continue.
type deletionOutcome int

const (
	deletionContinue  deletionOutcome = iota
	deletionHalted                    // a source entry changed part-way through deletion
	deletionCancelled                 // Stop arrived before deletion; the item was retained
)

// verificationStopRequested is polled during verification and hashing: the
// generic operation Stop, or a Stop for the Auto Gather run that owns the
// current operation.
func (c *Core) verificationStopRequested() bool {
	return c.stopped.Load() || c.runStopRequested()
}

// runStopRequested reports a Stop that belongs to the Auto Gather run that
// owns the current operation. The exec flags are set only while that run's
// own Gather operation is executing, and each session flag only counts while
// its session is active, so neither an idle-session Stop nor a stale flag
// from a finished session can cancel an unrelated operation.
func (c *Core) runStopRequested() bool {
	if c.autoGatherDryRunExec {
		return c.autoGatherShouldStop()
	}
	if !c.autoGatherRealExec {
		return false
	}
	c.autoGatherMu.RLock()
	defer c.autoGatherMu.RUnlock()
	if c.autoGatherRealStopRequested && c.isAutoGatherRealExecutionBusyLocked() {
		return true
	}
	return c.autoGatherControlledStopPendingLocked()
}

// clearStopLatchForAdmission clears the generic Stop latch when an operation
// is admitted, BEFORE its status makes Stop acceptable. A Stop accepted from
// then on is never lost before the worker starts.
func (c *Core) clearStopLatchForAdmission() {
	c.stopped.Store(false)
}

// commandCompleted runs verified deletion for the completed command.
func (c *Core) commandCompleted(operation *domain.Operation, command *domain.Command, deleteOpts deletionOptions) deletionOutcome {
	text := "Command Finished"
	logger.Blue("%s", text)

	operation.BytesTransferred += command.Size
	c.updateSamples(operation, operation.BytesTransferred)

	percent, _, _ := progress(operation.BytesToTransfer, operation.BytesTransferred, time.Since(operation.Started))

	speed := c.calculateSpeed(operation)

	operation.Completed = percent
	operation.Speed = speed
	operation.Remaining = remainingAtSpeed(operation.BytesToTransfer, operation.BytesTransferred, speed)
	operation.DeltaTransfer = 0
	operation.Line = text
	command.Transferred = command.Size

	msg := fmt.Sprintf("%.2f%% done ~ %s left (%.2f MB/s)", percent, operation.Remaining, speed)
	logger.Blue("Current progress: %s", msg)

	packet := &domain.Packet{Topic: common.EventTransferProgress, Payload: operation}
	c.publishOperationSocket(packet)

	// this is just a heads up for the user, shows which folders would/wouldn't be pruned if run without dry-run
	showPotentiallyPrunedItems(operation, command)

	// Non-dry-run Gather/Scatter Move deletes each successfully transferred source
	// immediately after its rsync command completes — not deferred to operationCompleted —
	// but only entries verified at the destination (see verified_delete.go).
	return c.handleItemDeletion(operation, command, deleteOpts)
}

// handleItemDeletion performs verified source deletion for a completed Move
// command. Anything not verified at the destination is retained and the
// command is Flagged with a reason. A Stop during verification marks the
// command Stopped and retains the whole item.
func (c *Core) handleItemDeletion(operation *domain.Operation, command *domain.Command, opts deletionOptions) deletionOutcome {
	if operation.DryRun || !isMoveOperation(operation) {
		return deletionContinue
	}
	// Never delete after interrupted, flagged, or otherwise non-successful rsync.
	if command.Status == common.CmdFlagged || command.Status == common.CmdStopped {
		reason := "flagged"
		if command.Status == common.CmdStopped {
			reason = "stopped"
		}
		msg := fmt.Sprintf("skipping:deletion:(rsync command was %s):(%s)", reason, filepath.Join(command.Dst, command.Entry))
		operation.Line = msg

		packet := &domain.Packet{Topic: common.EventTransferProgress, Payload: operation}
		c.publishOperationSocket(packet)
		logger.Yellow("%s", msg)

		return deletionContinue
	}

	operation.Line = fmt.Sprintf("Verifying and removing source %s", filepath.Join(command.Src, command.Entry))
	c.publishOperationSocket(&domain.Packet{Topic: common.EventTransferProgress, Payload: operation})

	opts.PruneParents = operation.OpKind == common.OpGatherMove
	result, err := verifiedRemoveSource(command, opts)
	for _, warning := range result.Warnings {
		logger.Yellow("deletion:warning:%s", warning)
	}
	command.Removed = len(result.Removed)
	command.Retained = len(result.Retained)

	if err != nil {
		command.Status = common.CmdFlagged
		command.Reason = "source retained: verification could not run: " + err.Error()
		operation.Line = command.Reason
		logger.Yellow("%s (%s)", command.Reason, filepath.Join(command.Src, command.Entry))
		c.publishOperationSocket(&domain.Packet{Topic: common.EventTransferProgress, Payload: operation})
		return deletionContinue
	}

	if result.Cancelled {
		command.Status = common.CmdStopped
		command.Reason = "stopped by the user during verification; " + result.Summary()
		operation.Line = command.Reason
		logger.Yellow("deletion:cancelled:(%s): %s", filepath.Join(command.Src, command.Entry), command.Reason)
		c.publishOperationSocket(&domain.Packet{Topic: common.EventTransferProgress, Payload: operation})
		return deletionCancelled
	}

	if !result.Complete() {
		command.Status = common.CmdFlagged
		command.Reason = result.Summary()
		operation.Line = command.Reason
		logger.Yellow("deletion:incomplete:(%s): %s", filepath.Join(command.Src, command.Entry), command.Reason)
		for _, entry := range result.Retained {
			logger.Yellow("deletion:retained:(%s): %s", entry.Path, entry.Reason)
		}
		for _, removed := range result.Removed {
			logger.Blue("deletion:removed:(%s)", removed)
		}
		for _, q := range result.Quarantined {
			logger.Red("deletion:quarantine-not-restored:(%s): kept for manual recovery; never deleted automatically", q)
		}
		for _, leftover := range result.Leftovers {
			logger.Red("deletion:abandoned-quarantine:(%s): from an interrupted deletion; inspect and rename back or remove manually", leftover)
		}
		c.publishOperationSocket(&domain.Packet{Topic: common.EventTransferProgress, Payload: operation})
		if result.Halted {
			return deletionHalted
		}
		return deletionContinue
	}

	logger.Blue("removed:(%s):entries(%d):hardlinked(%d)", filepath.Join(command.Src, command.Entry), len(result.Removed), result.Hardlinked)
	if result.Hardlinked > 0 {
		logger.Yellow("deletion:note:(%s): %d hardlinked file(s) removed from the source; their space is only freed when no other link remains", filepath.Join(command.Src, command.Entry), result.Hardlinked)
	}
	for _, parent := range result.Pruned {
		logger.Blue("pruned:(%s)", parent)
	}
	return deletionContinue
}

func (c *Core) operationCompleted(opName string, operation *domain.Operation, commandsExecuted []string) {
	operation.Finished = time.Now()
	elapsed := operation.Finished.Sub(operation.Started)

	subject := fmt.Sprintf("unbalanced - %s operation completed", strings.ToUpper(opName))
	headline := fmt.Sprintf("%s operation has finished", opName)

	percent, _, _ := progress(operation.BytesToTransfer, operation.BytesTransferred, elapsed)

	speed := c.calculateSpeed(operation)

	operation.Completed = percent
	operation.Speed = speed
	operation.Remaining = remainingAtSpeed(operation.BytesToTransfer, operation.BytesTransferred, speed)

	c.endOperation(subject, headline, commandsExecuted, operation)
}

func (c *Core) endOperation(subject, headline string, commands []string, operation *domain.Operation) {
	fstarted := operation.Started.Format(timeFormat)
	ffinished := operation.Finished.Format(timeFormat)
	elapsed := lib.Round(operation.Finished.Sub(operation.Started), time.Millisecond)

	c.state.Status = common.OpNeutral
	c.state.Operation = nil
	c.state.Unraid = c.refreshUnraid()
	// TODO: update history
	c.updateHistory(c.state.History, operation)

	packet := &domain.Packet{Topic: common.EventTransferEnded, Payload: c.state}
	c.publishOperationSocket(packet)

	message := fmt.Sprintf("\n\nStarted: %s\nEnded: %s\n\nElapsed: %s\n\n%s\n\nTransferred %s at ~ %.2f MB/s",
		fstarted, ffinished, elapsed, headline, lib.ByteSize(operation.BytesTransferred), operation.Speed,
	)

	switch c.ctx.NotifyTransfer {
	case 1:
		message += fmt.Sprintf("\n\n%d commands were executed.", len(commands))
	case 2:
		printedCommands := ""
		for _, command := range commands {
			printedCommands += command + "\n"
		}
		message += "\n\nThese are the commands that were executed:\n\n" + printedCommands
	}

	go func() {
		if sendErr := sendmail(c.ctx.NotifyTransfer, subject, message, c.ctx.DryRun); sendErr != nil {
			logger.Red("op-sendmail: %s", sendErr)
		}
	}()

	logger.Blue("\n%s\n%s", subject, message)
}

func (c *Core) removeSourceByID(operationID, commandID string) {
	operation, err := c.historyOperation(operationID)
	if err != nil {
		logger.Yellow("removeSource: %s", err)
		c.publishOperationError("unable to remove source: %s", err)
		return
	}

	command, err := findCommand(&operation, commandID)
	if err != nil {
		logger.Yellow("removeSource: %s", err)
		c.publishOperationError("unable to remove source: %s", err)
		return
	}
	if reason := c.historyActionBlockedReason("Remove source", operation); reason != "" {
		logger.Yellow("removeSource: %s", reason)
		c.publishOperationError("unable to remove source: %s", reason)
		return
	}

	c.clearStopLatchForAdmission()
	c.state.Status = operation.OpKind
	c.state.Operation = &operation
	c.state.Unraid = c.refreshUnraid()

	go c.performRemoveSource(&operation, command)
}

func (c *Core) performRemoveSource(operation *domain.Operation, cmd *domain.Command) {
	operation.Line = fmt.Sprintf("Removing source %s", filepath.Join(cmd.Src, cmd.Entry))

	packet := &domain.Packet{Topic: common.EventTransferStarted, Payload: operation}
	c.publishOperationSocket(packet)

	for _, command := range operation.Commands {
		if command.ID != cmd.ID {
			continue
		}

		logger.Blue("Removing source:(%s)", filepath.Join(command.Src, command.Entry))

		// status is cmdFlagged currently, let's change this to cmdSourceRemoval, so that handleItemDeletion works
		// correctly and the UI can display a proper feedback for this command
		command.Status = common.CmdSourceRemoval

		// No pre-transfer inventory exists for a later removal; every file is
		// still content-hashed before its source is deleted. Hashing can take
		// a long time, so the generic Stop cancels it (source retained).
		outcome := c.handleItemDeletion(operation, command, deletionOptions{NoSnapshot: true, Cancel: c.verificationStopRequested})
		if outcome == deletionCancelled {
			// Keep it Flagged so Remove source can be retried later.
			command.Status = common.CmdFlagged
		}

		text := "Removal completed"
		if command.Status == common.CmdSourceRemoval {
			command.Status = common.CmdCompleted
		} else {
			text = "Removal incomplete: " + command.Reason
		}
		operation.Line = text
		logger.Blue("%s", text)

		c.state.Unraid = c.refreshUnraid()
		c.state.History.Items[operation.ID] = operation

		state := &domain.State{
			Operation: operation,
			History:   c.state.History,
			Unraid:    c.state.Unraid,
		}

		packet := &domain.Packet{Topic: common.EventTransferEnded, Payload: state}
		c.publishOperationSocket(packet)

		// TODO: how to handle this
		// c.updateHistory(c.state.History, operation)
		err := c.historyWrite(c.state.History)
		if err != nil {
			logger.Yellow("Unable to write history: %s", err)
		}

		c.state.Status = common.OpNeutral
		c.state.Operation = nil

		break
	}
}

func (c *Core) replay(operationID string) {
	operation, err := c.historyOperation(operationID)
	if err != nil {
		logger.Yellow("replay: %s", err)
		c.publishOperationError("unable to replay operation: %s", err)
		return
	}
	if reason := c.historyActionBlockedReason("Replay", operation); reason != "" {
		logger.Yellow("replay: %s", reason)
		c.publishOperationError("unable to replay operation: %s", reason)
		return
	}

	c.clearStopLatchForAdmission()
	c.state.Status = operation.OpKind
	c.state.Operation = c.createReplayOperation(operation)
	c.state.Unraid = c.refreshUnraid()

	opName := "Copy"
	if c.state.Operation.OpKind == common.OpScatterMove || c.state.Operation.OpKind == common.OpGatherMove {
		opName = "Move"
	}

	go c.runOperation(opName)
}

func (c *Core) createReplayOperation(original domain.Operation) *domain.Operation {
	operation := &domain.Operation{
		ID:              shortid.MustGenerate(),
		OpKind:          original.OpKind,
		BytesToTransfer: original.BytesToTransfer,
		DryRun:          false,
	}

	operation.RsyncArgs = append([]string(nil), original.RsyncArgs...)
	operation.RsyncStrArgs = strings.Join(operation.RsyncArgs, " ")

	operation.Commands = make([]*domain.Command, 0, len(original.Commands))
	for _, originalCommand := range original.Commands {
		if originalCommand == nil {
			continue
		}

		command := *originalCommand
		command.ID = shortid.MustGenerate()
		command.Transferred = 0
		command.Status = common.CmdPending
		operation.Commands = append(operation.Commands, &command)
	}

	return operation
}

func (c *Core) updateSamples(operation *domain.Operation, transferred uint64) {
	c.updateSamplesAt(operation, transferred, time.Now())
}

func (c *Core) updateSamplesAt(operation *domain.Operation, transferred uint64, sampledAt time.Time) {
	if transferred < operation.PrevSample {
		operation.PrevSample = transferred
		operation.PrevSampleAt = sampledAt
		return
	}

	elapsedFrom := operation.PrevSampleAt
	if elapsedFrom.IsZero() {
		elapsedFrom = operation.Started
	}
	if elapsedFrom.IsZero() {
		elapsedFrom = sampledAt
	}

	if !sampledAt.After(elapsedFrom) {
		operation.PrevSample = transferred
		operation.PrevSampleAt = sampledAt
		return
	}

	operation.Samples = append(operation.Samples, domain.SpeedSample{
		Bytes:     transferred,
		SampledAt: sampledAt,
	})
	operation.Samples = c.pruneSpeedSamples(operation.Samples, sampledAt)
	operation.SampleIndex = len(operation.Samples)
	operation.PrevSample = transferred
	operation.PrevSampleAt = sampledAt
}

func (c *Core) resetSamples(operation *domain.Operation) {
	if operation == nil {
		return
	}

	operation.Samples = nil
	operation.SampleIndex = 0
	operation.PrevSample = 0
	operation.PrevSampleAt = time.Time{}
}

func (c *Core) calculateSpeed(operation *domain.Operation) float64 {
	window := c.speedWindow()
	cutoff := time.Now().Add(-window)
	var samples []domain.SpeedSample

	for _, sample := range operation.Samples {
		if sample.SampledAt.IsZero() || sample.SampledAt.Before(cutoff) {
			continue
		}
		samples = append(samples, sample)
	}

	if len(samples) < 2 {
		return 0.0
	}

	oldest := samples[0]
	latest := samples[len(samples)-1]
	elapsed := latest.SampledAt.Sub(oldest.SampledAt)
	if elapsed <= 0 || latest.Bytes <= oldest.Bytes {
		return 0.0
	}

	speed := float64(latest.Bytes-oldest.Bytes) / elapsed.Seconds() / 1024 / 1024 // MB/s

	return speed
}

func (c *Core) pruneSpeedSamples(samples []domain.SpeedSample, now time.Time) []domain.SpeedSample {
	window := c.speedWindow()
	cutoff := now.Add(-window)
	keepFrom := 0
	for keepFrom < len(samples) && samples[keepFrom].SampledAt.Before(cutoff) {
		keepFrom++
	}
	if keepFrom == 0 {
		return samples
	}
	return samples[keepFrom:]
}

func (c *Core) speedWindow() time.Duration {
	if c == nil || c.ctx == nil || c.ctx.Config.SpeedWindow == "" {
		return defaultSpeedWindow
	}

	window, err := time.ParseDuration(strings.TrimSpace(c.ctx.Config.SpeedWindow))
	if err != nil || window <= 0 {
		return defaultSpeedWindow
	}
	if window > maxSpeedWindow {
		return maxSpeedWindow
	}
	return window
}

func remainingAtSpeed(bytesToTransfer, bytesTransferred uint64, speed float64) string {
	if bytesTransferred >= bytesToTransfer {
		return "0s"
	}
	if speed <= 0 {
		return "unknown"
	}

	bytesPerSec := speed * 1024 * 1024
	left := time.Duration(float64(bytesToTransfer-bytesTransferred) / bytesPerSec * float64(time.Second))
	return formatRemainingDuration(left)
}

func formatRemainingDuration(duration time.Duration) string {
	seconds := int64(math.Ceil(duration.Seconds()))
	if seconds <= 0 {
		return "0s"
	}

	hours := seconds / 3600
	minutes := (seconds - hours*3600) / 60
	seconds = seconds - hours*3600 - minutes*60

	var parts []string
	if hours > 0 {
		parts = append(parts, fmt.Sprintf("%dh", hours))
	}
	if minutes > 0 {
		parts = append(parts, fmt.Sprintf("%dm", minutes))
	}
	if seconds > 0 {
		parts = append(parts, fmt.Sprintf("%ds", seconds))
	}

	return strings.Join(parts, " ")
}
