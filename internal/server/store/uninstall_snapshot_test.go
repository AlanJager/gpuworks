package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/uninstallcheck"
)

// changingInventoryDatabase is a WAL database with one node, whose WAL keeps
// every write (no checkpoint), and a second connection that writes to it the
// way a running server would.
func changingInventoryDatabase(t *testing.T) (string, *sql.DB) {
	t.Helper()
	_, path := migratedInventoryStore(t)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	for _, query := range []string{`PRAGMA journal_mode=WAL`, `PRAGMA wal_autocheckpoint=0`, `INSERT INTO nodes (id, uuid, name, state, token) VALUES (1,'node','changing','online','secret')`} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	return path, db
}

// useSnapshotCopied runs hook between the snapshot's copy and its second read
// for this test.
func useSnapshotCopied(t *testing.T, hook func()) {
	t.Helper()
	prev := uninstallSnapshotCopied
	uninstallSnapshotCopied = hook
	t.Cleanup(func() { uninstallSnapshotCopied = prev })
}

// shortSnapshotPause keeps the waits between snapshot attempts out of a test.
func shortSnapshotPause(t *testing.T) {
	t.Helper()
	prev := uninstallSnapshotPause
	uninstallSnapshotPause = time.Millisecond
	t.Cleanup(func() { uninstallSnapshotPause = prev })
}

// onlyDatabaseUnknown is the one item of a database the inventory refused,
// which must carry code and say why in its details.
func onlyDatabaseUnknown(t *testing.T, items []uninstallcheck.Item, code string) uninstallcheck.Item {
	t.Helper()
	if len(items) != 1 || items[0].ID != "server.database" || items[0].Status != uninstallcheck.Unknown {
		t.Fatalf("items = %+v, want only server.database unknown", items)
	}
	if items[0].Code != code || len(items[0].Details) != 1 || items[0].Details[0] == "" || items[0].Action == "" {
		t.Fatalf("server.database = %+v, want code %s with the reason in its details and an action", items[0], code)
	}
	return items[0]
}

// A database that changes after every copy and before the second read
// compares it is unknown, never a stale copy's inventory: the snapshot is
// tried uninstallSnapshotAttempts times and no more, the item says the
// database kept changing, and no private copy is left. The change is made at
// that moment every attempt; a writer racing the snapshot from outside only
// sometimes lands there (GWKS-701).
func TestUninstallInventoryOfADatabaseChangedWhileSnapshottingIsUnknown(t *testing.T) {
	path, db := changingInventoryDatabase(t)
	snapshots := t.TempDir()
	t.Setenv("TMPDIR", snapshots)
	shortSnapshotPause(t)
	changed := 0
	useSnapshotCopied(t, func() {
		changed++
		if _, err := db.Exec(`UPDATE nodes SET name=? WHERE id=1`, fmt.Sprintf("changed-mid-snapshot-%d", changed)); err != nil {
			t.Errorf("change the database mid-snapshot: %v", err)
		}
	})
	items := ReadUninstallInventory(context.Background(), path)
	if changed != uninstallSnapshotAttempts {
		t.Fatalf("the database was changed %d times mid-snapshot, want one per attempt (%d)", changed, uninstallSnapshotAttempts)
	}
	onlyDatabaseUnknown(t, items, messages.ErrorUninstallDatabaseChanging)
	entries, err := os.ReadDir(snapshots)
	if err != nil || len(entries) != 0 {
		t.Fatalf("the failed snapshots leaked: entries=%v err=%v", entries, err)
	}
}

