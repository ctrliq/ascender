package policy

import (
	"context"
	"os"
	"testing"

	"github.com/ctrliq/ascender/internal/db"
)

// Before migration 0006 there is no settings table: the settings read as
// their defaults (enforcement disabled), without an error that would
// abort the transaction they are read in. The table is hidden by an empty
// schema on the search path, in a transaction that is rolled back.
func TestLoadValuesWithoutTable(t *testing.T) {
	url := os.Getenv("ASCENDER_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("ASCENDER_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	database, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	tx, err := database.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, stmt := range []string{`CREATE SCHEMA zz_policy_no_table`, `SET LOCAL search_path TO zz_policy_no_table, pg_catalog`} {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Skipf("cannot hide the table: %v", err)
		}
	}
	cfg, err := LoadConfig(ctx, tx, "secret")
	if err != nil {
		t.Fatalf("without the table: %v", err)
	}
	if cfg.Mode != ModeDisabled {
		t.Fatalf("mode %q, want disabled", cfg.Mode)
	}
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1`).Scan(&one); err != nil {
		t.Fatalf("the transaction did not survive: %v", err)
	}
}
