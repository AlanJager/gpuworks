package selfinstall

import (
	"os"
	"path/filepath"
	"testing"
)

// A data directory holding only the replicated database is an existing
// installation: install neither asks for nor records an admin password.
func TestInstallTreatsANativeDatabaseAsExisting(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.installSelf("gpuworks binary v1")
	if err := os.MkdirAll(filepath.Join(h.layout.DataDir, "gpuworks.db.dqlite"), 0o700); err != nil {
		t.Fatal(err)
	}
	req := h.quiet()
	req.Password = "an-ignored-password-1"

	report := h.mustInstall(req)

	if report.PasswordSource != PasswordUnchanged || report.Password != "" {
		t.Fatalf("password source = %q, password = %q", report.PasswordSource, report.Password)
	}
	if _, err := os.Stat(h.layout.CredentialsPath()); !os.IsNotExist(err) {
		t.Fatalf("initial credentials were written over a native database: %v", err)
	}
}

// Handing the tree to the service account shares it with the service group,
// but the replicated database and an import's operation directory (which
// holds a copy of master.key) stay owner-only: the native open refuses a
// directory anyone else can reach.
func TestInstallKeepsTheNativeDatabaseOwnerOnly(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.installSelf("gpuworks binary v1")
	h.users[DefaultServiceUser] = true
	native := filepath.Join(h.layout.DataDir, "gpuworks.db.dqlite")
	operation := filepath.Join(h.layout.DataDir, ".gpuworks-sqlite-import-123")
	for _, dir := range []string{native, operation} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	req := h.quiet()
	req.ServiceUser = DefaultServiceUser

	h.mustInstall(req)

	for _, dir := range []string{native, operation} {
		if !h.run.ranInOrder("sudo chmod -R g+rwX", "sudo find -P "+dir+" ( -type d -o -type f ) -exec chmod go-rwx {} +", "sudo find -P "+dir+" -type d -exec chmod g-s {} +") {
			t.Fatalf("%s was left shared with the group: %v", dir, h.run.executed())
		}
	}
}
