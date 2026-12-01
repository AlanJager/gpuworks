package selfinstall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

// ServiceStoppedStep is a step a separately built server adds to install
// that changes the installation's data while no server runs, such as
// converting its main database to another format (docs/adr/0089). A build
// without such steps installs exactly as before.
//
// install runs them in the order given (Installer.WithServiceStoppedSteps):
//
//   - Check runs after preflight, before install replaces the binary or
//     writes server.yaml; a refusal leaves those untouched. It reports
//     whether Apply has work to do, and must not change anything.
//   - When any step has work, install stops the installation's service,
//     confirms its addresses are released, and snapshots the binary,
//     database, master key and server.yaml into backups/ (the same snapshot
//     upgrade takes) before it changes anything.
//   - Apply runs once the binary, server.yaml, install hooks and service
//     definition are in place and the tree belongs to the service account,
//     before the service starts. account is the user and group the service
//     runs as; work on the data is done by a command run as it
//     (Command.As), so its files are the service's. A failure leaves the
//     service stopped, and the error names the snapshot to go back to.
//
// Both methods must be idempotent: running install again repeats them.
// upgrade never runs them: the steps it has are those of the binary running
// it, which belongs to the release being replaced.
type ServiceStoppedStep interface {
	Check(ctx context.Context, run Runner, layout Layout) (pending bool, err error)
	Apply(ctx context.Context, run Runner, layout Layout, account ServiceAccount) error
}

// WithServiceStoppedSteps sets the build's stopped-service steps (see
// ServiceStoppedStep).
func (i *Installer) WithServiceStoppedSteps(steps ...ServiceStoppedStep) *Installer {
	i.stoppedSteps = append([]ServiceStoppedStep(nil), steps...)
	return i
}

// ServiceStoppedSteps are the steps install runs, in order.
func (i *Installer) ServiceStoppedSteps() []ServiceStoppedStep {
	return append([]ServiceStoppedStep(nil), i.stoppedSteps...)
}

// checkStoppedSteps refuses a cluster member, then runs every step's Check
// and reports whether any has work.
func (i *Installer) checkStoppedSteps(ctx context.Context) (bool, error) {
	if len(i.stoppedSteps) == 0 {
		return false, nil
	}
	if err := i.refuseClusterMember("install"); err != nil {
		return false, err
	}
	pending := false
	for n, step := range i.stoppedSteps {
		work, err := step.Check(ctx, i.deps.Run, i.layout)
		if err != nil {
			return false, fmt.Errorf("install step %d with the service stopped (%T): %w; nothing was changed", n+1, step, err)
		}
		pending = pending || work
	}
	return pending, nil
}

// pendingInstallName is the record, in the data directory, of the snapshot a
// stopped-service install took before it changed anything, and the sha256 of
// the binary that snapshot holds (the one being replaced): the way back while
// that install has not succeeded. It is removed once the install completes.
// It records no fact about the installation, and nothing guesses a way back
// from release ids: without a usable record the way back is the cold backup.
const pendingInstallName = ".gpuworks-pending-install.json"

// pendingInstall is the record's content.
type pendingInstall struct {
	Snapshot       string `json:"snapshot"`
	ReplacedSHA256 string `json:"replaced_sha256"`
}

