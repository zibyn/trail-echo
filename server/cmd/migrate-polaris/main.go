// Command migrate-polaris plans, applies and checks the one-time binding of legacy
// Trail Echo accounts to Polaris subjects. It is a separate tool: the online API
// never holds the temporary Management API credentials.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
)

const stateTable = "polaris_migration_items"

type config struct {
	databaseURL string
	issuer      string
	mgmtID      string
	mgmtSecret  string
	approvals   string
	testLogins  string
	hasTestList bool
	backupFile  string
}

type approval struct {
	oldID int64
	phone string // E.164 +86
	sub   string
	line  int
}

type approvalIssue struct {
	OldID  int64  `json:"oldId,omitempty"`
	Reason string `json:"reason"`
}

type userRow struct {
	id       int64
	phone    *string
	issuer   *string
	sub      *string
	bound    bool
	normPh   string
	phoneOK  bool
	phoneRaw string
}

type stateRow struct {
	oldID  int64
	status string
	reason string
	sub    string
	masked string
}

type materials struct {
	approvals  []approval
	issues     []approvalIssue
	testPhones map[string]bool
	approvalBy map[int64]approval
	hasTest    bool
	hasAppr    bool
}

func main() {
	code := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr)
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: migrate-polaris plan|apply|check|finalize")
		return 2
	}
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintln(stderr, "migrate-polaris:", redact(err.Error()))
		return 2
	}
	db, err := openDB(ctx, cfg.databaseURL)
	if err != nil {
		fmt.Fprintln(stderr, "migrate-polaris:", redact(err.Error()))
		return 2
	}
	defer db.Close()
	if err := db.Ping(ctx); err != nil {
		fmt.Fprintln(stderr, "migrate-polaris: database:", redact(err.Error()))
		return 2
	}
	var code int
	var rep any
	switch args[0] {
	case "plan":
		rep, code, err = runPlan(ctx, db, cfg)
	case "apply":
		rep, code, err = runApply(ctx, db, cfg)
	case "check":
		rep, code, err = runCheck(ctx, db, cfg)
	case "finalize":
		rep, code, err = runFinalize(ctx, db, cfg)
	default:
		fmt.Fprintln(stderr, "usage: migrate-polaris plan|apply|check|finalize")
		return 2
	}
	if err != nil {
		fmt.Fprintln(stderr, "migrate-polaris:", redact(err.Error()))
		return 2
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(rep); err != nil {
		fmt.Fprintln(stderr, "migrate-polaris: report:", err)
		return 2
	}
	return code
}

func loadConfig() (config, error) {
	var c config
	c.databaseURL = strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if c.databaseURL == "" {
		return c, errors.New("DATABASE_URL is required")
	}
	c.issuer = strings.TrimSpace(os.Getenv("POLARIS_ISSUER"))
	if err := checkIssuer(c.issuer); err != nil {
		return c, err
	}
	c.mgmtID = strings.TrimSpace(os.Getenv("POLARIS_MANAGEMENT_CLIENT_ID"))
	c.mgmtSecret = strings.TrimSpace(os.Getenv("POLARIS_MANAGEMENT_CLIENT_SECRET"))
	c.approvals = strings.TrimSpace(os.Getenv("POLARIS_APPROVALS"))
	c.backupFile = strings.TrimSpace(os.Getenv("POLARIS_BACKUP_FILE"))
	if v, ok := os.LookupEnv("TEST_LOGINS"); ok && strings.TrimSpace(v) != "" {
		c.testLogins, c.hasTestList = v, true
	} else if ok {
		c.testLogins, c.hasTestList = "", true
	}
	return c, nil
}

func checkIssuer(s string) error {
	if s == "" {
		return errors.New("POLARIS_ISSUER is required")
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("POLARIS_ISSUER is not a valid issuer URL")
	}
	loopback := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return errors.New("POLARIS_ISSUER must be https")
	}
	return nil
}

var phoneLike = regexp.MustCompile(`(?:\+?86)?1[3-9][0-9]{9}`)

// redact keeps phone numbers out of stderr even when an upstream error echoes one.
func redact(s string) string {
	return phoneLike.ReplaceAllStringFunc(s, func(p string) string {
		return maskPhone(p)
	})
}

func maskPhone(p string) string {
	digits := p
	if i := strings.LastIndex(digits, "1"); i >= 0 && len(digits)-i == 11 {
		digits = digits[i:]
	}
	if len(digits) >= 7 {
		return digits[:3] + "****" + digits[len(digits)-4:]
	}
	return "****"
}

var phoneRE = regexp.MustCompile(`^(?:\+?86)?(1[3-9][0-9]{9})$`)

func normalizePhone(s string) (string, bool) {
	s = strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(s))
	m := phoneRE.FindStringSubmatch(s)
	if m == nil {
		return "", false
	}
	return "+86" + m[1], true
}

