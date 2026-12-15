package store

import (
	"errors"
	"testing"

	"gorm.io/gorm"
)

func TestMooncakeMigrationRollbackAndReplay(t *testing.T) {
	db := openImageBeforeCapabilities(t, "mooncake-restart")
	if err := migrateDB(db, []migration{migrationByVersion(t, 302)}); err != nil {
		t.Fatal(err)
	}
	step := migrationByVersion(t, 320)
	if step.Name != "image_mooncake" {
		t.Fatalf("unexpected migration %v", step.Name)
	}
	failure := step
	want := errors.New("abort after adding mooncake column")
	failure.Apply = func(tx *gorm.DB) error {
		if err := step.Apply(tx); err != nil {
			return err
		}
		return want
	}
	if err := applyMigration(db, failure); !errors.Is(err, want) || db.Migrator().HasColumn(&Image{}, "MooncakeSupported") {
		t.Fatalf("rollback failed: %v", err)
	}
	if err := migrateDB(db, []migration{step}); err != nil {
		t.Fatal(err)
	}
	read := func() *bool {
		var row Image
		if err := db.Select("mooncake_supported").Take(&row, 1).Error; err != nil {
			t.Fatal(err)
		}
		return row.MooncakeSupported
	}
	if read() != nil {
		t.Fatal("historical capability must remain unknown")
	}
	if err := db.Exec("UPDATE image_versions SET mooncake_supported = false WHERE id=1").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(&SchemaMigration{}, step.Version).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, []migration{step}); err != nil {
		t.Fatal(err)
	}
	if got := read(); got == nil || *got {
		t.Fatal("replay erased a known refusal")
	}
}