// stopForStoppedSteps stops the installation's service, confirms nothing
// still serves its addresses, and makes sure there is a snapshot to go back
// to. On a refusal the service is started again when it was running, and
// nothing has changed.
//
// When the installed binary already is this one, an earlier run of this
// install replaced it and failed later: a snapshot taken now would hold this
// binary, not the release to go back to. The snapshot that run recorded is
// named instead. Without a record, the snapshot is taken and the failure
// text says the way back is the cold backup.
//
// Once the snapshot is written the steps are checked again: writing it may
// have used up what a step needs (free space). A refusal then restarts the
// service and removes the snapshot.
func (i *Installer) stopForStoppedSteps(ctx context.Context, previous installation, hasPrevious bool) (stoppedSnapshot, error) {
	var svc *Service
	if hasPrevious {
		s := i.service(previous.Mode, previous.ServiceUser, i.unitConfig(previous.ServiceUser, previous.Mode))
		svc = &s
	}
	wasActive := false
	restart := func() {
		if svc != nil && wasActive {
			if err := svc.Start(ctx); err != nil {
				i.io.Warn("warning: could not start the previous service again: %v", err)
			}
		}
	}
	if err := i.checkSnapshotSpace(); err != nil {
		return stoppedSnapshot{}, fmt.Errorf("%w; nothing was changed", err)
	}
	if svc != nil {
		wasActive = svc.Active(ctx)
		i.io.Say("stopping the service: this install changes its data while it is stopped")
		if err := svc.Stop(ctx); err != nil {
			return stoppedSnapshot{}, fmt.Errorf("stop the service: %w", err)
		}
		if err := i.checkAddrsReleased(ctx, previous.Config, "install"); err != nil {
			restart()
			return stoppedSnapshot{}, fmt.Errorf("%w; nothing was changed", err)
		}
	}
	if i.installedIsSelf() {
		if recorded := i.recordedSnapshot(); recorded != "" {
			i.io.Say("this release is already installed by an earlier run of this install; the way back is %s", recorded)
			return stoppedSnapshot{path: recorded}, nil
		}
	}
	i.io.Say("backing up the database, master key, server.yaml and current binary")
	path, err := i.createBackup(ctx, previous.ReleaseID)
	if err != nil {
		restart()
		return stoppedSnapshot{}, fmt.Errorf("create the pre-install snapshot: %w; nothing was changed", err)
	}
	for n, step := range i.stoppedSteps {
		if _, err := step.Check(ctx, i.deps.Run, i.layout); err != nil {
			_ = os.Remove(path)
			restart()
			return stoppedSnapshot{}, fmt.Errorf("install step %d with the service stopped (%T), checked again after the snapshot: %w; nothing was changed", n+1, step, err)
		}
	}
	snap := stoppedSnapshot{path: path, holdsThisBinary: i.installedIsSelf()}
	if !snap.holdsThisBinary {
		if err := i.recordSnapshot(ctx, path); err != nil {
			_ = os.Remove(path)
			restart()
			return stoppedSnapshot{}, fmt.Errorf("record the pre-install snapshot: %w; nothing was changed", err)
		}
	}
	return snap, nil
}

// recordSnapshot writes the pending-install record: path and the sha256 of
// the installed binary it holds.
func (i *Installer) recordSnapshot(ctx context.Context, path string) error {
	replaced, err := fileSum(i.layout.Binary())
	if err != nil {
		return err
	}
	raw, err := json.Marshal(pendingInstall{Snapshot: path, ReplacedSHA256: replaced})
	if err != nil {
		return err
	}
	return i.writeInstalled(ctx, filepath.Join(i.layout.DataDir, pendingInstallName), raw, 0o600)
}

// recordedSnapshot is the snapshot the pending-install record names, when
// the record parses, its snapshot is a regular file in backups/, and the
// binary it holds is not this one; "" otherwise.
func (i *Installer) recordedSnapshot() string {
	raw, err := os.ReadFile(filepath.Join(i.layout.DataDir, pendingInstallName))
	if err != nil {
		return ""
	}
	var record pendingInstall
	if err := json.Unmarshal(raw, &record); err != nil || record.Snapshot == "" || record.ReplacedSHA256 == "" {
		return ""
	}
	if filepath.Dir(filepath.Clean(record.Snapshot)) != filepath.Clean(i.layout.BackupsDir) {
		return ""
	}
	if info, err := os.Lstat(record.Snapshot); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	self, err := i.selfPath()
	if err != nil {
		return ""
	}
	if sum, err := fileSum(self); err != nil || sum == record.ReplacedSHA256 {
		return ""
	}
	return record.Snapshot
}

// forgetSnapshot removes the pending-install record once the install has
// completed.
func (i *Installer) forgetSnapshot() {
	_ = os.Remove(filepath.Join(i.layout.DataDir, pendingInstallName))
}

// stoppedSnapshot is the way back a failed stopped-service install names.
type stoppedSnapshot struct {
	path string
	// holdsThisBinary: no snapshot was recorded by an earlier run, and this
	// one holds the binary being installed.
	holdsThisBinary bool
}

