package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

const stateSchema = `CREATE TABLE IF NOT EXISTS ` + stateTable + ` (
	old_id bigint PRIMARY KEY,
	status text NOT NULL,
	reason text NOT NULL DEFAULT '',
	polaris_sub text NOT NULL DEFAULT '',
	phone_masked text NOT NULL DEFAULT '',
	updated_at timestamptz NOT NULL DEFAULT now()
);`

type applyReport struct {
	Command        string          `json:"command"`
	TotalApproved  int             `json:"totalApproved"`
	Added          int             `json:"added"`
	Rebound        int             `json:"rebound"`
	AlreadyBound   int             `json:"alreadyBound"`
	TestIsolated   int             `json:"testIsolated"`
	Isolated       int             `json:"isolated"`
	Retryable      int             `json:"retryable"`
	Items          []applyItem     `json:"items"`
	ApprovalIssues []approvalIssue `json:"approvalIssues"`
}

type applyItem struct {
	OldID   int64  `json:"oldId"`
	Phone   string `json:"phone"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
}

func runApply(ctx context.Context, db *dbPool, cfg config) (applyReport, int, error) {
	rep := applyReport{Command: "apply", Items: []applyItem{}, ApprovalIssues: []approvalIssue{}}
	if cfg.mgmtID == "" || cfg.mgmtSecret == "" {
		return rep, 2, errors.New("POLARIS_MANAGEMENT_CLIENT_ID and POLARIS_MANAGEMENT_CLIENT_SECRET are required for apply")
	}
	if !cfg.hasTestList {
		return rep, 2, errors.New("TEST_LOGINS is required for apply")
	}
	if cfg.approvals == "" {
		return rep, 2, errors.New("POLARIS_APPROVALS is required for apply")
	}
	mat, err := loadMaterials(cfg, true)
	if err != nil {
		return rep, 2, err
	}
	if _, err := db.Exec(ctx, stateSchema); err != nil {
		return rep, 2, fmt.Errorf("create migration state table: %w", err)
	}
	users, err := readUsers(ctx, db)
	if err != nil {
		return rep, 2, fmt.Errorf("read users: %w", err)
	}
	state, _, err := readState(ctx, db)
	if err != nil {
		return rep, 2, fmt.Errorf("read migration state: %w", err)
	}
	byID := map[int64]userRow{}
	for _, u := range users {
		byID[u.id] = u
	}
	// Record explicitly isolated test accounts without ever calling Polaris for them.
	for _, u := range users {
		if !u.phoneOK || !mat.testPhones[u.normPh] {
			continue
		}
		masked := maskPhone(u.phoneRaw)
		if u.bound {
			if err := upsertState(ctx, db, u.id, "isolated", "test_account_bound", "", masked); err != nil {
				return rep, 2, err
			}
			rep.Isolated++
			rep.Items = append(rep.Items, applyItem{OldID: u.id, Phone: masked, Outcome: "isolated", Reason: "test_account_bound"})
			state[u.id] = stateRow{oldID: u.id, status: "isolated", reason: "test_account_bound", masked: masked}
			continue
		}
		if err := upsertState(ctx, db, u.id, "isolated", "test_account", "", masked); err != nil {
			return rep, 2, err
		}
		rep.TestIsolated++
		rep.Items = append(rep.Items, applyItem{OldID: u.id, Phone: masked, Outcome: "test_isolated", Reason: "test_account"})
		state[u.id] = stateRow{oldID: u.id, status: "isolated", reason: "test_account", masked: masked}
	}
	if len(mat.issues) > 0 {
		rep.ApprovalIssues = append(rep.ApprovalIssues, mat.issues...)
	}
	approvals := append([]approval(nil), mat.approvals...)
	slices.SortFunc(approvals, func(a, b approval) int {
		if a.oldID < b.oldID {
			return -1
		}
		if a.oldID > b.oldID {
			return 1
		}
		return 0
	})
	mgmt := newMgmtClient(cfg)
	for _, ap := range approvals {
		rep.TotalApproved++
		u, ok := byID[ap.oldID]
		if !ok {
			rep.ApprovalIssues = append(rep.ApprovalIssues, approvalIssue{OldID: ap.oldID, Reason: "unknown_old_id"})
			continue
		}
		masked := maskPhone(u.phoneRaw)
		if u.phoneOK && mat.testPhones[u.normPh] {
			continue
		}
		if st, ok := state[ap.oldID]; ok && st.status == "isolated" && st.reason != "test_account" {
			rep.Isolated++
			rep.Items = append(rep.Items, applyItem{OldID: u.id, Phone: masked, Outcome: "isolated", Reason: st.reason})
			continue
		}
		if u.bound {
			if u.issuer != nil && u.sub != nil && *u.issuer == cfg.issuer && *u.sub != "" && (ap.sub == "" || ap.sub == *u.sub) {
				if st, ok := state[u.id]; ok && st.status == "remote_confirmed" && st.sub == *u.sub {
					if err := upsertState(ctx, db, u.id, "bound", "", *u.sub, masked); err != nil {
						return rep, 2, err
					}
				}
				rep.AlreadyBound++
				rep.Items = append(rep.Items, applyItem{OldID: u.id, Phone: masked, Outcome: "already_bound"})
				continue
			}
			if err := isolate(ctx, db, &rep, u.id, masked, "recycle_risk"); err != nil {
				return rep, 2, err
			}
			continue
		}
		if !u.phoneOK || u.normPh != ap.phone {
			if err := isolate(ctx, db, &rep, u.id, masked, "recycle_risk"); err != nil {
				return rep, 2, err
			}
			continue
		}
		if st, ok := state[u.id]; ok && st.status == "remote_confirmed" && st.sub != "" {
			if ap.sub != "" && ap.sub != st.sub {
				if err := isolate(ctx, db, &rep, u.id, masked, "recycle_risk"); err != nil {
					return rep, 2, err
				}
				continue
			}
			if err := bindAndRecord(ctx, db, &rep, cfg, u, st.sub, masked); err != nil {
				return rep, 2, err
			}
			continue
		}
		if err := upsertState(ctx, db, u.id, "creating", "", "", masked); err != nil {
			return rep, 2, err
		}
		status, sub, err := mgmt.createUser(ctx, ap.phone)
		if err != nil {
			if err := setRetry(ctx, db, &rep, u.id, masked, "retryable"); err != nil {
				return rep, 2, err
			}
			continue
		}
		switch {
		case status == 200 && sub != "":
			if ap.sub != "" && ap.sub != sub {
				if err := isolate(ctx, db, &rep, u.id, masked, "recycle_risk"); err != nil {
					return rep, 2, err
				}
				continue
			}
			if err := bindAndRecord(ctx, db, &rep, cfg, u, sub, masked); err != nil {
				return rep, 2, err
			}
		case status == 409 && sub != "":
			if ap.sub != sub {
				if err := isolate(ctx, db, &rep, u.id, masked, "recycle_risk"); err != nil {
					return rep, 2, err
				}
				continue
			}
			if err := bindAndRecord(ctx, db, &rep, cfg, u, sub, masked); err != nil {
				return rep, 2, err
			}
		case (status == 200 || status == 409) && sub == "":
			if err := isolate(ctx, db, &rep, u.id, masked, "missing_sub"); err != nil {
				return rep, 2, err
			}
		case status == 422:
			if err := isolate(ctx, db, &rep, u.id, masked, "unprocessable"); err != nil {
				return rep, 2, err
			}
		case status == 429 || status >= 500 || status == 401 || status == 403:
			if err := setRetry(ctx, db, &rep, u.id, masked, "retryable"); err != nil {
				return rep, 2, err
			}
		default:
			if err := isolate(ctx, db, &rep, u.id, masked, "rejected"); err != nil {
				return rep, 2, err
			}
		}
	}
	code := 0
	if rep.Isolated > 0 || rep.Retryable > 0 || len(rep.ApprovalIssues) > 0 {
		code = 1
	}
	return rep, code, nil
}

func isolate(ctx context.Context, db *dbPool, rep *applyReport, oldID int64, masked, reason string) error {
	if err := upsertState(ctx, db, oldID, "isolated", reason, "", masked); err != nil {
		return err
	}
	rep.Isolated++
	rep.Items = append(rep.Items, applyItem{OldID: oldID, Phone: masked, Outcome: "isolated", Reason: reason})
	return nil
}

func setRetry(ctx context.Context, db *dbPool, rep *applyReport, oldID int64, masked, reason string) error {
	if err := upsertState(ctx, db, oldID, "retry", reason, "", masked); err != nil {
		return err
	}
	rep.Retryable++
	rep.Items = append(rep.Items, applyItem{OldID: oldID, Phone: masked, Outcome: "retryable", Reason: reason})
	return nil
}

func upsertState(ctx context.Context, db *dbPool, oldID int64, status, reason, sub, masked string) error {
	_, err := db.Exec(ctx, `INSERT INTO `+stateTable+` (old_id, status, reason, polaris_sub, phone_masked, updated_at)
		VALUES ($1, $2, $3, $4, $5, now())
		ON CONFLICT (old_id) DO UPDATE SET status = excluded.status, reason = excluded.reason,
			polaris_sub = excluded.polaris_sub, phone_masked = excluded.phone_masked, updated_at = now()`,
		oldID, status, reason, sub, masked)
	return err
}

func duplicateSub(ctx context.Context, db *dbPool, issuer, sub string, oldID int64) (bool, error) {
	var exists bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM users WHERE polaris_issuer = $1 AND polaris_sub = $2 AND id <> $3
		UNION ALL
		SELECT 1 FROM `+stateTable+` WHERE polaris_sub = $2 AND old_id <> $3 AND status IN ('bound', 'remote_confirmed'))`,
		issuer, sub, oldID).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

