package main

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// A failed finalize transaction must never report the login gate as open.
func TestRunFinalizeTransactionErrorClosesGate(t *testing.T) {
	baseURL := os.Getenv("TEST_DATABASE_URL")
	if baseURL == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, baseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	const schema = "migrate_finalize_failed_tx_test"
	schemaURL := baseURL
	if u, err := url.Parse(baseURL); err == nil {
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		schemaURL = u.String()
	} else {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE; CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
	})
	db, err := openDB(ctx, schemaURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(ctx, `
		CREATE TABLE users (
			id bigserial PRIMARY KEY,
			phone text,
			polaris_issuer text,
			polaris_sub text
		);
		CREATE TABLE sessions (token_hash bytea PRIMARY KEY, user_id bigint);
		CREATE VIEW sessions_dep AS SELECT * FROM sessions;`); err != nil {
		t.Fatal(err)
	}
	approvals := filepath.Join(t.TempDir(), "approvals.csv")
	if err := os.WriteFile(approvals, []byte("old_id,phone,sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(t.TempDir(), "backup.dump")
	if err := os.WriteFile(backup, []byte("pg_dump-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config{issuer: "https://polaris.example", approvals: approvals, hasTestList: true, backupFile: backup}
	rep, code, err := runFinalize(ctx, db, cfg)
	if err == nil {
		t.Fatal("finalize succeeded despite failing to drop sessions")
	}
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if rep.Command != "finalize" || !rep.BackupConfirmed || rep.CheckOK || rep.LoginGate != "closed" {
		t.Fatalf("failed finalize report: %+v", rep)
	}
}