// leftStopped explains a failure after the service was stopped: it stays
// stopped, and how to go back.
func (i *Installer) leftStopped(err error, snap stoppedSnapshot) error {
	back := fmt.Sprintf("restore the snapshot %s (bin/gpuworks to %s, data/* to %s, server.yaml to %s) and follow recovery.txt in any operation directory the step names, then start the service",
		snap.path, i.layout.Binary(), i.layout.DataDir, i.layout.ConfigPath())
	if snap.holdsThisBinary {
		back = fmt.Sprintf("restore the cold backup taken before the first run of this install: no earlier run recorded its snapshot in %s, and %s holds this release's binary",
			i.layout.BackupsDir, snap.path)
	}
	return fmt.Errorf("%w; the service was left stopped. To go back, %s; or fix the cause and run install again", err, back)
}

// installedIsSelf reports whether the installed binary has the same bytes
// as the one running this install.
func (i *Installer) installedIsSelf() bool {
	self, err := i.selfPath()
	if err != nil {
		return false
	}
	a, errA := fileSum(self)
	b, errB := fileSum(i.layout.Binary())
	return errA == nil && errB == nil && a == b
}

func fileSum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// checkSnapshotSpace refuses when the snapshot (the members upgrade's
// snapshot takes) would not fit where it is written.
func (i *Installer) checkSnapshotSpace() error {
	var need uint64
	for _, member := range i.backupMembers() {
		if info, err := os.Stat(member); err == nil && info.Mode().IsRegular() {
			need += uint64(info.Size())
		}
	}
	probe := i.layout.BackupsDir
	for !fileExists(probe) {
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		probe = parent
	}
	if i.deps.FreeBytes == nil {
		return nil
	}
	free, err := i.deps.FreeBytes(probe)
	if err != nil {
		return nil //nolint:nilerr // Free-space measurement is advisory on unsupported filesystems, as in preflight.
	}
	if free < need {
		return fmt.Errorf("the pre-install snapshot needs %d bytes in %s, %d are free", need, probe, free)
	}
	return nil
}

// applyStoppedSteps runs every step's Apply as the service account.
func (i *Installer) applyStoppedSteps(ctx context.Context, cfg UnitConfig) error {
	account, err := i.serviceAccount(cfg)
	if err != nil {
		return err
	}
	for n, step := range i.stoppedSteps {
		if err := step.Apply(ctx, i.deps.Run, i.layout, account); err != nil {
			return fmt.Errorf("install step %d with the service stopped (%T): %w", n+1, step, err)
		}
	}
	return nil
}

// serviceAccount is the user and group the service of cfg runs as: the
// unit's User= and Group=, root for a root service, and whoever runs install
// for a detached one.
func (i *Installer) serviceAccount(cfg UnitConfig) (ServiceAccount, error) {
	name := cfg.ServiceUser
	switch name {
	case "":
		egid := os.Getegid
		if i.deps.Egid != nil {
			egid = i.deps.Egid
		}
		return ServiceAccount{Name: currentUserName(), UID: uint32(i.deps.Euid()), GID: uint32(egid())}, nil
	case "root":
		return ServiceAccount{Name: "root"}, nil
	}
	lookup := i.deps.LookupAccount
	if lookup == nil {
		lookup = lookupAccount
	}
	account, err := lookup(name)
	if err != nil {
		return ServiceAccount{}, fmt.Errorf("resolve service account %s: %w", name, err)
	}
	uid, err := strconv.ParseUint(account.UID, 10, 32)
	if err != nil {
		return ServiceAccount{}, fmt.Errorf("account %s has uid %q: %w", name, account.UID, err)
	}
	gidText := account.GID
	if cfg.ServiceGroup != "" {
		group, err := i.lookupCredentialGroup()
		if err != nil {
			return ServiceAccount{}, fmt.Errorf("resolve service group %s: %w", cfg.ServiceGroup, err)
		}
		gidText = group.Gid
	}
	gid, err := strconv.ParseUint(gidText, 10, 32)
	if err != nil {
		return ServiceAccount{}, fmt.Errorf("account %s has gid %q: %w", name, gidText, err)
	}
	return ServiceAccount{Name: name, UID: uint32(uid), GID: uint32(gid)}, nil
}