func loadMaterials(cfg config, strict bool) (materials, error) {
	m := materials{testPhones: map[string]bool{}, approvalBy: map[int64]approval{}}
	if cfg.hasTestList {
		m.hasTest = true
		for i, kv := range strings.Split(cfg.testLogins, ",") {
			kv = strings.TrimSpace(kv)
			if kv == "" {
				continue
			}
			phone, _, ok := strings.Cut(kv, ":")
			canon, okPhone := normalizePhone(phone)
			if !ok || !okPhone {
				if strict {
					return m, fmt.Errorf("TEST_LOGINS entry %d is malformed", i+1)
				}
				continue
			}
			m.testPhones[canon] = true
		}
	}
	if cfg.approvals != "" {
		rows, issues, err := readApprovals(cfg.approvals)
		if err == nil {
			m.hasAppr = true
			m.approvals = rows
			m.issues = append(m.issues, issues...)
			for _, a := range rows {
				m.approvalBy[a.oldID] = a
			}
		} else if strict {
			return m, err
		}
	}
	return m, nil
}

func readApprovals(path string) ([]approval, []approvalIssue, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, errors.New("approvals file is not readable")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 32<<20))
	if err != nil {
		return nil, nil, errors.New("approvals file is not readable")
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	if len(lines) == 0 || strings.TrimSpace(strings.TrimPrefix(lines[0], "\ufeff")) != "old_id,phone,sub" {
		return nil, nil, errors.New("approvals header must be old_id,phone,sub")
	}
	var rows []approval
	var issues []approvalIssue
	for i, line := range lines[1:] {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) != 3 {
			issues = append(issues, approvalIssue{Reason: "invalid_approval"})
			continue
		}
		id, errID := parseInt(parts[0])
		phone, okPhone := normalizePhone(parts[1])
		sub := strings.TrimSpace(parts[2])
		if errID != nil || id <= 0 || !okPhone || strings.ContainsAny(sub, " \t") {
			issues = append(issues, approvalIssue{OldID: id, Reason: "invalid_approval"})
			continue
		}
		rows = append(rows, approval{oldID: id, phone: phone, sub: sub, line: i + 2})
	}
	// Duplicate old IDs, phones or expected subjects are never guessed around.
	byID := map[int64]int{}
	byPhone := map[string]int{}
	bySub := map[string]int{}
	for _, a := range rows {
		byID[a.oldID]++
		byPhone[a.phone]++
		if a.sub != "" {
			bySub[a.sub]++
		}
	}
	var kept []approval
	for _, a := range rows {
		if byID[a.oldID] > 1 || byPhone[a.phone] > 1 || (a.sub != "" && bySub[a.sub] > 1) {
			issues = append(issues, approvalIssue{OldID: a.oldID, Reason: "duplicate"})
			continue
		}
		kept = append(kept, a)
	}
	return kept, issues, nil
}

func parseInt(s string) (int64, error) {
	s = strings.TrimSpace(s)
	var n int64
	if s == "" {
		return 0, errors.New("empty")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, errors.New("not a number")
		}
		if n > (1<<62)/10 {
			return 0, errors.New("too large")
		}
		n = n*10 + int64(r-'0')
	}
	return n, nil
}

type planReport struct {
	Command   string `json:"command"`
	ReadOnly  bool   `json:"readOnly"`
	Materials struct {
		TestLogins string `json:"testLogins"`
		Approvals  string `json:"approvals"`
	} `json:"materials"`
	Total          int             `json:"total"`
	Counts         map[string]int  `json:"counts"`
	Items          []planItem      `json:"items"`
	ApprovalIssues []approvalIssue `json:"approvalIssues"`
}

type planItem struct {
	OldID    int64  `json:"oldId"`
	Phone    string `json:"phone"`
	Category string `json:"category"`
	Reason   string `json:"reason,omitempty"`
}

