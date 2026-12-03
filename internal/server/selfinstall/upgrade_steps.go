package selfinstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// An upgrade by a build that registers stopped-service steps runs the steps
// of the release it stages (docs/adr/0093 amendment R2). A build without
// steps never reaches anything in this file: it upgrades as it always did.

// stagedStepsPlan asks the staged release, before anything is changed,
// whether this upgrade runs its steps: over the replicated database the
// staged release must keep it in its upgrade snapshot (R6), and a release
// that answers the steps protocol must answer its check. pending reports
// that its steps have work; a refusal is the step's code.
func (i *Installer) stagedStepsPlan(ctx context.Context, staged, release string, account ServiceAccount) (pending bool, err error) {
	if len(i.stoppedSteps) == 0 {
		return false, nil
	}
	if err := i.checkReplicaTarget(ctx, staged, release); err != nil {
		return false, err
	}
	answered, err := i.probeStagedSteps(ctx, staged, release)
	if err != nil || !answered {
		return false, err
	}
	return i.checkStagedSteps(ctx, staged, release, account)
}

// checkReplicaTarget refuses to replace a server on the replicated database
// with a release whose upgrade snapshot does not hold it: one that speaks
// console upgrade protocol below 2, or does not know the question.
func (i *Installer) checkReplicaTarget(ctx context.Context, staged, release string) error {
	replica, err := i.layout.hasReplica()
	if err != nil || !replica {
		return err
	}
	out, err := i.deps.Run.Output(ctx, Command{Path: staged, Args: []string{ConsoleUpgradeProtocolCommand}})
	protocol := 0
	if err == nil {
		if n, convErr := strconv.Atoi(strings.TrimSpace(out)); convErr == nil {
			protocol = n
		}
	}
	if protocol >= consoleProtocolReplica {
		return nil
	}
	return &ReplicaTargetError{Release: release, Protocol: protocol, Required: consoleProtocolReplica}
}

// upgradeWithSteps finishes an upgrade whose staged release has steps with
// work, from the snapshot on: the service is stopped and backup is the
// snapshot of the installation as it was. It checks the steps again (the
// snapshot may have used the space they need), records the snapshot as the
// way back of a pending install, puts the binary and its helper in place,
// runs the installed release's steps and starts it. Once the record is
// written nothing is rolled back: a failure leaves the service stopped (or,
// when it was started, to its service manager) and is an UpgradeHeldError
// naming the snapshot.
func (i *Installer) upgradeWithSteps(ctx context.Context, req UpgradeRequest, inst installation, svc Service, staged string, wasActive bool, account ServiceAccount, report *UpgradeReport) error {
	if _, err := i.checkStagedSteps(ctx, staged, report.To, account); err != nil {
		_ = os.Remove(report.Backup)
		report.Backup = ""
		if wasActive {
			if startErr := svc.Start(ctx); startErr != nil {
				i.io.Warn("warning: could not restart the service: %v", startErr)
			}
		}
		return fmt.Errorf("%w (checked again after the snapshot); %s", err, i.changedSoFar())
	}
	replaced, err := fileSum(i.layout.Binary())
	if err == nil {
		var installed string
		if installed, err = fileSum(staged); err == nil {
			err = i.writeRecord(ctx, pendingInstall{Snapshot: report.Backup, ReplacedSHA256: replaced, InstalledSHA256: installed})
		}
	}
	if err != nil {
		_ = os.Remove(report.Backup)
		report.Backup = ""
		if wasActive {
			if startErr := svc.Start(ctx); startErr != nil {
				i.io.Warn("warning: could not restart the service: %v", startErr)
			}
		}
		return fmt.Errorf("record the pre-upgrade snapshot: %w; %s", err, i.changedSoFar())
	}
	i.supersedeConsoleUpgrade(ctx, report.From, ActionUpgrade)
	if cause := i.applyStepsAndStart(ctx, svc, inst.ServiceUser, staged, req.Addr, account, report.To); cause != nil {
		return i.holdUpgrade(ctx, report, cause)
	}
	i.finishUpgrade(ctx, req, report)
	return nil
}

// applyStepsAndStart puts the staged binary and helper in place, hands the
// tree back, runs the installed release's steps and starts the service.
func (i *Installer) applyStepsAndStart(ctx context.Context, svc Service, serviceUser, staged, addr string, account ServiceAccount, want string) error {
	if err := i.installStagedBinary(ctx, staged); err != nil {
		return fmt.Errorf("replace the binary: %w", err)
	}
	if err := i.installStagedHelper(ctx); err != nil {
		return fmt.Errorf("replace the database helper: %w", err)
	}
	if err := i.chownTree(ctx, serviceUser); err != nil {
		return err
	}
	i.io.Say("running the steps of %s with the service stopped", want)
	if err := i.applyStagedSteps(ctx, want, account); err != nil {
		return err
	}
	if err := svc.Start(ctx); err != nil {
		return err
	}
	probe, err := healthURL(addr)
	if err != nil {
		return err
	}
	if err := i.waitHealthy(ctx, svc, probe, want); err != nil {
		i.io.Warn("the new version did not become healthy; check %s", i.layout.LogFile())
		return err
	}
	return nil
}

// holdUpgrade records an upgrade that failed after its record was written.
// The record's database fingerprint is refreshed, so the install that
// follows keeps this snapshot as its way back.
func (i *Installer) holdUpgrade(ctx context.Context, report *UpgradeReport, cause error) error {
	i.refreshRecordData(ctx)
	held := &UpgradeHeldError{Release: report.To, Backup: report.Backup, Err: cause}
	_ = i.appendInstalled(ctx, i.layout.HistoryPath(), HistoryEntry{
		Action: ActionUpgrade, Result: "failed", ReleaseID: report.To,
		PreviousReleaseID: report.From, Backup: report.Backup, Mode: report.Mode,
		By: currentUserName(), At: stampNow(i.deps.now()), Error: i.historyError(held),
	}, 0o600)
	return held
}

// supersedeConsoleUpgrade removes this installation's console upgrade marker
// when a stopped-service install or upgrade records its own snapshot: the
// marker's snapshot is no longer the way back, and after the steps convert
// the database a start that counted against it would restore a SQLite
// snapshot beside the result. A marker for the installed release is an
// unconfirmed console upgrade, whose snapshot is the last release that ran:
// the history gains a failed upgrade superseded by command, naming it.
func (i *Installer) supersedeConsoleUpgrade(ctx context.Context, installed, command string) {
	pending, err := readPending(i.layout)
	if err != nil || pending == nil {
		if err != nil {
			i.io.Warn("warning: could not read the console upgrade marker: %v", err)
		}
		return
	}
	if pending.To == installed {
		_ = i.appendInstalled(ctx, i.layout.HistoryPath(), HistoryEntry{
			Attempt: pending.Attempt, Action: ActionUpgrade, Result: "failed", ReleaseID: pending.To,
			PreviousReleaseID: pending.From, Backup: pending.Backup, By: pending.By,
			At: stampNow(i.deps.now()), Error: fmt.Sprintf("superseded by `%s`", command),
		}, 0o600)
		i.io.Say("an earlier way back: %s", pending.Backup)
	}
	if err := os.Remove(i.layout.PendingUpgradePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		i.io.Warn("warning: could not remove the console upgrade marker %s: %v", i.layout.PendingUpgradePath(), err)
	}
}

// historyError is the text the install history records for err: with the
// build's product code in front when its mapping gives one, the error as it
// is otherwise.
func (i *Installer) historyError(err error) string {
	return historyText(i.errorCodes, err)
}
