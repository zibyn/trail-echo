package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/jackc/pgx/v5"
)

const legacyPhonesSchema = `CREATE TABLE IF NOT EXISTS polaris_legacy_phones (
	old_id bigint PRIMARY KEY,
	phone text NOT NULL,
	archived_at timestamptz NOT NULL DEFAULT now()
);`

// finalizeReport records the explicit post-check cleanup. It never contains a plaintext phone number.
type finalizeReport struct {
	Command              string `json:"command"`
	BackupConfirmed      bool   `json:"backupConfirmed"`
	CheckOK              bool   `json:"checkOk"`
	LoginGate            string `json:"loginGate"`
	ArchivedPhones       int    `json:"archivedPhones"`
	RevokedSessions      int    `json:"revokedSessions"`
	DroppedSessionsTable bool   `json:"droppedSessionsTable"`
	ConstraintAdded      bool   `json:"constraintAdded"`
	RemainingUnbound     int    `json:"remainingUnbound"`
}

// runFinalize is the explicit cleanup after reconciliation and a backup:
// revoke and drop old sessions, archive old phone numbers before removing them
// from users, and tighten the identity constraint for new writes. Existing
// isolated/test rows and the migration state table are left recoverable.
func runFinalize(ctx context.Context, db *dbPool, cfg config) (finalizeReport, int, error) {
	rep := finalizeReport{Command: "finalize", LoginGate: "closed"}
	if cfg.backupFile == "" {
		return rep, 2, errors.New("POLARIS_BACKUP_FILE is required for finalize")
	}
	info, err := os.Stat(cfg.backupFile)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return rep, 2, errors.New("POLARIS_BACKUP_FILE must point to a non-empty backup file")
	}
	rep.BackupConfirmed = true

	chk, code, err := runCheck(ctx, db, cfg)
	if err != nil {
		return rep, 2, err
	}
	rep.CheckOK, rep.LoginGate = chk.OK, chk.LoginGate
	if code != 0 || !chk.OK {
		return rep, 1, nil
	}

	err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "LOCK TABLE users IN EXCLUSIVE MODE"); err != nil {
			return err
		}
		var unbound int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM users
			WHERE polaris_issuer IS NULL OR polaris_sub IS NULL OR btrim(polaris_issuer) = '' OR btrim(polaris_sub) = ''`).Scan(&unbound); err != nil {
			return err
		}
		if unbound != chk.Counts["test"] {
			return fmt.Errorf("unbound accounts changed during check (%d unbound, %d test)", unbound, chk.Counts["test"])
		}
		if _, err := tx.Exec(ctx, legacyPhonesSchema); err != nil {
			return fmt.Errorf("create legacy phone archive: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO polaris_legacy_phones (old_id, phone, archived_at)
			SELECT id, phone, now() FROM users WHERE phone IS NOT NULL
			ON CONFLICT (old_id) DO UPDATE SET phone = EXCLUDED.phone, archived_at = EXCLUDED.archived_at`); err != nil {
			return fmt.Errorf("archive legacy phones: %w", err)
		}
		tag, err := tx.Exec(ctx, `UPDATE users SET phone = NULL WHERE phone IS NOT NULL`)
		if err != nil {
			return fmt.Errorf("remove legacy phones: %w", err)
		}
		rep.ArchivedPhones = int(tag.RowsAffected())

		var sessionsExists bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('sessions') IS NOT NULL`).Scan(&sessionsExists); err != nil {
			return err
		}
		if sessionsExists {
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM sessions`).Scan(&rep.RevokedSessions); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DROP TABLE sessions`); err != nil {
				return fmt.Errorf("drop legacy sessions: %w", err)
			}
			rep.DroppedSessionsTable = true
		}

		var constraintExists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_constraint
			WHERE conname = 'users_polaris_identity_required' AND conrelid = 'users'::regclass)`).Scan(&constraintExists); err != nil {
			return err
		}
		if !constraintExists {
			if _, err := tx.Exec(ctx, `ALTER TABLE users ADD CONSTRAINT users_polaris_identity_required
				CHECK (polaris_issuer IS NOT NULL AND polaris_sub IS NOT NULL
					AND btrim(polaris_issuer) <> '' AND btrim(polaris_sub) <> '') NOT VALID`); err != nil {
				return fmt.Errorf("tighten identity constraint: %w", err)
			}
			rep.ConstraintAdded = true
		}
		rep.RemainingUnbound = unbound
		return nil
	})
	if err != nil {
		return finalizeReport{Command: "finalize", BackupConfirmed: true, CheckOK: true, LoginGate: "open"}, 2, err
	}
	return rep, 0, nil
}