func readUsers(ctx context.Context, db *dbPool) ([]userRow, error) {
	var archived bool
	if err := db.QueryRow(ctx, "SELECT to_regclass('polaris_legacy_phones') IS NOT NULL").Scan(&archived); err != nil {
		return nil, err
	}
	query := "SELECT id, phone, polaris_issuer, polaris_sub FROM users ORDER BY id"
	if archived {
		query = `SELECT u.id, COALESCE(u.phone, l.phone), u.polaris_issuer, u.polaris_sub
			FROM users u LEFT JOIN polaris_legacy_phones l ON l.old_id = u.id ORDER BY u.id`
	}
	rows, err := db.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []userRow
	for rows.Next() {
		var u userRow
		if err := rows.Scan(&u.id, &u.phone, &u.issuer, &u.sub); err != nil {
			return nil, err
		}
		u.bound = u.issuer != nil || u.sub != nil
		if u.phone != nil {
			u.phoneRaw = *u.phone
			u.normPh, u.phoneOK = normalizePhone(*u.phone)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func readState(ctx context.Context, db *dbPool) (map[int64]stateRow, bool, error) {
	var exists bool
	if err := db.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", stateTable).Scan(&exists); err != nil {
		return nil, false, err
	}
	if !exists {
		return map[int64]stateRow{}, false, nil
	}
	rows, err := db.Query(ctx, "SELECT old_id, status, reason, polaris_sub, phone_masked FROM "+stateTable)
	if err != nil {
		return nil, true, err
	}
	defer rows.Close()
	out := map[int64]stateRow{}
	for rows.Next() {
		var s stateRow
		if err := rows.Scan(&s.oldID, &s.status, &s.reason, &s.sub, &s.masked); err != nil {
			return nil, true, err
		}
		out[s.oldID] = s
	}
	return out, true, rows.Err()
}

func duplicateSubs(users []userRow, issuer string) map[string]bool {
	seen := map[string]int{}
	for _, u := range users {
		if u.issuer != nil && u.sub != nil && *u.issuer == issuer {
			seen[*u.sub]++
		}
	}
	dups := map[string]bool{}
	for sub, n := range seen {
		if n > 1 {
			dups[sub] = true
		}
	}
	return dups
}

func runPlan(ctx context.Context, db *dbPool, cfg config) (planReport, int, error) {
	var rep planReport
	rep.Command, rep.ReadOnly = "plan", true
	rep.Materials.TestLogins = "missing"
	if cfg.hasTestList {
		rep.Materials.TestLogins = "present"
	}
	rep.Materials.Approvals = "missing"
	mat, err := loadMaterials(cfg, false)
	if err != nil {
		return rep, 2, err
	}
	if mat.hasAppr {
		rep.Materials.Approvals = "present"
	}
	if mat.hasTest {
		rep.Materials.TestLogins = "present"
	}
	users, err := readUsers(ctx, db)
	if err != nil {
		return rep, 2, fmt.Errorf("read users: %w", err)
	}
	state, _, err := readState(ctx, db)
	if err != nil {
		return rep, 2, fmt.Errorf("read migration state: %w", err)
	}
	rep.Counts = map[string]int{"pending": 0, "bound": 0, "test": 0, "conflict": 0}
	rep.Items = []planItem{}
	rep.ApprovalIssues = append([]approvalIssue{}, mat.issues...)
	dups := duplicateSubs(users, cfg.issuer)
	seen := map[int64]bool{}
	for _, u := range users {
		seen[u.id] = true
		it := planItem{OldID: u.id, Phone: maskPhone(u.phoneRaw)}
		ap, hasAp := mat.approvalBy[u.id]
		st, hasState := state[u.id]
		switch {
		case u.bound:
			switch {
			case u.issuer == nil || u.sub == nil || *u.sub == "":
				it.Category, it.Reason = "conflict", "invalid_binding"
			case *u.issuer != cfg.issuer:
				it.Category, it.Reason = "conflict", "invalid_issuer"
			case mat.hasTest && u.phoneOK && mat.testPhones[u.normPh]:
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
		case !mat.hasTest:
			// Without the historical test list no unbound account is inferred real.
			it.Category, it.Reason = "pending", "materials_missing"
			if hasState && st.status == "isolated" && st.reason != "test_account" {
				it.Category, it.Reason = "conflict", st.reason
			}
		case u.phoneOK && mat.testPhones[u.normPh]:
			if hasState && st.status == "bound" {
				it.Category, it.Reason = "conflict", "state_mismatch"
			} else if hasState && st.status == "isolated" && st.reason != "test_account" {
				it.Category, it.Reason = "conflict", st.reason
			} else {
				it.Category = "test"
			}
		case !mat.hasAppr:
			it.Category, it.Reason = "pending", "materials_missing"
			if hasState && st.status == "isolated" && st.reason != "test_account" {
				it.Category, it.Reason = "conflict", st.reason
			}
		case !u.phoneOK:
			it.Category, it.Reason = "conflict", "invalid_phone"
		case !hasAp:
			if hasState && st.status == "isolated" {
				it.Category, it.Reason = "conflict", st.reason
			} else if hasState && (st.status == "retry" || st.status == "creating" || st.status == "remote_confirmed") {
				it.Category, it.Reason = "conflict", "retryable"
			} else {
				it.Category, it.Reason = "pending", "unapproved"
			}
		case hasAp && u.normPh != ap.phone:
			it.Category, it.Reason = "conflict", "recycle_risk"
		case hasAp:
			switch {
			case hasState && st.status == "isolated":
				it.Category, it.Reason = "conflict", st.reason
			case hasState && (st.status == "creating" || st.status == "retry" || st.status == "remote_confirmed"):
				it.Category, it.Reason = "conflict", "retryable"
			default:
				it.Category, it.Reason = "pending", "approved"
			}
		default:
			// Unreachable while materials are present; treated as unverified.
			it.Category, it.Reason = "pending", "unverified"
		}
		rep.Counts[it.Category]++
		rep.Total++
		rep.Items = append(rep.Items, it)
	}
	for _, a := range mat.approvals {
		if _, ok := seen[a.oldID]; !ok {
			rep.ApprovalIssues = append(rep.ApprovalIssues, approvalIssue{OldID: a.oldID, Reason: "unknown_old_id"})
		}
	}
	return rep, 0, nil
}
