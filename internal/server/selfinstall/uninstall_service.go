package selfinstall

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrServiceOverrides reports systemd drop-ins that may change what a unit
// runs, so uninstall cannot establish from the unit alone that it is this
// installation's.
var ErrServiceOverrides = errors.New("cannot establish service ownership with systemd overrides")

// CheckUninstallServiceOverrides refuses ownership based on a base unit when a
// drop-in can change its effective command. product names the drop-ins the
// product itself writes (Installer.productDropInNames; nil for a unit the
// product writes none for): a file in the unit's own directory
// (<unit>.d beside it) with one of those names that sets no ownership key
// (CheckDropInContent) is the product's and is not an override. Every other
// .conf in any search path or prefix directory refuses, each listed by path
// (docs/adr/0113-uninstall-removes-product-drop-ins.md). Explicit searchDirs
// support isolated filesystem fixtures; callers normally use systemd's
// standard system paths.
func CheckUninstallServiceOverrides(unitPath string, product []string, searchDirs ...string) error {
	if len(searchDirs) == 0 {
		searchDirs = []string{
			"/etc/systemd/system.control", "/run/systemd/system.control",
			"/run/systemd/transient", "/run/systemd/generator.early",
			"/etc/systemd/system", "/etc/systemd/system.attached",
			"/run/systemd/system", "/run/systemd/system.attached",
			"/run/systemd/generator", "/usr/local/lib/systemd/system",
			"/usr/lib/systemd/system", "/lib/systemd/system", "/run/systemd/generator.late",
		}
	}
	searchDirs = append([]string{filepath.Dir(unitPath)}, searchDirs...)
	unit := filepath.Base(unitPath)
	suffix := filepath.Ext(unit)
	names := []string{unit + ".d", strings.TrimPrefix(suffix, ".") + ".d"}
	prefix := strings.TrimSuffix(unit, suffix)
	for n := strings.LastIndex(prefix, "-"); n >= 0; n = strings.LastIndex(prefix, "-") {
		names = append(names, prefix[:n+1]+suffix+".d")
		prefix = prefix[:n]
	}
	own := ownDropInDir(unitPath)
	seen := map[string]bool{}
	var refused []string
	for _, root := range searchDirs {
		for _, name := range names {
			dir := filepath.Clean(filepath.Join(root, name))
			if seen[dir] {
				continue
			}
			seen[dir] = true
			info, err := os.Lstat(dir)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("cannot inspect systemd override directory %s; inspect it before uninstalling", dir)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if !strings.HasSuffix(entry.Name(), ".conf") || strings.HasPrefix(entry.Name(), ".") {
					continue
				}
				path := filepath.Join(dir, entry.Name())
				if dir != own || !productDropInFile(entry.Name(), product) {
					refused = append(refused, path)
					continue
				}
				if err := checkProductDropIn(path); err != nil {
					refused = append(refused, fmt.Sprintf("%s (%v)", path, err))
				}
			}
		}
	}
	if len(refused) > 0 {
		return fmt.Errorf("%w: %s; inspect them before uninstalling", ErrServiceOverrides, strings.Join(refused, ", "))
	}
	return nil
}
