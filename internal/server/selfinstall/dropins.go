package selfinstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ErrDropInSetsOwnership reports drop-in content that sets a key uninstall
// establishes the unit's ownership by (CheckDropInContent).
var ErrDropInSetsOwnership = errors.New("drop-in changes the unit's start command or account")

// ownershipKeys are the unit settings uninstall reads to decide that a unit
// is this installation's: the command (validateUninstallUnit), the account
// (unitUser) and, for a unit older than server.yaml, the data directory
// (Environment=GPUWORKS_DATA_DIR=, checked separately).
var ownershipKeys = []string{"ExecStart", "User", "Group", "DynamicUser"}

// legacyDataEnv is the environment assignment an old unit named its data
// directory with.
const legacyDataEnv = "GPUWORKS_DATA_DIR="

// CheckDropInContent refuses drop-in content that sets ExecStart=, User=,
// Group=, DynamicUser= or GPUWORKS_DATA_DIR in Environment=, the settings
// uninstall establishes the unit's ownership by. It reads keys as systemd
// does: comment lines are skipped, blanks may surround "=", and a line ending
// in a backslash continues on the next. Not every systemd version skips a
// comment line inside a continuation, so every physical line that is not a
// comment is read as an assignment of its own as well, and a key either
// reading finds refuses. A key is compared whole, so ExecStartPre= is not
// ExecStart=. WriteDropIn calls it before writing, and uninstall before it
// accepts a product drop-in
// (docs/adr/0113-uninstall-removes-product-drop-ins.md).
func CheckDropInContent(content string) error {
	for _, lines := range [][]string{dropInAssignments(content), dropInPhysicalLines(content)} {
		for _, line := range lines {
			if err := checkAssignment(line); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkAssignment refuses one assignment that sets an ownership key.
func checkAssignment(line string) error {
	key, value, ok := strings.Cut(line, "=")
	if !ok {
		return nil
	}
	key = strings.TrimSpace(key)
	if slices.Contains(ownershipKeys, key) {
		return fmt.Errorf("%w: it sets %s=", ErrDropInSetsOwnership, key)
	}
	if key == "Environment" && strings.Contains(value, legacyDataEnv) {
		return fmt.Errorf("%w: it sets %s in Environment=", ErrDropInSetsOwnership, strings.TrimSuffix(legacyDataEnv, "="))
	}
	return nil
}

// dropInPhysicalLines is content's lines, trimmed, without comments and blank
// lines, and without joining continuations.
func dropInPhysicalLines(content string) []string {
	var out []string
	for _, raw := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		out = append(out, line)
	}
	return out
}

// dropInAssignments is content's logical lines: trimmed, comments and blank
// lines dropped, continuation lines joined.
func dropInAssignments(content string) []string {
	var out []string
	var cur strings.Builder
	continuing := false
	for _, raw := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			// systemd skips a comment line inside a continuation as well.
			continue
		}
		if line == "" && !continuing {
			continue
		}
		next, more := strings.CutSuffix(line, `\`)
		if continuing {
			cur.WriteString(" ")
		}
		cur.WriteString(next)
		continuing = more
		if !more {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// productDropInNames is every drop-in name the product writes beside the
// server's unit: KillModeDropInName and each name a hook declares.
func (i *Installer) productDropInNames() []string {
	names := []string{KillModeDropInName}
	for _, hook := range i.hooks {
		owner, ok := hook.(DropInOwner)
		if !ok {
			continue
		}
		for _, name := range owner.DropIns() {
			if dropInName.MatchString(name) && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	return names
}

// ownDropInDir is the drop-in directory beside unitPath, the only one the
// product writes into: <unit dir>/<unit>.d.
func ownDropInDir(unitPath string) string {
	return filepath.Clean(unitPath + ".d")
}

// productDropInFile is whether name, a file in the unit's own drop-in
// directory, carries one of the product's names.
func productDropInFile(name string, product []string) bool {
	base, ok := strings.CutSuffix(name, ".conf")
	return ok && slices.Contains(product, base)
}

// checkProductDropIn is nil when path is a regular file whose content sets
// no ownership key.
func checkProductDropIn(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return CheckDropInContent(string(content))
}

// unitDropIns lists the unit's own drop-in directory: the product's drop-ins
// (names in product) and every other .conf there. A missing directory has
// neither.
func unitDropIns(unitPath string, product []string) (own, other []string, err error) {
	dir := ownDropInDir(unitPath)
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, nil, fmt.Errorf("cannot inspect systemd override directory %s; inspect it before uninstalling", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".conf") {
			continue
		}
		path := filepath.Join(dir, name)
		if productDropInFile(name, product) {
			own = append(own, path)
		} else {
			other = append(other, path)
		}
	}
	return own, other, nil
}

// removeDropIns deletes the product drop-ins paths, which lie in one
// directory, then that directory when nothing is left in it. It reports
// whether the directory remains.
func removeDropIns(ctx context.Context, run Runner, paths []string) (dirKept bool, err error) {
	if len(paths) == 0 {
		return false, nil
	}
	for _, path := range paths {
		if err := run.Run(ctx, Command{Path: "rm", Args: []string{"-f", path}, Sudo: true}); err != nil {
			return true, fmt.Errorf("remove drop-in %s: %w", path, err)
		}
	}
	dir := filepath.Dir(paths[0])
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || len(entries) > 0 {
		return true, nil
	}
	if err := run.Run(ctx, Command{Path: "rmdir", Args: []string{dir}, Sudo: true}); err != nil {
		return true, fmt.Errorf("remove drop-in directory %s: %w", dir, err)
	}
	return false, nil
}

// uninstallDropIns is what uninstall does with the unit's own drop-in
// directory for an installation in mode: the product's drop-ins it removes,
// and the other .conf files it keeps. Under systemd the override check has
// already refused any other. Without a unit it is a retry after an uninstall
// that removed the unit and stopped before its drop-ins: the unit's name is
// fixed on a host, so with no unit nothing runs with these drop-ins, and the
// product-named ones that set no ownership key go, as any installation's
// uninstall would remove them; every other is kept. A unit that is not this
// installation's leaves its directory alone
// (docs/adr/0113-uninstall-removes-product-drop-ins.md, decision 8).
func (i *Installer) uninstallDropIns(mode string) (remove, keep []string, err error) {
	if i.layout.UnitDir == "" {
		return nil, nil, nil
	}
	unit := i.layout.UnitPath()
	if mode == ModeSystemd {
		return unitDropIns(unit, i.productDropInNames())
	}
	if _, err := os.Lstat(unit); !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	own, keep, err := unitDropIns(unit, i.productDropInNames())
	if err != nil {
		return nil, nil, err
	}
	for _, path := range own {
		if checkProductDropIn(path) == nil {
			remove = append(remove, path)
		} else {
			keep = append(keep, path)
		}
	}
	return remove, keep, nil
}