func bindAndRecord(ctx context.Context, db *dbPool, rep *applyReport, cfg config, u userRow, sub, masked string) error {
	dup, err := duplicateSub(ctx, db, cfg.issuer, sub, u.id)
	if err != nil {
		return err
	}
	if dup {
		return isolate(ctx, db, rep, u.id, masked, "duplicate")
	}
	if err := upsertState(ctx, db, u.id, "remote_confirmed", "", sub, masked); err != nil {
		return err
	}
	tag, err := db.Exec(ctx, `UPDATE users SET polaris_issuer = $1, polaris_sub = $2
		WHERE id = $3 AND polaris_issuer IS NULL AND polaris_sub IS NULL AND phone = $4`,
		cfg.issuer, sub, u.id, u.phoneRaw)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		var issuer, curSub *string
		var phone *string
		if err := db.QueryRow(ctx, "SELECT polaris_issuer, polaris_sub, phone FROM users WHERE id = $1", u.id).Scan(&issuer, &curSub, &phone); err != nil {
			return err
		}
		if issuer != nil || curSub != nil {
			return isolate(ctx, db, rep, u.id, masked, "binding_exists")
		}
		if phone == nil || *phone != u.phoneRaw {
			return isolate(ctx, db, rep, u.id, masked, "recycle_risk")
		}
		return isolate(ctx, db, rep, u.id, masked, "binding_conflict")
	}
	if err := upsertState(ctx, db, u.id, "bound", "", sub, masked); err != nil {
		return err
	}
	rep.Added++
	rep.Items = append(rep.Items, applyItem{OldID: u.id, Phone: masked, Outcome: "added"})
	return nil
}
