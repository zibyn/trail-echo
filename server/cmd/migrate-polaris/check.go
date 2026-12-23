package main

import (
	"context"
	"errors"
	"fmt"
)

type checkReport struct {
	Command        string          `json:"command"`
	Total          int             `json:"total"`
	Counts         map[string]int  `json:"counts"`
	Items          []checkItem     `json:"items"`
	ApprovalIssues []approvalIssue `json:"approvalIssues"`
	StateIssues    []approvalIssue `json:"stateIssues"`
	Conserved      bool            `json:"conserved"`
	OK             bool            `json:"ok"`
	LoginGate      string          `json:"loginGate"`
}

type checkItem struct {
	OldID    int64  `json:"oldId"`
	Phone    string `json:"phone"`
	Category string `json:"category"`
	Reason   string `json:"reason,omitempty"`
}

func runCheck(ctx context.Context, db *dbPool, cfg config) (checkReport, int, error) {
	rep := checkReport{Command: "check", Items: []checkItem{}, ApprovalIssues: []approvalIssue{}, StateIssues: []approvalIssue{}}
	if !cfg.hasTestList {
		return rep, 2, errors.New("TEST_LOGINS is required for check")
	}
	if cfg.approvals == "" {
		return rep, 2, errors.New("POLARIS_APPROVALS is required for check")
	}
	mat, err := loadMaterials(cfg, true)
	if err != nil {
		return rep, 2, err
	}
	users, err := readUsers(ctx, db)
	if err != nil {
		return rep, 2, fmt.Errorf("read users: %w", err)
	}
	state, _, err := readState(ctx, db)
	if err != nil {
		return rep, 2, fmt.Errorf("read migration state: %w", err)
	}
	rep.Counts = map[string]int{"bound": 0, "test": 0, "unmapped": 0, "conflict": 0}
	rep.ApprovalIssues = append(rep.ApprovalIssues, mat.issues...)
	dups := duplicateSubs(users, cfg.issuer)
	byID := map[int64]userRow{}
	for _, u := range users {
		byID[u.id] = u
	}
	stateSubs := map[string][]int64{}
	for id, st := range state {
		if st.sub != "" && (st.status == "bound" || st.status == "remote_confirmed") {
			stateSubs[st.sub] = append(stateSubs[st.sub], id)
		}
	}
	stateDups := map[int64]bool{}
	for sub, ids := range stateSubs {
		if len(ids) > 1 {
			for _, id := range ids {
				stateDups[id] = true
				rep.StateIssues = append(rep.StateIssues, approvalIssue{OldID: id, Reason: "duplicate"})
			}
		}
		_ = sub
	}
	for _, u := range users {
		it := checkItem{OldID: u.id, Phone: maskPhone(u.phoneRaw)}
		ap, hasAp := mat.approvalBy[u.id]
		st, hasState := state[u.id]
		isTest := mat.hasTest && u.phoneOK && mat.testPhones[u.normPh]
		switch {
		case stateDups[u.id]:
			it.Category, it.Reason = "conflict", "duplicate"
		case u.bound:
			switch {
			case u.issuer == nil || u.sub == nil || *u.sub == "":
				it.Category, it.Reason = "conflict", "invalid_binding"
			case *u.issuer != cfg.issuer:
				it.Category, it.Reason = "conflict", "invalid_issuer"
			case isTest:
				it.Category, it.Reason = "conflict", "test_account_bound"
			case dups[*u.sub]:
				it.Category, it.Reason = "conflict", "duplicate"
			case hasState && st.status != "bound":
				it.Category, it.Reason = "conflict", "state_mismatch"
			case hasAp && ap.sub != "" && ap.sub != *u.sub:
				it.Category, it.Reason = "conflict", "recycle_risk"
			case hasAp && (!u.phoneOK || u.normPh != ap.phone):
				it.Category, it.Reason = "conflict", "recycle_risk"
			default:
				it.Category = "bound"
			}
		case isTest:
			if hasState && st.status == "bound" {
				it.Category, it.Reason = "conflict", "state_mismatch"
			} else if hasState && st.status == "isolated" && st.reason != "test_account" {
				it.Category, it.Reason = "conflict", st.reason
			} else {
				it.Category = "test"
			}
		case hasState && st.status == "isolated":
			it.Category, it.Reason = "conflict", st.reason
		case hasState && (st.status == "retry" || st.status == "creating" || st.status == "remote_confirmed"):
			it.Category, it.Reason = "conflict", "retryable"
		case hasState && st.status == "bound":
			it.Category, it.Reason = "conflict", "state_mismatch"
		case !u.phoneOK:
			it.Category, it.Reason = "conflict", "invalid_phone"
		case hasAp:
			if u.normPh != ap.phone {
				it.Category, it.Reason = "conflict", "recycle_risk"
			} else {
				it.Category, it.Reason = "unmapped", "approved_not_applied"
			}
		default:
			it.Category, it.Reason = "unmapped", "unapproved"
		}
		rep.Counts[it.Category]++
		rep.Total++
		rep.Items = append(rep.Items, it)
	}
	for _, a := range mat.approvals {
		u, ok := byID[a.oldID]
		if !ok {
			rep.ApprovalIssues = append(rep.ApprovalIssues, approvalIssue{OldID: a.oldID, Reason: "unknown_old_id"})
			continue
		}
		if mat.testPhones[u.normPh] {
			continue
		}
		if u.bound {
			if u.sub != nil && a.sub != "" && a.sub != *u.sub {
				rep.ApprovalIssues = append(rep.ApprovalIssues, approvalIssue{OldID: a.oldID, Reason: "recycle_risk"})
			}
			if u.normPh != a.phone {
				rep.ApprovalIssues = append(rep.ApprovalIssues, approvalIssue{OldID: a.oldID, Reason: "recycle_risk"})
			}
		} else if u.normPh != a.phone {
			rep.ApprovalIssues = append(rep.ApprovalIssues, approvalIssue{OldID: a.oldID, Reason: "recycle_risk"})
		}
	}
	for id, st := range state {
		if _, ok := byID[id]; !ok {
			rep.StateIssues = append(rep.StateIssues, approvalIssue{OldID: id, Reason: "state_unknown_user"})
			continue
		}
		if st.status == "bound" {
			u := byID[id]
			if !u.bound || u.sub == nil || *u.sub != st.sub {
				rep.StateIssues = append(rep.StateIssues, approvalIssue{OldID: id, Reason: "state_mismatch"})
			}
		}
	}
	sum := rep.Counts["bound"] + rep.Counts["test"] + rep.Counts["unmapped"] + rep.Counts["conflict"]
	rep.Conserved = sum == rep.Total && len(rep.Items) == rep.Total
	rep.OK = rep.Conserved && len(rep.ApprovalIssues) == 0 && len(rep.StateIssues) == 0 &&
		rep.Counts["unmapped"] == 0 && rep.Counts["conflict"] == 0
	rep.LoginGate = "closed"
	code := 0
	if rep.OK {
		rep.LoginGate = "open"
	} else {
		code = 1
	}
	return rep, code, nil
}
