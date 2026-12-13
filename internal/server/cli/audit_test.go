package cli

import (
	"bytes"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// auditDatabase is dataDir/gpuworks.db with an administrator and a few audit
// events, and the store left open when keepOpen (a running server).
func auditDatabase(t *testing.T, keepOpen bool) (string, *store.Store) {
	t.Helper()
	db := seedAdmin(t, t.TempDir())
	st, err := store.Open(db, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecoverUserPassword("admin", "another-admin-password-2026"); err != nil {
		t.Fatal(err)
	}
	if !keepOpen {
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		return db, nil
	}
	t.Cleanup(func() { _ = st.Close() })
	return db, st
}

var headLine = regexp.MustCompile(`(?m)^head: id=(\d+) hash=([0-9a-f]{64})$`)

// The verification of a SQLite database prints what it checked, the chain
// head and the times to compare with the retention, and exits 0; it runs
// beside a server that holds the database open, and writes nothing.
func TestAuditVerifyPrintsTheHead(t *testing.T) {
	for _, running := range []bool{false, true} {
		db, _ := auditDatabase(t, running)
		var out bytes.Buffer
		if err := (Options{}).auditCommand([]string{"verify", "--db", db}, &out); err != nil {
			t.Fatalf("running=%v: %v\n%s", running, err, out.String())
		}
		text := out.String()
		m := headLine.FindStringSubmatch(text)
		if m == nil || m[1] != "2" || !strings.Contains(text, "checked: 2\n") || !strings.Contains(text, "latest_anchor: none\n") {
			t.Fatalf("running=%v output:\n%s", running, text)
		}
		if !regexp.MustCompile(`(?m)^oldest: \d{4}-\d\d-\d\dT`).MatchString(text) {
			t.Fatalf("no oldest time:\n%s", text)
		}
	}
}

// A changed row is found: AUDIT_CHAIN_BROKEN with its id, and an error so
// the command exits non-zero.
func TestAuditVerifyFindsABreak(t *testing.T) {
	db, _ := auditDatabase(t, false)
	st, err := store.Open(db, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Exec(`UPDATE audit_events SET actor_name = 'mallory' WHERE id = 1`).Error; err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	var out bytes.Buffer
	err = (Options{}).auditCommand([]string{"verify", "--db", db}, &out)
	if !errors.Is(err, errAuditChainBroken) || !strings.Contains(out.String(), "AUDIT_CHAIN_BROKEN: id=1") {
		t.Fatalf("err %v output:\n%s", err, out.String())
	}
	if code := Run(discardLog(), []string{"audit", "verify", "--db", db}, &bytes.Buffer{}, Options{}); code != 1 {
		t.Fatalf("exit code %d, want 1", code)
	}
}

// A database whose audit marker is newer than this build reads is refused
// with PLUGIN_STATE_TOO_NEW before its chain is read; a missing database
// and an unknown verb are refused too.
func TestAuditVerifyRefusals(t *testing.T) {
	db, _ := auditDatabase(t, false)
	st, err := store.Open(db, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetPluginMarker(extapi.Marker{Name: store.AuditMarker, Version: store.AuditMarkerVersion + 1, WrittenBy: "v27.6.0"}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	var out bytes.Buffer
	if err := (Options{}).auditCommand([]string{"verify", "--db", db}, &out); extapi.CodeOf(err) != extapi.ErrorStateTooNew {
		t.Fatalf("newer marker = %v", err)
	}
	if err := (Options{}).auditCommand([]string{"verify", "--db", filepath.Join(t.TempDir(), "none.db")}, &out); err == nil {
		t.Fatal("a missing database was verified")
	}
	if err := (Options{}).auditCommand([]string{"check"}, &out); err == nil || !strings.Contains(out.String(), "audit verify") {
		t.Fatalf("unknown verb = %v\n%s", err, out.String())
	}
}
