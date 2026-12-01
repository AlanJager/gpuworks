package selfinstall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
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

// stopForStoppedSteps stops the installation's service, confirms nothing
// still serves its addresses, and makes sure there is a snapshot to go back
// to. On a refusal the service is started again when it was running, and
// nothing has changed.
//
// When the installed binary already is this one (a run of this install
// that failed before), the snapshot taken now would hold this binary, not the
// release to go back to; the newest snapshot of another release (the first
// run's) is named instead. Without one, the snapshot is taken and its note
// says the way back to the earlier release is the cold backup.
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
		if earlier := i.newestSnapshotNotOf(previous.ReleaseID); earlier != "" {
			i.io.Say("this release is already installed by an earlier run of this install; the way back is %s", earlier)
			return stoppedSnapshot{path: earlier}, nil
		}
	}
	i.io.Say("backing up the database, master key, server.yaml and current binary")
	path, err := i.createBackup(ctx, previous.ReleaseID)
	if err != nil {
		restart()
		return stoppedSnapshot{}, fmt.Errorf("create the pre-install snapshot: %w; nothing was changed", err)
	}
	return stoppedSnapshot{path: path, holdsThisBinary: i.installedIsSelf()}, nil
}

// stoppedSnapshot is the way back a failed stopped-service install names.
type stoppedSnapshot struct {
	path string
	// holdsThisBinary: no snapshot of an earlier release was found, and this
	// one holds the binary being installed.
	holdsThisBinary bool
}

// leftStopped explains a failure after the service was stopped: it stays
// stopped, and how to go back.
func (i *Installer) leftStopped(err error, snap stoppedSnapshot) error {
	back := fmt.Sprintf("restore the snapshot %s (bin/gpuworks to %s, data/* to %s, server.yaml to %s) and follow recovery.txt in any operation directory the step names, then start the service",
		snap.path, i.layout.Binary(), i.layout.DataDir, i.layout.ConfigPath())
	if snap.holdsThisBinary {
		back = fmt.Sprintf("restore the cold backup taken before the first run of this install: no snapshot of an earlier release is in %s, and %s holds this release's binary",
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

// newestSnapshotNotOf is the newest snapshot in backups/ of a release other
// than releaseID, or "".
func (i *Installer) newestSnapshotNotOf(releaseID string) string {
	entries, err := os.ReadDir(i.layout.BackupsDir)
	if err != nil {
		return ""
	}
	own := sanitizeReleaseID(releaseID) + "-"
	var newest string
	var newestAt time.Time
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() || !strings.HasSuffix(name, backupSuffix) || strings.HasPrefix(name, own) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if newest == "" || info.ModTime().After(newestAt) {
			newest, newestAt = filepath.Join(i.layout.BackupsDir, name), info.ModTime()
		}
	}
	return newest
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
		return ServiceAccount{Name: currentUserName(), UID: uint32(i.deps.Euid()), GID: uint32(os.Getegid())}, nil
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
