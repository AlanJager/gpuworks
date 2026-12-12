//go:build linux && dqlite

package cluster

import (
	"context"
	"testing"
	"time"
)

// A new single-member database listens on a port above the kernel's
// ephemeral range, so no outbound connection or port-0 listener on the host
// can take it between the server choosing it and the database process
// binding it ("failed to set bind address"), and its reservation is released
// once the process listens.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 GPUWORKS_DQLITE_CLIENT=upstream CGO_ENABLED=0 go test -tags dqlite,nosqlite3 -run '^TestANewSingleDatabaseListensOutsideTheEphemeralRange$' ./internal/server/cluster/
func TestANewSingleDatabaseListensOutsideTheEphemeralRange(t *testing.T) {
	requireDatabaseHelper(t)
	locks := t.TempDir()
	oldDir := databasePortLockDir
	databasePortLockDir = func() string { return locks }
	t.Cleanup(func() { databasePortLockDir = oldDir })
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	db, err := OpenSingleDatabase(ctx, t.TempDir(), "gpuworks.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	port := portOf(t, db.Address)
	low, high := ephemeralPorts()
	if port <= high || port < databasePortFloor {
		t.Fatalf("the database listens on %s, not above the ephemeral range %d-%d and the floor %d", db.Address, low, high, databasePortFloor)
	}
	// The reservation ends once the process listens: the address is the
	// process's now, and the next reservation may try the port and skip it
	// because it is in use, not because it is held.
	above, _ := databasePortBands()
	picks(port - above[0][0])
	t.Cleanup(func() { databasePortPick = randomPick })
	next, release, err := reserveDatabaseAddress()
	if err != nil {
		t.Fatal(err)
	}
	release()
	if next == db.Address {
		t.Fatalf("reserved %s, on which the database listens", next)
	}
}