// Every other refusal names its own reason and is not tried again: nothing
// about it changes by waiting.
func TestUninstallInventoryRefusalsNameTheirReason(t *testing.T) {
	attempts := func(t *testing.T) *int {
		n := 0
		useSnapshotCopied(t, func() { n++ })
		return &n
	}
	t.Run("a rollback journal", func(t *testing.T) {
		path, _ := changingInventoryDatabase(t)
		if err := os.WriteFile(path+"-journal", []byte("hot"), 0o600); err != nil {
			t.Fatal(err)
		}
		copied := attempts(t)
		onlyDatabaseUnknown(t, ReadUninstallInventory(context.Background(), path), messages.ErrorUninstallDatabaseRollbackJournal)
		if *copied != 0 {
			t.Fatalf("a database beside a rollback journal was copied %d times", *copied)
		}
	})
	t.Run("a file over the size limit", func(t *testing.T) {
		path, _ := changingInventoryDatabase(t)
		prev := maxUninstallSnapshotFileBytes
		maxUninstallSnapshotFileBytes = 1024
		t.Cleanup(func() { maxUninstallSnapshotFileBytes = prev })
		copied := attempts(t)
		item := onlyDatabaseUnknown(t, ReadUninstallInventory(context.Background(), path), messages.ErrorUninstallDatabaseSnapshotLimit)
		if *copied != 0 || !strings.Contains(item.Details[0], "over 1024") {
			t.Fatalf("copied %d times, details %q", *copied, item.Details)
		}
	})
	t.Run("the time limit", func(t *testing.T) {
		path, _ := changingInventoryDatabase(t)
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		item := onlyDatabaseUnknown(t, ReadUninstallInventory(ctx, path), messages.ErrorUninstallDatabaseSnapshotLimit)
		if !strings.Contains(item.Details[0], "time budget") {
			t.Fatalf("details %q, want the time budget named", item.Details)
		}
	})
	t.Run("the time limit reached between attempts", func(t *testing.T) {
		path, db := changingInventoryDatabase(t)
		prev := uninstallSnapshotPause
		uninstallSnapshotPause = time.Hour
		t.Cleanup(func() { uninstallSnapshotPause = prev })
		deadline, stop := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer stop()
		changed := 0
		useSnapshotCopied(t, func() {
			changed++
			if _, err := db.Exec(`UPDATE nodes SET name='changed' || ? WHERE id=1`, changed); err != nil {
				t.Errorf("change the database mid-snapshot: %v", err)
			}
		})
		start := time.Now()
		// ReadUninstallInventory's own limit is 10 s; the caller's is nearer.
		onlyDatabaseUnknown(t, ReadUninstallInventory(deadline, path), messages.ErrorUninstallDatabaseSnapshotLimit)
		// On a slow machine the deadline can pass during the first copy; it
		// is never followed by a second attempt, and the hour is not waited.
		if changed > 1 || time.Since(start) > time.Minute {
			t.Fatalf("%d attempts in %s, want the wait for a second one cut off at the deadline", changed, time.Since(start))
		}
	})
	t.Run("a caller that gave up", func(t *testing.T) {
		path, _ := changingInventoryDatabase(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		onlyDatabaseUnknown(t, ReadUninstallInventory(ctx, path), messages.ErrorUninstallDatabaseNotRead)
	})
	t.Run("no database file", func(t *testing.T) {
		onlyDatabaseUnknown(t, ReadUninstallInventory(context.Background(), filepath.Join(t.TempDir(), "gpuworks.db")), messages.ErrorUninstallDatabaseNotRead)
	})
	t.Run("a directory", func(t *testing.T) {
		onlyDatabaseUnknown(t, ReadUninstallInventory(context.Background(), t.TempDir()), messages.ErrorUninstallDatabaseNotRead)
	})
	t.Run("a database that cannot be opened for reading", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads a file of any mode")
		}
		path, _ := changingInventoryDatabase(t)
		if err := os.Chmod(path, 0o200); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
		onlyDatabaseUnknown(t, ReadUninstallInventory(context.Background(), path), messages.ErrorUninstallDatabaseNotRead)
	})
}

// The same database, written before the snapshot and not during it, is read:
// the unknown above comes from the change mid-snapshot, not from the fixture.
func TestUninstallInventoryOfADatabaseWrittenBeforeTheSnapshotIsRead(t *testing.T) {
	path, db := changingInventoryDatabase(t)
	if _, err := db.Exec(`UPDATE nodes SET name='changed-before' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	snapshots := t.TempDir()
	t.Setenv("TMPDIR", snapshots)
	copied := false
	useSnapshotCopied(t, func() { copied = true })
	items := inventoryByID(ReadUninstallInventory(context.Background(), path))
	if !copied {
		t.Fatal("the snapshot never reached its second read")
	}
	// Every persisted node is unknown (its live status is unverified), so
	// the read shows in the details: the snapshot holds the write made before
	// it, which is still only in the WAL.
	node, ok := items["server.nodes"]
	if !ok || len(node.Details) != 1 || !strings.Contains(node.Details[0], `name="changed-before"`) {
		t.Fatalf("server.nodes = %+v (present %v), want the node as written before the snapshot", node, ok)
	}
	if _, unknown := items["server.database"]; unknown {
		t.Fatalf("an unchanged database was unknown: %+v", items["server.database"])
	}
	entries, err := os.ReadDir(snapshots)
	if err != nil || len(entries) != 0 {
		t.Fatalf("the snapshot leaked after the read: entries=%v err=%v", entries, err)
	}
}

// One write landing between the copy and the second read, as a running
// server's heartbeat or checkpoint does, is not a database that cannot be
// read: the snapshot is taken again and the inventory is the database as it
// is after that write, never the first copy's (GWKS-1056).
func TestUninstallInventoryIsTakenAgainAfterOneWriteMidSnapshot(t *testing.T) {
	path, db := changingInventoryDatabase(t)
	snapshots := t.TempDir()
	t.Setenv("TMPDIR", snapshots)
	copies := 0
	useSnapshotCopied(t, func() {
		copies++
		if copies > 1 {
			return
		}
		if _, err := db.Exec(`UPDATE nodes SET name='changed-mid-snapshot' WHERE id=1`); err != nil {
			t.Errorf("change the database mid-snapshot: %v", err)
		}
	})
	items := inventoryByID(ReadUninstallInventory(context.Background(), path))
	if copies != 2 {
		t.Fatalf("the snapshot was copied %d times, want a second attempt after the one write", copies)
	}
	if database, unknown := items["server.database"]; unknown {
		t.Fatalf("one write mid-snapshot left the database unknown: %+v", database)
	}
	node, ok := items["server.nodes"]
	if !ok || len(node.Details) != 1 || !strings.Contains(node.Details[0], `name="changed-mid-snapshot"`) {
		t.Fatalf("server.nodes = %+v (present %v), want the node as the write left it, not the first copy", node, ok)
	}
	entries, err := os.ReadDir(snapshots)
	if err != nil || len(entries) != 0 {
		t.Fatalf("the snapshots leaked: entries=%v err=%v", entries, err)
	}
}
