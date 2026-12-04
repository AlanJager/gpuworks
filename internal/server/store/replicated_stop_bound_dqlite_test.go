//go:build linux && dqlite

package store

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// With a leader, a stop changes nothing a write does, however late in the
// stop it comes: on a real database node that leads, with the stop's
// deadline already past and no connection kept idle (each call searches for
// the leader again), a write in a transaction, a write outside one and a
// write on the scheduling pool all commit and read back, and nothing is
// logged as not sent. The stop gives up only waits that find no leader.
func TestAStoppingMembersWritesAfterTheDeadlineAreMadeWhileALeaderExists(t *testing.T) {
	ctx := dqliteTestContext(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := OpenRuntimeWith(ctx, filepath.Join(dir, "gpuworks.db"), bus.New(), OpenOptions{Backend: ReplicatedBackend()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	var logged bytes.Buffer
	st.SetLogger(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err := st.db.Exec("CREATE TABLE stop_writes (k TEXT PRIMARY KEY)").Error; err != nil {
		t.Fatal(err)
	}
	for _, db := range []*gorm.DB{st.db, st.schedulingDB} {
		pool, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		pool.SetMaxIdleConns(0)
	}

	st.BoundForStop(time.Now().Add(-time.Minute))
	writes := map[string]func() error{
		"in a transaction": func() error {
			return st.db.Transaction(func(tx *gorm.DB) error { return tx.Exec("INSERT INTO stop_writes VALUES ('tx')").Error })
		},
		"outside a transaction": func() error { return st.db.Exec("INSERT INTO stop_writes VALUES ('exec')").Error },
		"on the scheduling pool": func() error {
			return st.schedulingDB.Transaction(func(tx *gorm.DB) error { return tx.Exec("INSERT INTO stop_writes VALUES ('local')").Error })
		},
	}
	for name, write := range writes {
		began := time.Now()
		if err := write(); err != nil {
			t.Fatalf("a write %s after the stop's deadline, with a leader: %v", name, err)
		}
		if took := time.Since(began); took > 5*time.Second {
			t.Fatalf("a write %s after the deadline took %s", name, took)
		}
	}
	var keys []string
	if err := st.db.Raw("SELECT k FROM stop_writes ORDER BY k").Scan(&keys).Error; err != nil || strings.Join(keys, ",") != "exec,local,tx" {
		t.Fatalf("rows after the stop's deadline: %v (%v)", keys, err)
	}
	if strings.Contains(logged.String(), "not sent") || strings.Contains(logged.String(), "outcome") {
		t.Fatalf("writes with a leader were logged as given up:\n%s", logged.String())
	}
}
