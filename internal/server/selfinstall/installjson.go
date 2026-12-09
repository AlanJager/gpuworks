package selfinstall

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// installJSONFile is where installers before v26.11.0 recorded an
// installation's settings, before server.yaml. Nothing writes it any more,
// and this release does not read it: such an installation is refused
// (refusePreServerYAML). A copy left beside server.yaml by an earlier
// conversion is still one of the installation's own files.
const installJSONFile = "install.json"

func (l Layout) installJSONPath() string { return filepath.Join(l.Dir, installJSONFile) }

// refusePreServerYAML refuses an installation whose settings are still in
// install.json, with no server.yaml beside it: the layout installers before
// v26.11.0 left, outside every support window (ADR 0122). Earlier releases
// converted it; this one only looks. It reads nothing but whether the two
// files exist, and converts, moves, writes and removes nothing, so the
// operator can still upgrade the installation with a release inside the
// window that converts it.
func (l Layout) refusePreServerYAML() error {
	if _, err := os.Stat(l.ConfigPath()); !errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if _, err := os.Stat(l.installJSONPath()); err != nil {
		return nil
	}
	return PreServerYAMLRefusal(l.Dir, l.installJSONPath()+", no server.yaml", l.installJSONPath())
}

// PreServerYAMLRefusal is the refusal of an installation made before
// server.yaml at dir; found names what gave it away. The way out it names is
// the one a release inside the window offers: that release's binary adopts
// the installation with `install --dir`, from any binary, and an upgrade to
// this release follows.
func PreServerYAMLRefusal(dir, found, foundParam string) error {
	fix := "gpuworks install --dir " + dir
	return messages.NewProductError(messages.ErrorInstallationPredatesServerYAML,
		fmt.Sprintf("%s was installed by a release before v26.11.0 (%s), and this release no longer converts that layout: "+
			"adopt it with the gpuworks binary of a v26.11 or v26.12 package (`%s`), then upgrade to this release; nothing was changed", dir, found, fix),
		map[string]any{"dir": dir, "found": foundParam, "fix": fix})
}
