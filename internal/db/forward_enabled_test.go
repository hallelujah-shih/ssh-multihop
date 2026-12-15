package db

import (
	"os"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// TestForward_CreateDefaultEnabled tests that a forward created without an
// explicit Enabled value ends up enabled (GORM default: true).
func TestForward_CreateDefaultEnabled(t *testing.T) {
	database := NewTestDB(t)

	forward := &Forward{
		Type:        LocalListenToRemote,
		ListenHost:  "local",
		ServiceHost: "remote",
		ListenAddr:  "127.0.0.1:8080",
		ServiceAddr: "127.0.0.1:8081",
	}

	if err := database.CreateForward(forward); err != nil {
		t.Fatalf("Failed to create forward: %v", err)
	}

	retrieved, err := database.GetForward(forward.ID)
	if err != nil {
		t.Fatalf("Failed to retrieve forward: %v", err)
	}
	if !retrieved.Enabled {
		t.Errorf("Expected newly created forward to be enabled, got false")
	}
}

// TestForward_SetEnabledPersists tests that toggling Enabled persists through
// UpdateForward and is visible in the ListForwardsWithStatus JOIN query.
func TestForward_SetEnabledPersists(t *testing.T) {
	database := NewTestDB(t)

	forward := &Forward{
		Type:        LocalListenToRemote,
		ListenHost:  "local",
		ServiceHost: "remote",
		ListenAddr:  "127.0.0.1:8082",
		ServiceAddr: "127.0.0.1:8083",
	}

	if err := database.CreateForward(forward); err != nil {
		t.Fatalf("Failed to create forward: %v", err)
	}

	// Disable
	forward.Enabled = false
	if err := database.UpdateForward(forward); err != nil {
		t.Fatalf("Failed to disable forward: %v", err)
	}

	retrieved, err := database.GetForward(forward.ID)
	if err != nil {
		t.Fatalf("Failed to retrieve forward: %v", err)
	}
	if retrieved.Enabled {
		t.Errorf("Expected disabled forward to persist Enabled=false, got true")
	}

	results, err := database.ListForwardsWithStatus()
	if err != nil {
		t.Fatalf("ListForwardsWithStatus failed: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("Expected 1 forward in JOIN results, got %d", len(results))
	}
	if results[0].Enabled {
		t.Errorf("Expected Enabled=false in JOIN results, got true")
	}
	if results[0].ToForward().Enabled {
		t.Errorf("Expected ToForward() to carry Enabled=false, got true")
	}

	// Re-enable
	retrieved.Enabled = true
	if err := database.UpdateForward(retrieved); err != nil {
		t.Fatalf("Failed to re-enable forward: %v", err)
	}
	reRetrieved, err := database.GetForward(forward.ID)
	if err != nil {
		t.Fatalf("Failed to retrieve forward: %v", err)
	}
	if !reRetrieved.Enabled {
		t.Errorf("Expected re-enabled forward to persist Enabled=true, got false")
	}
}

// TestAutoMigrate_BackfillsEnabledOnLegacyTable tests that AutoMigrate adds
// the enabled column to a table created with the old (pre-Enabled) schema and
// backfills existing rows to enabled=true.
func TestAutoMigrate_BackfillsEnabledOnLegacyTable(t *testing.T) {
	dbFile := "test_legacy_enabled.db"
	defer func() {
		if err := os.Remove(dbFile); err != nil {
			t.Logf("Failed to remove test database file: %v", err)
		}
	}()

	raw, err := gorm.Open(sqlite.Open(dbFile), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("Failed to open legacy database: %v", err)
	}

	// Create the forwards table by hand with the OLD schema (no enabled
	// column), in the exact single-line format GORM's CreateTable emits, so
	// the sqlite driver's DDL parser handles the migrate cleanly.
	createSQL := "CREATE TABLE `forwards` (`id` text,`type` varchar(20) NOT NULL,`listen_host` varchar(255) NOT NULL,`service_host` varchar(255) NOT NULL,`listen_addr` varchar(50) NOT NULL,`service_addr` varchar(50) NOT NULL,`max_conns` integer DEFAULT 0,`description` varchar(500),`created_at` timestamp,`updated_at` timestamp,PRIMARY KEY (`id`))"
	if err := raw.Exec(createSQL).Error; err != nil {
		t.Fatalf("Failed to create legacy forwards table: %v", err)
	}

	if err := raw.Exec(`
		INSERT INTO forwards (id, type, listen_host, service_host, listen_addr, service_addr)
		VALUES ('legacy-1', 'local_listen_to_remote', 'local', 'remote', '127.0.0.1:8084', '127.0.0.1:8085')
	`).Error; err != nil {
		t.Fatalf("Failed to insert legacy row: %v", err)
	}

	sqlDB, err := raw.DB()
	if err != nil {
		t.Fatalf("Failed to get legacy sql.DB: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Logf("Failed to close legacy database: %v", err)
	}

	// Re-open with the current model; AutoMigrate must add the column and
	// backfill the existing row.
	database, err := New(Config{Path: dbFile})
	if err != nil {
		t.Fatalf("Failed to open database with New(): %v", err)
	}
	defer func() {
		if err := database.Close(); err != nil {
			t.Logf("Failed to close database: %v", err)
		}
	}()

	retrieved, err := database.GetForward("legacy-1")
	if err != nil {
		t.Fatalf("Failed to retrieve legacy forward: %v", err)
	}
	if !retrieved.Enabled {
		t.Errorf("Expected legacy row to be backfilled with enabled=true, got false")
	}

	results, err := database.ListForwardsWithStatus()
	if err != nil {
		t.Fatalf("ListForwardsWithStatus failed: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("Expected 1 forward in JOIN results, got %d", len(results))
	}
	if !results[0].Enabled {
		t.Errorf("Expected Enabled=true in JOIN results for legacy row, got false")
	}
}
