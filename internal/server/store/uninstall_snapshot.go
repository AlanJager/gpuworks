package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// uninstallSnapshot avoids even SQLite's WAL read-mark writes to the installed
// database's shared-memory sidecar. SQLite may recover/update only the private
// copy. Compare both sources again after copying: a changing database is unknown,
// never an empty or stale inventory. No schema or journal settings are changed.
//
// A var so a test can lower it; nothing else assigns it.
var maxUninstallSnapshotFileBytes int64 = 256 << 20

// Why a snapshot was not taken; ReadUninstallInventory turns each into the
// checklist item's code. Any other error is the copy itself failing.
var (
	// errUninstallSnapshotChanging: the database or its WAL differed between
	// the copy and the second read on every attempt.
	errUninstallSnapshotChanging = errors.New("database changed while collecting uninstall inventory")
	// errUninstallSnapshotJournal: a rollback journal lies beside the database.
	errUninstallSnapshotJournal = errors.New("rollback journal prevents a consistent uninstall inventory")
	// errUninstallSnapshotLimit: a file is over the size budget, or the time
	// budget (the caller's deadline) ran out.
	errUninstallSnapshotLimit = errors.New("inventory source exceeds the snapshot limits")
)

// A server that is running writes to its database now and then (a heartbeat,
// a checkpoint, the catalog sync of a start). One such write landing between
// the copy and the second read is not a database that cannot be read: the
// snapshot is taken again, after a pause that lets a burst of writes pass, up
// to uninstallSnapshotAttempts times and never past the caller's deadline. A
// database that changes during every attempt is still unknown.
const uninstallSnapshotAttempts = 5

// uninstallSnapshotPause is the wait before the second attempt; it doubles
// for each one after (0.2 s, 0.4 s, 0.8 s, 1.6 s: 3 s in all, inside the
// inventory's 10 s). A var so a test need not sit through it.
var uninstallSnapshotPause = 200 * time.Millisecond

// uninstallSnapshotCopied runs between the copy of the database and WAL and
// the second read that compares them, on every attempt. A test changes the
// database there, the one moment a change must make the attempt fail; nil in
// production.
var uninstallSnapshotCopied func()

func uninstallSnapshot(ctx context.Context, source string) (path string, cleanup func(), err error) {
	pause := uninstallSnapshotPause
	for attempt := 1; ; attempt++ {
		path, cleanup, err = uninstallSnapshotOnce(ctx, source)
		if !errors.Is(err, errUninstallSnapshotChanging) || attempt == uninstallSnapshotAttempts {
			return path, cleanup, uninstallSnapshotDeadline(ctx, err)
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", nil, uninstallSnapshotDeadline(ctx, ctx.Err())
		case <-timer.C:
		}
		pause *= 2
	}
}

// uninstallSnapshotDeadline names the time budget as the reason when it is
// what stopped the snapshot: the copy reports it as a bare context error.
func uninstallSnapshotDeadline(ctx context.Context, err error) error {
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) && !errors.Is(err, errUninstallSnapshotLimit) {
		return fmt.Errorf("%w: time budget: %w", errUninstallSnapshotLimit, err)
	}
	return err
}

func uninstallSnapshotOnce(ctx context.Context, source string) (path string, cleanup func(), err error) {
	if err := checkUninstallRollbackJournal(source); err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp("", "gpuworks-uninstall-inventory-")
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	path = filepath.Join(dir, "inventory.db")
	var fingerprints [2]string
	for idx, suffix := range []string{"", "-wal"} {
		fingerprints[idx], err = copyUninstallInventoryFile(ctx, source+suffix, path+suffix)
		if err != nil {
			cleanup()
			return "", nil, err
		}
	}
	if uninstallSnapshotCopied != nil {
		uninstallSnapshotCopied()
	}
	for idx, suffix := range []string{"", "-wal"} {
		current, readErr := copyUninstallInventoryFile(ctx, source+suffix, "")
		if readErr != nil {
			cleanup()
			return "", nil, readErr
		}
		if current != fingerprints[idx] {
			cleanup()
			return "", nil, errUninstallSnapshotChanging
		}
	}
	if err := checkUninstallRollbackJournal(source); err != nil {
		cleanup()
		return "", nil, err
	}
	return path, cleanup, nil
}

func copyUninstallInventoryFile(ctx context.Context, source, destination string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	input, err := os.Open(source)
	if errors.Is(err, os.ErrNotExist) && strings.HasSuffix(source, "-wal") {
		return "absent", nil
	}
	if err != nil {
		return "", err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return "", err
	}
	if info.Size() > maxUninstallSnapshotFileBytes {
		return "", fmt.Errorf("%w: %s is %d bytes, over %d", errUninstallSnapshotLimit, filepath.Base(source), info.Size(), maxUninstallSnapshotFileBytes)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("inventory source is not a regular file")
	}
	digest := sha256.New()
	var output *os.File
	var writer io.Writer = digest
	if destination != "" {
		output, err = os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return "", err
		}
		writer = io.MultiWriter(output, digest)
	}
	copyErr := copyUninstallSnapshot(ctx, writer, input)
	if output != nil {
		copyErr = errors.Join(copyErr, output.Close())
	}
	if copyErr != nil {
		return "", copyErr
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d:%s", info.Size(), hex.EncodeToString(digest.Sum(nil))), nil
}

// Check cancellation between bounded reads; a growing file cannot exceed the
// snapshot budget even when it grows after the initial stat.
func copyUninstallSnapshot(ctx context.Context, destination io.Writer, source io.Reader) error {
	buffer := make([]byte, 32<<10)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		count, readErr := source.Read(buffer)
		total += int64(count)
		if total > maxUninstallSnapshotFileBytes {
			return fmt.Errorf("%w: the file grew past %d bytes while it was copied", errUninstallSnapshotLimit, maxUninstallSnapshotFileBytes)
		}
		if count > 0 {
			written, writeErr := destination.Write(buffer[:count])
			if writeErr != nil {
				return writeErr
			}
			if written != count {
				return io.ErrShortWrite
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

// A rollback-journal transaction can spill uncommitted pages into the main
// database. A copied main file without its hot journal is not a safe snapshot.
func checkUninstallRollbackJournal(source string) error {
	if _, err := os.Lstat(source + "-journal"); !errors.Is(err, os.ErrNotExist) {
		return errUninstallSnapshotJournal
	}
	return nil
}
