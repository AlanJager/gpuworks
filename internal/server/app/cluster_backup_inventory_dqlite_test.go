//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

// GWKS-750: a member that lacks a file its database names writes no
// archive. The backup runs the material inventory a restore runs and refuses
// with a code that names every missing file, instead of writing an archive
// that inspect passes and only the restore refuses. Once the files are back,
// the same member backs up.
func TestClusterBackupRefusesAMemberMissingAReferencedFile(t *testing.T) {
	cfg, enrollmentAddress := enrollmentNativeConfig(t)
	if err := os.Chmod(cfg.DataDir, 0750); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()
	if _, err := InitializeEnrollment(ctx, cfg, enrollmentAddress, "https://"+enrollmentAddress); err != nil {
		t.Fatal(err)
	}
	if _, err := ActivateDatabaseAddress(ctx, cfg, testport.Address(t)); err != nil {
		t.Fatal(err)
	}
	running, err := store.OpenRuntime(ctx, filepath.Join(cfg.DataDir, "gpuworks.db"), bus.New(), store.ReplicatedBackend())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = running.Close() }()
	seedEveryMaterial(t, cfg.DataDir, running)
	moved := map[string]string{}
	for _, name := range []string{"images/offline.tar", "model-logos/logo.png"} {
		from := filepath.Join(cfg.DataDir, filepath.FromSlash(name))
		to := filepath.Join(t.TempDir(), filepath.Base(name))
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
		moved[from] = to
	}
	// The logo is a reference this member may not have received yet (ADR
	// 0095): the inventory, and so the restore, lets it be pending.
	dir := t.TempDir()
	_, err = BackupCluster(ctx, cfg, ClusterBackupOptions{Dir: dir, Timeout: 60 * time.Second})
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() != messages.ErrorClusterBackupMaterialMissing {
		t.Fatalf("backup of a member missing its offline image = %v, want %s", err, messages.ErrorClusterBackupMaterialMissing)
	}
	if got := product.Params(); got["paths"] != "images/offline.tar" || got["count"] != 1 {
		t.Fatalf("refused backup names %v, want the offline image alone", got)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Fatalf("a refused backup left %v in its directory (%v)", left, err)
	}
	for from, to := range moved {
		if err := os.Rename(to, from); err != nil {
			t.Fatal(err)
		}
	}
	backup, err := BackupCluster(ctx, cfg, ClusterBackupOptions{Dir: dir, Timeout: 60 * time.Second})
	if err != nil {
		t.Fatalf("backup once the files are back: %v", err)
	}
	if _, err := InspectClusterBackup(backup.Path); err != nil {
		t.Fatal(err)
	}
}
