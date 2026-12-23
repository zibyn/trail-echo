package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/jackc/pgx/v5/pgxpool"

	"trail-echo/server/api"
)

// migrationBinary builds the migration command the way operators run it:
// from server/, go run ./cmd/migrate-polaris plan|apply|check.
func migrationBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "migrate-polaris")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/migrate-polaris")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build migrate-polaris: %v\n%s", err, out)
	}
	return bin
}

type cliResult struct {
	code     int
	stdout   string
	stderr   string
	combined string
}

var migrationReservedEnv = map[string]bool{
	"DATABASE_URL": true, "POLARIS_ISSUER": true,
	"POLARIS_MANAGEMENT_CLIENT_ID": true, "POLARIS_MANAGEMENT_CLIENT_SECRET": true,
	"TEST_LOGINS": true, "POLARIS_APPROVALS": true, "POLARIS_BACKUP_FILE": true,
}

func migrationEnv(base map[string]string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if migrationReservedEnv[k] {
			continue
		}
		env = append(env, kv)
	}
	for k, v := range base {
		env = append(env, k+"="+v)
	}
	return env
}

func runMigration(t *testing.T, bin string, args []string, env map[string]string) cliResult {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = migrationEnv(env)
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("run migrate-polaris %v: %v", args, err)
	}
	return cliResult{code: code, stdout: out.String(), stderr: errb.String(), combined: out.String() + errb.String()}
}

// migrationDB empties the dedicated test database and installs the 02 schema.
func migrationDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if _, err := db.Exec(ctx, `DROP TABLE IF EXISTS polaris_migration_items, polaris_legacy_phones;
		DROP TABLE IF EXISTS polaris_webhook_events, pending_media_deletions, polaris_approved_sids, polaris_deletions, public_tracks, sync_photos, sync_waypoints, sync_groups, sync_tracks, team_tracks, team_messages, team_images, team_positions, team_members, teams, sessions, users CASCADE;
		DROP SEQUENCE IF EXISTS sync_rev;`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, usersSchema+teamsSchema+syncSchema+publicTracksSchema+`
		-- The old database has legacy sessions; migration must keep them until explicit finalize.
		CREATE TABLE IF NOT EXISTS sessions (
			token_hash bytea PRIMARY KEY,
			user_id bigint NOT NULL REFERENCES users ON DELETE CASCADE,
			created_at timestamptz NOT NULL DEFAULT now()
		);`); err != nil {
		t.Fatal(err)
	}
	return db
}

type fakeMgmtCall struct {
	Method string
	Path   string
	Auth   string
	Body   map[string]any
}

// fakeManagement is the Polaris Management API boundary: token endpoint plus POST /users.
// It never mocks the migration command's own behaviour.
type fakeManagement struct {
	*httptest.Server
	mu           sync.Mutex
	clientID     string
	clientSecret string
	tokens       map[string]bool
	users        map[string]string // identifier -> subject
	seq          int
	calls        []fakeMgmtCall
	tokenCalls   []url.Values
	omitSub      map[string]bool
	emptySub     map[string]bool
	status       map[string]int // forced status for identifier
	failOnce     map[string]int // forced status first call only
	dropOnce     map[string]bool
	signingKey   jose.JSONWebKey
	jwtSeq       int
}

func newFakeManagement(t *testing.T) *fakeManagement {
	t.Helper()
	f := &fakeManagement{
		clientID: "m2m-migration", clientSecret: "m2m-secret-value",
		tokens: map[string]bool{}, users: map[string]string{},
		omitSub: map[string]bool{}, emptySub: map[string]bool{},
		status: map[string]int{}, failOnce: map[string]int{}, dropOnce: map[string]bool{},
		signingKey: newRSAKey(t, "migration-k1"),
	}
	mux := http.NewServeMux()
	// The same issuer also serves OIDC discovery/JWKS so the real Trail Echo server can trust it.
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": f.URL, "jwks_uri": f.URL + "/jwks",
			"authorization_endpoint": f.URL + "/authorize", "token_endpoint": f.URL + "/token",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{f.signingKey.Public()}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		id, secret, ok := r.BasicAuth()
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		f.mu.Lock()
		f.tokenCalls = append(f.tokenCalls, form)
		f.mu.Unlock()
		if !ok || id != f.clientID || secret != f.clientSecret || form.Get("grant_type") != "client_credentials" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.seq++
		tok := fmt.Sprintf("mgmt-token-%d", f.seq)
		f.tokens[tok] = true
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": 600})
	})
	mux.HandleFunc("/v1/management/users", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		auth := r.Header.Get("Authorization")
		tok, _ := strings.CutPrefix(auth, "Bearer ")
		f.mu.Lock()
		f.calls = append(f.calls, fakeMgmtCall{Method: r.Method, Path: r.URL.Path, Auth: auth, Body: body})
		valid := f.tokens[tok]
		f.mu.Unlock()
		if !valid {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		identifier, _ := body["identifier"].(string)
		f.mu.Lock()
		drop := f.dropOnce[identifier]
		delete(f.dropOnce, identifier)
		forced := f.status[identifier]
		if forced == 0 {
			if s, ok := f.failOnce[identifier]; ok {
				delete(f.failOnce, identifier)
				forced = s
			}
		}
		f.mu.Unlock()
		if drop {
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			http.Error(w, "connection dropped", http.StatusInternalServerError)
			return
		}
		if forced != 0 {
			if forced == http.StatusUnprocessableEntity {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(422)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"title": "Unprocessable Entity", "status": 422,
					"detail": "refused identifier " + identifier,
				})
				return
			}
			http.Error(w, "forced", forced)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if sub, exists := f.users[identifier]; exists {
			resp := map[string]any{"title": "Conflict", "status": 409, "detail": "identifier taken"}
			if !f.omitSub[identifier] {
				resp["sub"] = sub
			}
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		f.seq++
		sub := fmt.Sprintf("sub-created-%d", f.seq)
		if !f.emptySub[identifier] {
			f.users[identifier] = sub
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sub": sub, "pending": false,
			"identifiers": []map[string]string{{"kind": "phone", "value": identifier}},
		})
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeManagement) preseed(identifier, sub string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.users[identifier] = sub
}

func (f *fakeManagement) setForced(identifier string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status[identifier] = status
}

func (f *fakeManagement) setFailOnce(identifier string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failOnce[identifier] = status
}

func (f *fakeManagement) setDropOnce(identifier string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dropOnce[identifier] = true
}

func (f *fakeManagement) setOmitSub(identifier string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.omitSub[identifier] = true
}

func (f *fakeManagement) setEmptySub(identifier string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.emptySub[identifier] = true
}

func (f *fakeManagement) subOf(identifier string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.users[identifier]
	return s, ok
}

func (f *fakeManagement) requestSnapshot() (calls []fakeMgmtCall, tokenCalls []url.Values) {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls = append([]fakeMgmtCall(nil), f.calls...)
	tokenCalls = append([]url.Values(nil), f.tokenCalls...)
	return
}

// accessToken signs a valid Trail Echo access token for the same issuer.
func (f *fakeManagement) accessToken(t *testing.T, sub string) string {
	t.Helper()
	f.mu.Lock()
	f.jwtSeq++
	seq := f.jwtSeq
	key := f.signingKey
	f.mu.Unlock()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithType(jose.ContentType("at+jwt")))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	raw, err := jwt.Signed(signer).Claims(map[string]any{
		"iss": f.URL, "aud": testAudience, "sub": sub, "client_id": testClientID,
		"sid": "sid-mig-" + fmt.Sprint(seq), "iat": now, "exp": now + 600,
	}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func migrationEnvFor(dbURL string, f *fakeManagement, approvals, testLogins string) map[string]string {
	env := map[string]string{
		"DATABASE_URL":                     dbURL,
		"POLARIS_ISSUER":                   f.URL,
		"POLARIS_MANAGEMENT_CLIENT_ID":     f.clientID,
		"POLARIS_MANAGEMENT_CLIENT_SECRET": f.clientSecret,
		"POLARIS_APPROVALS":                approvals,
	}
	if testLogins != "\x00absent" {
		env["TEST_LOGINS"] = testLogins
	}
	return env
}

func writeApprovals(t *testing.T, rows ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "approvals.csv")
	content := "old_id,phone,sub\n" + strings.Join(rows, "\n") + "\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

type planReport struct {
	Command   string `json:"command"`
	ReadOnly  bool   `json:"readOnly"`
	Materials struct {
		TestLogins string `json:"testLogins"`
		Approvals  string `json:"approvals"`
	} `json:"materials"`
	Total  int            `json:"total"`
	Counts map[string]int `json:"counts"`
	Items  []struct {
		OldID    int64  `json:"oldId"`
		Phone    string `json:"phone"`
		Category string `json:"category"`
		Reason   string `json:"reason"`
	} `json:"items"`
	ApprovalIssues []struct {
		OldID  int64  `json:"oldId"`
		Reason string `json:"reason"`
	} `json:"approvalIssues"`
}

func TestMigrationCLIPlanIsReadOnlyAndClassifies(t *testing.T) {
	db := migrationDB(t)
	ctx := context.Background()
	f := newFakeManagement(t)
	if _, err := db.Exec(ctx, `
		INSERT INTO users (id, phone, nickname) VALUES
			(1, '13800000001', '已核准未绑定'),
			(2, '13800000002', '未核准'),
			(3, '13900000003', '测试号'),
			(5, '13800000005', '号码不一致');
		INSERT INTO users (id, phone, nickname, polaris_issuer, polaris_sub) VALUES
			(4, '13800000004', '已绑定', '`+f.URL+`', 'sub-existing');
		SELECT setval('users_id_seq', 10);`); err != nil {
		t.Fatal(err)
	}
	approvals := writeApprovals(t, "1,13800000001,", "5,13800000099,")
	before, err := db.Exec(ctx, "SELECT 1")
	if err != nil || before.RowsAffected() != 1 {
		t.Fatal(err)
	}
	bin := migrationBinary(t)
	res := runMigration(t, bin, []string{"plan"}, migrationEnvFor(os.Getenv("TEST_DATABASE_URL"), f, approvals, "13900000003:123456"))
	if res.code != 0 {
		t.Fatalf("plan exit %d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
	}
	var rep planReport
	if err := json.Unmarshal([]byte(res.stdout), &rep); err != nil {
		t.Fatalf("plan output is not JSON: %v\n%s", err, res.stdout)
	}
	if rep.Command != "plan" || !rep.ReadOnly || rep.Total != 5 {
		t.Fatalf("plan header: %+v", rep)
	}
	if rep.Materials.TestLogins != "present" || rep.Materials.Approvals != "present" {
		t.Fatalf("materials: %+v", rep.Materials)
	}
	want := map[string]int{"pending": 2, "bound": 1, "test": 1, "conflict": 1}
	for k, v := range want {
		if rep.Counts[k] != v {
			t.Errorf("counts[%s] = %d, want %d (all: %v)", k, rep.Counts[k], v, rep.Counts)
		}
	}
	cats := map[int64]string{}
	for _, it := range rep.Items {
		cats[it.OldID] = it.Category
	}
	for id, cat := range map[int64]string{2: "pending", 3: "test", 4: "bound", 5: "conflict"} {
		if cats[id] != cat {
			t.Errorf("id %d category = %q, want %q", id, cats[id], cat)
		}
	}
	if cats[1] != "pending" {
		t.Errorf("approved-but-unbound id 1 category = %q, want pending", cats[1])
	}
	for _, raw := range []string{"13800000001", "13800000002", "13900000003", "13800000004", "13800000005", "13800000099"} {
		if strings.Contains(res.combined, raw) {
			t.Errorf("plan output leaked a plaintext phone number: %s", res.combined)
		}
	}
	if strings.Contains(res.combined, f.clientSecret) {
		t.Error("plan output leaked the management client secret")
	}
	calls, tokenCalls := f.requestSnapshot()
	if len(calls) != 0 || len(tokenCalls) != 0 {
		t.Fatalf("plan called the Management API: users=%v token=%v", calls, tokenCalls)
	}
	var stateTable bool
	if err := db.QueryRow(ctx, "SELECT to_regclass('polaris_migration_items') IS NOT NULL").Scan(&stateTable); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM users WHERE polaris_sub IS NULL").Scan(&count); err != nil || count != 4 {
		t.Fatalf("plan changed users: unbound=%d err=%v", count, err)
	}
	if stateTable {
		t.Fatal("plan created migration state tables; it must be read-only")
	}
	var phone, nickname string
	if err := db.QueryRow(ctx, "SELECT phone, nickname FROM users WHERE id = 1").Scan(&phone, &nickname); err != nil || phone != "13800000001" || nickname != "已核准未绑定" {
		t.Fatalf("plan altered legacy row: %q %q %v", phone, nickname, err)
	}
}

type applyReport struct {
	Command       string `json:"command"`
	TotalApproved int    `json:"totalApproved"`
	Added         int    `json:"added"`
	Rebound       int    `json:"rebound"`
	AlreadyBound  int    `json:"alreadyBound"`
	TestIsolated  int    `json:"testIsolated"`
	Isolated      int    `json:"isolated"`
	Retryable     int    `json:"retryable"`
	Items         []struct {
		OldID   int64  `json:"oldId"`
		Phone   string `json:"phone"`
		Outcome string `json:"outcome"`
		Reason  string `json:"reason"`
	} `json:"items"`
	ApprovalIssues []struct {
		OldID  int64  `json:"oldId"`
		Reason string `json:"reason"`
	} `json:"approvalIssues"`
}

type checkReport struct {
	Command string         `json:"command"`
	Total   int            `json:"total"`
	Counts  map[string]int `json:"counts"`
	Items   []struct {
		OldID    int64  `json:"oldId"`
		Phone    string `json:"phone"`
		Category string `json:"category"`
		Reason   string `json:"reason"`
	} `json:"items"`
	ApprovalIssues []struct {
		OldID  int64  `json:"oldId"`
		Reason string `json:"reason"`
	} `json:"approvalIssues"`
	Conserved bool   `json:"conserved"`
	OK        bool   `json:"ok"`
	LoginGate string `json:"loginGate"`
}

func decodePlan(t *testing.T, res cliResult) planReport {
	t.Helper()
	if res.code != 0 {
		t.Fatalf("plan exit %d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
	}
	var rep planReport
	if err := json.Unmarshal([]byte(res.stdout), &rep); err != nil {
		t.Fatalf("plan output: %v\n%s", err, res.stdout)
	}
	return rep
}

func decodeApply(t *testing.T, res cliResult, wantCode int) applyReport {
	t.Helper()
	if res.code != wantCode {
		t.Fatalf("apply exit %d, want %d\nstdout: %s\nstderr: %s", res.code, wantCode, res.stdout, res.stderr)
	}
	var rep applyReport
	if err := json.Unmarshal([]byte(res.stdout), &rep); err != nil {
		t.Fatalf("apply output: %v\n%s", err, res.stdout)
	}
	return rep
}

func decodeCheck(t *testing.T, res cliResult) checkReport {
	t.Helper()
	if res.code != 0 && res.code != 1 {
		t.Fatalf("check exit %d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
	}
	var rep checkReport
	if err := json.Unmarshal([]byte(res.stdout), &rep); err != nil {
		t.Fatalf("check output: %v\n%s", err, res.stdout)
	}
	return rep
}

func TestMigrationCLIApplyBindsOnceAndCheckPasses(t *testing.T) {
	db := migrationDB(t)
	ctx := context.Background()
	f := newFakeManagement(t)
	if _, err := db.Exec(ctx, `
		INSERT INTO users (id, phone, nickname, avatar) VALUES
			(7, '13800000007', '老王', 'avatar-7'),
			(8, '13900000008', '测试号', NULL);
		SELECT setval('users_id_seq', 20);`); err != nil {
		t.Fatal(err)
	}
	approvals := writeApprovals(t, "7,13800000007,")
	env := migrationEnvFor(os.Getenv("TEST_DATABASE_URL"), f, approvals, "13900000008:123456")
	bin := migrationBinary(t)

	plan := decodePlan(t, runMigration(t, bin, []string{"plan"}, env))
	if plan.Counts["pending"] != 1 || plan.Counts["test"] != 1 {
		t.Fatalf("plan before apply: %+v", plan.Counts)
	}

	first := decodeApply(t, runMigration(t, bin, []string{"apply"}, env), 0)
	if first.Command != "apply" || first.TotalApproved != 1 || first.Added != 1 || first.Rebound != 0 || first.Isolated != 0 || first.Retryable != 0 || first.TestIsolated != 1 {
		t.Fatalf("first apply: %+v", first)
	}
	calls, tokenCalls := f.requestSnapshot()
	if len(tokenCalls) != 1 || tokenCalls[0].Get("grant_type") != "client_credentials" {
		t.Fatalf("token calls: %v", tokenCalls)
	}
	if len(calls) != 1 {
		t.Fatalf("users calls: %+v", calls)
	}
	if calls[0].Method != "POST" || calls[0].Path != "/v1/management/users" {
		t.Fatalf("users call: %+v", calls[0])
	}
	if !strings.HasPrefix(calls[0].Auth, "Bearer ") {
		t.Fatalf("missing bearer token: %q", calls[0].Auth)
	}
	if len(calls[0].Body) != 1 || calls[0].Body["identifier"] != "+8613800000007" {
		t.Fatalf("create body must carry only normalised identifier: %#v", calls[0].Body)
	}
	sub, ok := f.subOf("+8613800000007")
	if !ok || sub == "" {
		t.Fatal("no remote user created for the approved number")
	}
	if _, testCreated := f.subOf("+8613900000008"); testCreated {
		t.Fatal("test account was registered in Polaris")
	}
	var gotSub string
	var phone, nickname, avatar string
	if err := db.QueryRow(ctx, "SELECT polaris_issuer, polaris_sub, phone, nickname, avatar FROM users WHERE id = 7").
		Scan(new(string), &gotSub, &phone, &nickname, &avatar); err != nil {
		t.Fatal(err)
	}
	if gotSub != sub || phone != "13800000007" || nickname != "老王" || avatar != "avatar-7" {
		t.Fatalf("bound row changed: sub=%q phone=%q nick=%q avatar=%q", gotSub, phone, nickname, avatar)
	}
	var issuer string
	if err := db.QueryRow(ctx, "SELECT polaris_issuer FROM users WHERE id = 7").Scan(&issuer); err != nil || issuer != f.URL {
		t.Fatalf("issuer = %q %v", issuer, err)
	}
	var stateStatus, stateReason string
	if err := db.QueryRow(ctx, "SELECT status, reason FROM polaris_migration_items WHERE old_id = 7").Scan(&stateStatus, &stateReason); err != nil || stateStatus != "bound" {
		t.Fatalf("state: %q %q %v", stateStatus, stateReason, err)
	}
	if err := db.QueryRow(ctx, "SELECT status, reason FROM polaris_migration_items WHERE old_id = 8").Scan(&stateStatus, &stateReason); err != nil || stateStatus != "isolated" || stateReason != "test_account" {
		t.Fatalf("test state: %q %q %v", stateStatus, stateReason, err)
	}

	second := decodeApply(t, runMigration(t, bin, []string{"apply"}, env), 0)
	if second.Added != 0 || second.Rebound != 0 || second.AlreadyBound != 1 || second.Isolated != 0 || second.Retryable != 0 {
		t.Fatalf("second apply: %+v", second)
	}
	calls2, _ := f.requestSnapshot()
	if len(calls2) != 1 {
		t.Fatalf("second apply called create again: %+v", calls2)
	}

	chkRes := runMigration(t, bin, []string{"check"}, env)
	if chkRes.code != 0 {
		t.Fatalf("check exit %d\nstdout: %s\nstderr: %s", chkRes.code, chkRes.stdout, chkRes.stderr)
	}
	chk := decodeCheck(t, chkRes)
	if !chk.OK || !chk.Conserved || chk.LoginGate != "open" || chk.Total != 2 || chk.Counts["bound"] != 1 || chk.Counts["test"] != 1 || chk.Counts["unmapped"] != 0 || chk.Counts["conflict"] != 0 {
		t.Fatalf("check: %+v", chk)
	}
	if len(chk.Items) != 2 {
		t.Fatalf("check items: %+v", chk.Items)
	}
	for _, res := range []cliResult{runMigration(t, bin, []string{"plan"}, env), runMigration(t, bin, []string{"apply"}, env), chkRes} {
		for _, raw := range []string{"13800000007", "13900000008", "+8613800000007", f.clientSecret, "mgmt-token"} {
			if strings.Contains(res.combined, raw) {
				t.Errorf("output leaked %q: %s", raw, res.combined)
			}
		}
	}
}

func TestMigrationCLIConflictsAreIsolatedAndCheckRefuses(t *testing.T) {
	db := migrationDB(t)
	ctx := context.Background()
	f := newFakeManagement(t)
	f.preseed("+8613800000011", "sub-other")
	f.preseed("+8613800000012", "sub-existing")
	f.preseed("+8613800000013", "sub-hidden")
	f.setOmitSub("+8613800000013")
	f.setForced("+8613800000014", 422)
	f.preseed("+8613800000016", "sub-taken")
	if _, err := db.Exec(ctx, `
		INSERT INTO users (id, phone, nickname) VALUES
			(11, '13800000011', '主体不一致'),
			(12, '13800000012', '409无核准主体'),
			(13, '13800000013', '409缺sub'),
			(14, '13800000014', '422'),
			(15, '13900000015', '测试号'),
			(16, '13800000016', '重复关联');
		INSERT INTO users (id, phone, nickname, polaris_issuer, polaris_sub) VALUES
			(17, '13800000017', '已占用主体', '`+f.URL+`', 'sub-taken');`); err != nil {
		t.Fatal(err)
	}
	approvals := writeApprovals(t,
		"11,13800000011,sub-approved",
		"12,13800000012,",
		"13,13800000013,sub-hidden",
		"14,13800000014,",
		"15,13900000015,",
		"16,13800000016,sub-taken",
		"99,13800000099,",
	)
	env := migrationEnvFor(os.Getenv("TEST_DATABASE_URL"), f, approvals, "13900000015:123456")
	bin := migrationBinary(t)
	rep := decodeApply(t, runMigration(t, bin, []string{"apply"}, env), 1)
	if rep.Isolated != 5 || rep.TestIsolated != 1 || rep.Added != 0 || rep.Rebound != 0 || rep.Retryable != 0 {
		t.Fatalf("apply counts: %+v", rep)
	}
	byItem := map[int64]string{}
	for _, it := range rep.Items {
		byItem[it.OldID] = it.Outcome + ":" + it.Reason
	}
	for id, want := range map[int64]string{
		11: "isolated:recycle_risk",
		12: "isolated:recycle_risk",
		13: "isolated:missing_sub",
		14: "isolated:unprocessable",
		15: "test_isolated:test_account",
		16: "isolated:duplicate",
	} {
		if byItem[id] != want {
			t.Errorf("id %d outcome = %q, want %q", id, byItem[id], want)
		}
	}
	if _, ok := f.subOf("+8613900000015"); ok {
		t.Error("test account was sent to Polaris")
	}
	unbound, err := db.Query(ctx, "SELECT id FROM users WHERE phone <> '13800000017' AND (polaris_sub IS NOT NULL OR polaris_issuer IS NOT NULL)")
	if err != nil {
		t.Fatal(err)
	}
	ids, _ := pgxCollectInt64(unbound)
	if len(ids) != 0 {
		t.Fatalf("conflicts were bound: %v", ids)
	}
	var sub17 string
	if err := db.QueryRow(ctx, "SELECT polaris_sub FROM users WHERE id = 17").Scan(&sub17); err != nil || sub17 != "sub-taken" {
		t.Fatalf("existing binding overwritten: %q %v", sub17, err)
	}
	chkRes := runMigration(t, bin, []string{"check"}, env)
	if chkRes.code != 1 {
		t.Fatalf("check exit %d, want 1\n%s", chkRes.code, chkRes.stdout)
	}
	chk := decodeCheck(t, chkRes)
	if chk.OK || chk.LoginGate != "closed" || !chk.Conserved || chk.Total != 7 || chk.Counts["bound"] != 1 || chk.Counts["test"] != 1 || chk.Counts["conflict"] != 5 || chk.Counts["unmapped"] != 0 {
		t.Fatalf("check: %+v", chk)
	}
	if len(chk.ApprovalIssues) == 0 {
		t.Fatal("unknown approval old id was not reported")
	}
	for _, res := range []cliResult{runMigration(t, bin, []string{"plan"}, env), chkRes} {
		for _, raw := range []string{"13800000011", "13800000012", "13800000013", "13800000014", "13900000015", "13800000016", "13800000017", "13800000099", f.clientSecret, "mgmt-token"} {
			if strings.Contains(res.combined, raw) {
				t.Errorf("output leaked %q: %s", raw, res.combined)
			}
		}
	}
}

func pgxCollectInt64(rows interface {
	Next() bool
	Scan(...any) error
	Close()
	Err() error
}) ([]int64, error) {
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func TestMigrationCLIRetryableFailuresResume(t *testing.T) {
	db := migrationDB(t)
	ctx := context.Background()
	f := newFakeManagement(t)
	f.setFailOnce("+8613800000021", 429)
	f.setDropOnce("+8613800000022")
	if _, err := db.Exec(ctx, `
		INSERT INTO users (id, phone, nickname) VALUES
			(21, '13800000021', '限流'),
			(22, '13800000022', '断连');`); err != nil {
		t.Fatal(err)
	}
	approvals := writeApprovals(t, "21,13800000021,", "22,13800000022,")
	env := migrationEnvFor(os.Getenv("TEST_DATABASE_URL"), f, approvals, "")
	bin := migrationBinary(t)
	first := decodeApply(t, runMigration(t, bin, []string{"apply"}, env), 1)
	if first.Retryable != 2 || first.Added != 0 || first.Isolated != 0 {
		t.Fatalf("first apply: %+v", first)
	}
	for _, id := range []int64{21, 22} {
		var status string
		var bound bool
		if err := db.QueryRow(ctx, "SELECT status FROM polaris_migration_items WHERE old_id = $1", id).Scan(&status); err != nil || status != "retry" {
			t.Fatalf("id %d state = %q %v", id, status, err)
		}
		if err := db.QueryRow(ctx, "SELECT polaris_sub IS NOT NULL FROM users WHERE id = $1", id).Scan(&bound); err != nil || bound {
			t.Fatalf("id %d bound=%v %v", id, bound, err)
		}
	}
	_, tokenCalls := f.requestSnapshot()
	if len(tokenCalls) != 1 {
		t.Fatalf("expected one token fetch during first run, got %d", len(tokenCalls))
	}
	second := decodeApply(t, runMigration(t, bin, []string{"apply"}, env), 0)
	if second.Added != 2 || second.Rebound != 0 || second.Retryable != 0 || second.AlreadyBound != 0 {
		t.Fatalf("second apply: %+v", second)
	}
	for _, id := range []int64{21, 22} {
		var sub string
		if err := db.QueryRow(ctx, "SELECT polaris_sub FROM users WHERE id = $1", id).Scan(&sub); err != nil || sub == "" {
			t.Fatalf("id %d not bound: %q %v", id, sub, err)
		}
	}
	chk := decodeCheck(t, runMigration(t, bin, []string{"check"}, env))
	if !chk.OK || chk.Counts["bound"] != 2 {
		t.Fatalf("check after resume: %+v", chk)
	}
}

func TestMigrationCLIRecoversRemoteCreatedWithoutLocalWrite(t *testing.T) {
	db := migrationDB(t)
	ctx := context.Background()
	f := newFakeManagement(t)
	f.preseed("+8613800000031", "sub-remote-31")
	f.preseed("+8613800000032", "sub-remote-32")
	if _, err := db.Exec(ctx, `
		INSERT INTO users (id, phone, nickname) VALUES
			(31, '13800000031', '远端已建'),
			(32, '13800000032', '已有主体');
		CREATE TABLE polaris_migration_items (
			old_id bigint PRIMARY KEY, status text NOT NULL, reason text NOT NULL DEFAULT '',
			polaris_sub text NOT NULL DEFAULT '', phone_masked text NOT NULL DEFAULT '',
			updated_at timestamptz NOT NULL DEFAULT now());
		INSERT INTO polaris_migration_items (old_id, status, polaris_sub, phone_masked)
			VALUES (31, 'remote_confirmed', 'sub-remote-31', '138****0031');`); err != nil {
		t.Fatal(err)
	}
	approvals := writeApprovals(t, "31,13800000031,", "32,13800000032,sub-remote-32")
	env := migrationEnvFor(os.Getenv("TEST_DATABASE_URL"), f, approvals, "")
	bin := migrationBinary(t)
	rep := decodeApply(t, runMigration(t, bin, []string{"apply"}, env), 0)
	if rep.Added != 2 || rep.Rebound != 0 || rep.Isolated != 0 || rep.Retryable != 0 {
		t.Fatalf("apply: %+v", rep)
	}
	calls, _ := f.requestSnapshot()
	if len(calls) != 1 {
		t.Fatalf("recovery must not re-create the remote user: %+v", calls)
	}
	if calls[0].Body["identifier"] != "+8613800000032" {
		t.Fatalf("only the unbound account should call create: %#v", calls[0].Body)
	}
	for id, sub := range map[int64]string{31: "sub-remote-31", 32: "sub-remote-32"} {
		var got string
		if err := db.QueryRow(ctx, "SELECT polaris_sub FROM users WHERE id = $1", id).Scan(&got); err != nil || got != sub {
			t.Fatalf("id %d sub=%q want %q err=%v", id, got, sub, err)
		}
		var status string
		if err := db.QueryRow(ctx, "SELECT status FROM polaris_migration_items WHERE old_id = $1", id).Scan(&status); err != nil || status != "bound" {
			t.Fatalf("id %d state=%q err=%v", id, status, err)
		}
	}
	f.mu.Lock()
	remoteUsers := len(f.users)
	f.mu.Unlock()
	if remoteUsers != 2 {
		t.Fatalf("remote duplicate created: %d users", remoteUsers)
	}
	chk := decodeCheck(t, runMigration(t, bin, []string{"check"}, env))
	if !chk.OK || chk.Counts["bound"] != 2 {
		t.Fatalf("check: %+v", chk)
	}
}

func TestMigrationCLIPlanWithoutMaterialsDoesNotInferRealAccounts(t *testing.T) {
	db := migrationDB(t)
	ctx := context.Background()
	f := newFakeManagement(t)
	if _, err := db.Exec(ctx, `INSERT INTO users (id, phone, nickname) VALUES (41, '13800000041', '待核实');`); err != nil {
		t.Fatal(err)
	}
	approvals := writeApprovals(t, "41,13800000041,")
	bin := migrationBinary(t)

	// No historical TEST_LOGINS: even an approved row stays pending, not real.
	env := migrationEnvFor(os.Getenv("TEST_DATABASE_URL"), f, approvals, "\x00absent")
	res := runMigration(t, bin, []string{"plan"}, env)
	if res.code != 0 {
		t.Fatalf("plan exit %d: %s", res.code, res.combined)
	}
	var rep planReport
	if err := json.Unmarshal([]byte(res.stdout), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Materials.TestLogins != "missing" || rep.Counts["pending"] != 1 || len(rep.Items) != 1 || rep.Items[0].Category != "pending" || rep.Items[0].Reason != "materials_missing" {
		t.Fatalf("missing test list plan: %+v", rep)
	}
	if strings.Contains(res.combined, "13800000041") {
		t.Fatalf("plan leaked phone: %s", res.combined)
	}
	// Missing approvals: still pending, not guessed from the phone.
	env["TEST_LOGINS"] = ""
	delete(env, "POLARIS_APPROVALS")
	res = runMigration(t, bin, []string{"plan"}, env)
	if res.code != 0 {
		t.Fatalf("plan without approvals exit %d: %s", res.code, res.combined)
	}
	rep = planReport{}
	if err := json.Unmarshal([]byte(res.stdout), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Materials.Approvals != "missing" || rep.Counts["pending"] != 1 {
		t.Fatalf("missing approvals plan: %+v", rep)
	}
	if res := runMigration(t, bin, []string{"apply"}, migrationEnvFor(os.Getenv("TEST_DATABASE_URL"), f, approvals, "\x00absent")); res.code != 2 {
		t.Fatalf("apply without TEST_LOGINS exit %d, want 2", res.code)
	}
	env = migrationEnvFor(os.Getenv("TEST_DATABASE_URL"), f, approvals, "")
	delete(env, "POLARIS_APPROVALS")
	if res := runMigration(t, bin, []string{"check"}, env); res.code != 2 {
		t.Fatalf("check without approvals exit %d, want 2", res.code)
	}
	calls, tokenCalls := f.requestSnapshot()
	if len(calls) != 0 || len(tokenCalls) != 0 {
		t.Fatalf("missing-material commands called Management API: %v %v", calls, tokenCalls)
	}
	var table bool
	if err := db.QueryRow(ctx, "SELECT to_regclass('polaris_migration_items') IS NOT NULL").Scan(&table); err != nil || table {
		t.Fatalf("missing-material apply created state table: %v %v", table, err)
	}
	var bound int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM users WHERE polaris_sub IS NOT NULL").Scan(&bound); err != nil || bound != 0 {
		t.Fatalf("missing-material commands bound users: %d %v", bound, err)
	}
}

func TestMigrationCLICheckRefusesUnmappedAndDuplicates(t *testing.T) {
	db := migrationDB(t)
	ctx := context.Background()
	f := newFakeManagement(t)
	if _, err := db.Exec(ctx, `
		INSERT INTO users (id, phone, nickname) VALUES
			(51, '13800000051', '未核准'),
			(52, '13800000052', '已核准未应用'),
			(54, '13800000054', '状态不一致');
		INSERT INTO users (id, phone, nickname, polaris_issuer, polaris_sub) VALUES
			(53, '13800000053', '已绑定', '`+f.URL+`', 'sub-53');
		CREATE TABLE polaris_migration_items (
			old_id bigint PRIMARY KEY, status text NOT NULL, reason text NOT NULL DEFAULT '',
			polaris_sub text NOT NULL DEFAULT '', phone_masked text NOT NULL DEFAULT '',
			updated_at timestamptz NOT NULL DEFAULT now());
		INSERT INTO polaris_migration_items (old_id, status, polaris_sub, phone_masked)
			VALUES (54, 'bound', 'sub-ghost', '138****0054');`); err != nil {
		t.Fatal(err)
	}
	approvals := writeApprovals(t,
		"51,13800000051,",
		"51,13800000051,",
		"52,13800000052,",
	)
	env := migrationEnvFor(os.Getenv("TEST_DATABASE_URL"), f, approvals, "")
	bin := migrationBinary(t)
	res := runMigration(t, bin, []string{"check"}, env)
	if res.code != 1 {
		t.Fatalf("check exit %d, want 1\n%s", res.code, res.stdout)
	}
	chk := decodeCheck(t, res)
	if chk.OK || chk.LoginGate != "closed" || !chk.Conserved || chk.Total != 4 || chk.Counts["bound"] != 1 || chk.Counts["unmapped"] != 2 || chk.Counts["conflict"] != 1 {
		t.Fatalf("check: %+v", chk)
	}
	if len(chk.ApprovalIssues) == 0 {
		t.Fatal("duplicate approval rows were not reported")
	}
	for _, raw := range []string{"13800000051", "13800000052", "13800000053", "13800000054"} {
		if strings.Contains(res.combined, raw) {
			t.Errorf("check leaked phone %q: %s", raw, res.combined)
		}
	}
}

func TestMigratedAccountPreservesDataAndIsolation(t *testing.T) {
	db := migrationDB(t)
	ctx := context.Background()
	f := newFakeManagement(t)
	dir := t.TempDir()
	tm := newTeams(pgTeams{db}, dir)
	cl := newCloud(db, dir, 1<<30)

	const (
		trackID = "11111111111111111111111111111111"
		groupID = "22222222222222222222222222222222"
		wptID   = "33333333333333333333333333333333"
		photoID = "44444444444444444444444444444444"
		avatar  = "55555555555555555555555555555555"
		oldTok  = "old-legacy-session-token-7"
	)
	avatarJPG := testJPEG(t, 64, 64)
	photoJPG := testJPEG(t, 80, 80)
	if err := os.WriteFile(tm.avatarPath(avatar), avatarJPG, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cl.photoPath(photoID), photoJPG, 0o644); err != nil {
		t.Fatal(err)
	}
	oldHash := sha256.Sum256([]byte(oldTok))
	if _, err := db.Exec(ctx, `
		INSERT INTO users (id, phone, created_at, nickname, avatar) VALUES
			(7, '13800000007', now() - interval '30 days', '老王', '`+avatar+`'),
			(8, '13800000008', now() - interval '20 days', '队友', NULL);
		SELECT setval('users_id_seq', 50, true);
		INSERT INTO sync_tracks (user_id, id, started_at, ended_at, planned, points, name, datum, deleted, source)
			VALUES (7, '`+trackID+`', 1000, 2000, false,
				'[{"t":1000,"lat":34,"lon":108,"s":0},{"t":2000,"lat":34.001,"lon":108,"s":1}]',
				'太白山', 'WGS84', false, '导入');
		INSERT INTO sync_groups (user_id, id, name) VALUES (7, '`+groupID+`', '水源');
		INSERT INTO sync_waypoints (user_id, id, track, grp, time, lat, lon, ele, name, description, photo)
			VALUES (7, '`+wptID+`', '', '`+groupID+`', 1500, 34, 108, 1200, '垭口', '有水', '`+photoID+`');
		INSERT INTO sync_photos (id, user_id, bytes) VALUES ('`+photoID+`', 7, `+fmt.Sprint(len(photoJPG))+`);
		INSERT INTO public_tracks (user_id, id, geom)
			VALUES (7, '`+trackID+`', ST_GeomFromText('MULTILINESTRING((108 34, 108 34.001))', 4326));
		INSERT INTO teams (id, code, initiator, created_at) VALUES (1, '4321', 7, now() - interval '1 hour');
		INSERT INTO team_members (team_id, user_id, sharing) VALUES (1, 7, true), (1, 8, true);
		INSERT INTO team_positions (team_id, user_id, time, lat, lon, battery) VALUES (1, 7, 1000, 34, 108, 88);
		SELECT setval('teams_id_seq', 10, true);`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "INSERT INTO sessions (token_hash, user_id) VALUES ($1, 7)", oldHash[:]); err != nil {
		t.Fatal(err)
	}
	// Capture pre-import business values; the HTTP checks below must see the same account and data.
	var beforeNick string
	var beforeAvatar *string
	if err := db.QueryRow(ctx, "SELECT nickname, avatar FROM users WHERE id = 7").Scan(&beforeNick, &beforeAvatar); err != nil || beforeNick != "老王" || beforeAvatar == nil || *beforeAvatar != avatar {
		t.Fatalf("fixture: %q %v %v", beforeNick, beforeAvatar, err)
	}

	approvals := writeApprovals(t, "7,13800000007,", "8,13800000008,")
	env := migrationEnvFor(os.Getenv("TEST_DATABASE_URL"), f, approvals, "")
	bin := migrationBinary(t)
	plan := decodePlan(t, runMigration(t, bin, []string{"plan"}, env))
	if plan.Counts["pending"] != 2 || plan.Total != 2 {
		t.Fatalf("plan: %+v", plan)
	}
	first := decodeApply(t, runMigration(t, bin, []string{"apply"}, env), 0)
	if first.Added != 2 || first.Rebound != 0 || first.Isolated != 0 {
		t.Fatalf("apply: %+v", first)
	}
	second := decodeApply(t, runMigration(t, bin, []string{"apply"}, env), 0)
	if second.Added != 0 || second.Rebound != 0 || second.AlreadyBound != 2 {
		t.Fatalf("second apply: %+v", second)
	}
	chkRes := runMigration(t, bin, []string{"check"}, env)
	if chkRes.code != 0 {
		t.Fatalf("check exit %d: %s", chkRes.code, chkRes.stdout)
	}
	chk := decodeCheck(t, chkRes)
	if !chk.OK || chk.Counts["bound"] != 2 || !chk.Conserved {
		t.Fatalf("check: %+v", chk)
	}
	for _, res := range []cliResult{runMigration(t, bin, []string{"plan"}, env), chkRes} {
		for _, raw := range []string{"13800000007", "13800000008", f.clientSecret, oldTok} {
			if strings.Contains(res.combined, raw) {
				t.Errorf("output leaked %q: %s", raw, res.combined)
			}
		}
	}

	sub7, ok := f.subOf("+8613800000007")
	if !ok {
		t.Fatal("no subject for user 7")
	}
	sub8, ok := f.subOf("+8613800000008")
	if !ok {
		t.Fatal("no subject for user 8")
	}
	auth, err := newPolarisAuth(f.URL, testAudience, testClientID)
	if err != nil {
		t.Fatal(err)
	}
	h := withMiddleware(routes(1, okDB, nil, nil, nil, nil, newAccounts(auth, pgUsers{db}), tm, cl), 1)

	tok7 := f.accessToken(t, sub7)
	w := do(h, "POST", "/v1/me", tok7, "")
	var m api.Me
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &m) != nil {
		t.Fatalf("POST /v1/me: %d %s", w.Code, w.Body)
	}
	if m.Id != 7 || m.Nickname != beforeNick || m.Avatar == nil || beforeAvatar == nil || *m.Avatar != *beforeAvatar {
		t.Fatalf("Me after migration: %+v, before nick=%q avatar=%v", m, beforeNick, beforeAvatar)
	}
	if w := do(h, "GET", "/v1/me", tok7, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"id":7`) {
		t.Fatalf("GET /v1/me: %d %s", w.Code, w.Body)
	}
	// Original tracks, groups, waypoints, photos and public status are visible.
	w = do(h, "GET", "/v1/sync?after=0", tok7, "")
	var sync api.Sync
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &sync) != nil {
		t.Fatalf("GET /v1/sync: %d %s", w.Code, w.Body)
	}
	if len(sync.Tracks) != 1 || sync.Tracks[0].Id != trackID || sync.Tracks[0].Name != "太白山" || len(sync.Tracks[0].Points) != 2 || !sync.Tracks[0].Public {
		t.Fatalf("tracks: %+v", sync.Tracks)
	}
	if len(sync.Groups) != 1 || sync.Groups[0].Id != groupID || sync.Groups[0].Name != "水源" {
		t.Fatalf("groups: %+v", sync.Groups)
	}
	if len(sync.Waypoints) != 1 || sync.Waypoints[0].Id != wptID || sync.Waypoints[0].Name != "垭口" ||
		sync.Waypoints[0].Group != groupID || sync.Waypoints[0].Photo != photoID || sync.Waypoints[0].Lat != 34 {
		t.Fatalf("waypoints: %+v", sync.Waypoints)
	}
	if w := do(h, "GET", "/v1/sync/photos/"+photoID, tok7, ""); w.Code != 200 || string(w.Body.Bytes()) != string(photoJPG) {
		t.Fatalf("photo: %d len=%d", w.Code, w.Body.Len())
	}
	if w := do(h, "GET", "/v1/avatars/"+avatar, tok7, ""); w.Code != 200 || string(w.Body.Bytes()) != string(avatarJPG) {
		t.Fatalf("avatar: %d", w.Code)
	}
	// Team membership and the member's live data survived.
	w = do(h, "GET", "/v1/teams/1", tok7, "")
	var team api.Team
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &team) != nil {
		t.Fatalf("GET /v1/teams/1: %d %s", w.Code, w.Body)
	}
	if team.Id != 1 || team.Code != "4321" || team.Initiator != 7 || len(team.Members) != 2 {
		t.Fatalf("team: %+v", team)
	}
	var member7, member8 *api.Member
	for i := range team.Members {
		if team.Members[i].Id == 7 {
			member7 = &team.Members[i]
		}
		if team.Members[i].Id == 8 {
			member8 = &team.Members[i]
		}
	}
	if member7 == nil || member7.Name != "老王" || member7.Avatar == nil || *member7.Avatar != avatar || len(member7.Positions) != 1 || *member7.Positions[0].Battery != 88 {
		t.Fatalf("member 7: %+v", member7)
	}
	if member8 == nil || member8.Name != "队友" {
		t.Fatalf("member 8: %+v", member8)
	}

	// Another Polaris subject only sees its own new empty account and cannot read the legacy data.
	strangerTok := f.accessToken(t, "stranger-subject")
	w = do(h, "POST", "/v1/me", strangerTok, "")
	var sm api.Me
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &sm) != nil || sm.Id == 7 || sm.Nickname == "老王" {
		t.Fatalf("stranger Me: %d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/v1/sync?after=0", strangerTok, ""); w.Code != 200 {
		t.Fatalf("stranger sync: %d %s", w.Code, w.Body)
	} else {
		var ss api.Sync
		if json.Unmarshal(w.Body.Bytes(), &ss) != nil || len(ss.Tracks) != 0 || len(ss.Waypoints) != 0 || len(ss.Groups) != 0 {
			t.Fatalf("stranger saw data: %s", w.Body)
		}
	}
	if w := do(h, "GET", "/v1/sync/photos/"+photoID, strangerTok, ""); w.Code != 404 {
		t.Fatalf("stranger photo: %d", w.Code)
	}
	if w := do(h, "GET", "/v1/teams/1", strangerTok, ""); w.Code != 404 {
		t.Fatalf("stranger team: %d", w.Code)
	}
	// The tool never replayed the old session token (and 02's API refuses it); sessions were not touched.
	for _, tok := range []string{oldTok, "Bearer " + oldTok} {
		if w := do(h, "GET", "/v1/me", tok, ""); w.Code != 401 {
			t.Fatalf("old token accepted: %d %s", w.Code, w.Body)
		}
	}
	var sessions int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM sessions WHERE user_id = 7").Scan(&sessions); err != nil || sessions != 1 {
		t.Fatalf("migration removed legacy sessions: %d %v", sessions, err)
	}
	// Only the migration tool used the M2M credentials: the online API made no token or create calls.
	calls, tokenCalls := f.requestSnapshot()
	if len(calls) != 2 || len(tokenCalls) != 1 {
		t.Fatalf("unexpected Management API use: users=%d tokens=%d", len(calls), len(tokenCalls))
	}
	for _, c := range calls {
		if len(c.Body) != 1 {
			t.Fatalf("management create body had extra fields: %#v", c.Body)
		}
		if strings.Contains(fmt.Sprint(c), oldTok) {
			t.Fatal("migration replayed the old session token")
		}
	}
	if got, _ := f.subOf("+8613800000008"); got != sub8 || sub8 == "" {
		t.Fatalf("user 8 binding: %q", got)
	}
}

func TestMigrationCLICheckRefusesDuplicateBindings(t *testing.T) {
	db := migrationDB(t)
	ctx := context.Background()
	f := newFakeManagement(t)
	if _, err := db.Exec(ctx, `
		ALTER TABLE users DROP CONSTRAINT users_polaris_identity_key;
		INSERT INTO users (id, phone, nickname, polaris_issuer, polaris_sub) VALUES
			(61, '13800000061', '重复一', '`+f.URL+`', 'sub-dup'),
			(62, '13800000062', '重复二', '`+f.URL+`', 'sub-dup');`); err != nil {
		t.Fatal(err)
	}
	approvals := writeApprovals(t)
	env := migrationEnvFor(os.Getenv("TEST_DATABASE_URL"), f, approvals, "")
	bin := migrationBinary(t)
	res := runMigration(t, bin, []string{"check"}, env)
	if res.code != 1 {
		t.Fatalf("check exit %d, want 1\n%s", res.code, res.stdout)
	}
	chk := decodeCheck(t, res)
	if chk.OK || chk.Counts["conflict"] != 2 || chk.Counts["bound"] != 0 || !chk.Conserved {
		t.Fatalf("check: %+v", chk)
	}
	for _, it := range chk.Items {
		if it.Category != "conflict" || it.Reason != "duplicate" {
			t.Errorf("item %d = %+v, want duplicate conflict", it.OldID, it)
		}
	}
}

func TestMigrationCLIApplyVerifiesIDPhoneAndExistingBinding(t *testing.T) {
	db := migrationDB(t)
	ctx := context.Background()
	f := newFakeManagement(t)
	if _, err := db.Exec(ctx, `
		INSERT INTO users (id, phone, nickname) VALUES
			(71, '13800000071', '号码已变'),
			(73, '13800000073', '正常');
		INSERT INTO users (id, phone, nickname, polaris_issuer, polaris_sub) VALUES
			(72, '13800000072', '已有绑定', '`+f.URL+`', 'sub-old');`); err != nil {
		t.Fatal(err)
	}
	approvals := writeApprovals(t,
		"71,13800000079,",
		"72,13800000072,sub-new",
		"73,13800000073,",
	)
	env := migrationEnvFor(os.Getenv("TEST_DATABASE_URL"), f, approvals, "")
	bin := migrationBinary(t)
	rep := decodeApply(t, runMigration(t, bin, []string{"apply"}, env), 1)
	if rep.Isolated != 2 || rep.Added != 1 || rep.Rebound != 0 {
		t.Fatalf("apply: %+v", rep)
	}
	byItem := map[int64]string{}
	for _, it := range rep.Items {
		byItem[it.OldID] = it.Outcome + ":" + it.Reason
	}
	if byItem[71] != "isolated:recycle_risk" || byItem[72] != "isolated:recycle_risk" || byItem[73] != "added:" {
		t.Fatalf("items: %v", byItem)
	}
	calls, _ := f.requestSnapshot()
	if len(calls) != 1 || calls[0].Body["identifier"] != "+8613800000073" {
		t.Fatalf("only approved unchanged row should call Polaris: %+v", calls)
	}
	var sub72, phone71 string
	if err := db.QueryRow(ctx, "SELECT polaris_sub FROM users WHERE id = 72").Scan(&sub72); err != nil || sub72 != "sub-old" {
		t.Fatalf("existing binding overwritten: %q %v", sub72, err)
	}
	var bound71 bool
	if err := db.QueryRow(ctx, "SELECT polaris_sub IS NOT NULL FROM users WHERE id = 71").Scan(&bound71); err != nil || bound71 {
		t.Fatalf("changed phone bound: %v %v", bound71, err)
	}
	if err := db.QueryRow(ctx, "SELECT phone FROM users WHERE id = 71").Scan(&phone71); err != nil || phone71 != "13800000071" {
		t.Fatalf("original phone not preserved: %q %v", phone71, err)
	}
}

type finalizeReportTest struct {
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

func TestMigrationCLIFinalizeRequiresBackupAndCleanCheck(t *testing.T) {
	db := migrationDB(t)
	ctx := context.Background()
	f := newFakeManagement(t)
	if _, err := db.Exec(ctx, `
		INSERT INTO users (id, phone, nickname) VALUES (81, '13800000081', '未核准');
		INSERT INTO sessions (token_hash, user_id) VALUES (decode('01','hex'), 81);`); err != nil {
		t.Fatal(err)
	}
	approvals := writeApprovals(t)
	env := migrationEnvFor(os.Getenv("TEST_DATABASE_URL"), f, approvals, "")
	bin := migrationBinary(t)

	// Missing backup confirmation is a configuration error and changes nothing.
	if res := runMigration(t, bin, []string{"finalize"}, env); res.code != 2 {
		t.Fatalf("finalize without backup exit %d, want 2\n%s", res.code, res.combined)
	}
	backup := filepath.Join(t.TempDir(), "backup.dump")
	if err := os.WriteFile(backup, []byte("pg_dump-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	env["POLARIS_BACKUP_FILE"] = backup
	// Check is closed (unapproved account); finalize must refuse and keep legacy data.
	res := runMigration(t, bin, []string{"finalize"}, env)
	if res.code != 1 {
		t.Fatalf("finalize with closed check exit %d, want 1\n%s", res.code, res.combined)
	}
	var rep finalizeReportTest
	if err := json.Unmarshal([]byte(res.stdout), &rep); err != nil {
		t.Fatalf("finalize output: %v\n%s", err, res.stdout)
	}
	if rep.Command != "finalize" || !rep.BackupConfirmed || rep.CheckOK || rep.LoginGate != "closed" {
		t.Fatalf("finalize refusal: %+v", rep)
	}
	var phone string
	if err := db.QueryRow(ctx, "SELECT phone FROM users WHERE id = 81").Scan(&phone); err != nil || phone != "13800000081" {
		t.Fatalf("refused finalize changed phone: %q %v", phone, err)
	}
	var sessions int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM sessions").Scan(&sessions); err != nil || sessions != 1 {
		t.Fatalf("refused finalize changed sessions: %d %v", sessions, err)
	}
	var archive bool
	if err := db.QueryRow(ctx, "SELECT to_regclass('polaris_legacy_phones') IS NOT NULL").Scan(&archive); err != nil || archive {
		t.Fatalf("refused finalize created archive: %v %v", archive, err)
	}
}

func TestMigrationCLIFinalizeCleansUpAfterBackup(t *testing.T) {
	db := migrationDB(t)
	ctx := context.Background()
	f := newFakeManagement(t)
	if _, err := db.Exec(ctx, `
		INSERT INTO users (id, phone, nickname, avatar) VALUES
			(7, '13800000007', '老王', 'avatar-7'),
			(8, '13900000008', '测试号', 'avatar-8');
		INSERT INTO sessions (token_hash, user_id) VALUES (decode('01','hex'), 7), (decode('02','hex'), 8);`); err != nil {
		t.Fatal(err)
	}
	approvals := writeApprovals(t, "7,13800000007,")
	env := migrationEnvFor(os.Getenv("TEST_DATABASE_URL"), f, approvals, "13900000008:123456")
	bin := migrationBinary(t)
	if res := runMigration(t, bin, []string{"apply"}, env); res.code != 0 {
		t.Fatalf("apply exit %d: %s", res.code, res.combined)
	}
	if res := runMigration(t, bin, []string{"check"}, env); res.code != 0 {
		t.Fatalf("check exit %d: %s", res.code, res.combined)
	}
	backup := filepath.Join(t.TempDir(), "stars-backup.dump")
	if err := os.WriteFile(backup, []byte("pg_dump-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	env["POLARIS_BACKUP_FILE"] = backup
	res := runMigration(t, bin, []string{"finalize"}, env)
	if res.code != 0 {
		t.Fatalf("finalize exit %d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
	}
	var rep finalizeReportTest
	if err := json.Unmarshal([]byte(res.stdout), &rep); err != nil {
		t.Fatalf("finalize output: %v\n%s", err, res.stdout)
	}
	if !rep.BackupConfirmed || !rep.CheckOK || rep.LoginGate != "open" || rep.ArchivedPhones != 2 ||
		rep.RevokedSessions != 2 || !rep.DroppedSessionsTable || !rep.ConstraintAdded || rep.RemainingUnbound != 1 {
		t.Fatalf("finalize report: %+v", rep)
	}
	for _, raw := range []string{"13800000007", "13900000008"} {
		if strings.Contains(res.combined, raw) {
			t.Errorf("finalize output leaked phone %q: %s", raw, res.combined)
		}
	}
	var sessionsExists bool
	if err := db.QueryRow(ctx, "SELECT to_regclass('sessions') IS NOT NULL").Scan(&sessionsExists); err != nil || sessionsExists {
		t.Fatalf("sessions table remains: %v %v", sessionsExists, err)
	}
	var phone7, phone8 *string
	if err := db.QueryRow(ctx, "SELECT phone FROM users WHERE id = 7").Scan(&phone7); err != nil || phone7 != nil {
		t.Fatalf("user 7 phone not removed: %v %v", phone7, err)
	}
	if err := db.QueryRow(ctx, "SELECT phone FROM users WHERE id = 8").Scan(&phone8); err != nil || phone8 != nil {
		t.Fatalf("user 8 phone not removed: %v %v", phone8, err)
	}
	var archived7, archived8 string
	if err := db.QueryRow(ctx, "SELECT phone FROM polaris_legacy_phones WHERE old_id = 7").Scan(&archived7); err != nil || archived7 != "13800000007" {
		t.Fatalf("archived phone 7: %q %v", archived7, err)
	}
	if err := db.QueryRow(ctx, "SELECT phone FROM polaris_legacy_phones WHERE old_id = 8").Scan(&archived8); err != nil || archived8 != "13900000008" {
		t.Fatalf("archived phone 8: %q %v", archived8, err)
	}
	// Bound account, profile and isolated test account remain recoverable.
	var sub string
	var nick7, nick8, reason string
	var avatar *string
	if err := db.QueryRow(ctx, "SELECT polaris_sub FROM users WHERE id = 7").Scan(&sub); err != nil || sub == "" {
		t.Fatalf("bound account lost: %q %v", sub, err)
	}
	if err := db.QueryRow(ctx, "SELECT nickname, avatar FROM users WHERE id = 7").Scan(&nick7, &avatar); err != nil || nick7 != "老王" || avatar == nil || *avatar != "avatar-7" {
		t.Fatalf("bound account profile changed: %q %v %v", nick7, avatar, err)
	}
	if err := db.QueryRow(ctx, "SELECT nickname FROM users WHERE id = 8").Scan(&nick8); err != nil || nick8 != "测试号" {
		t.Fatalf("isolated test account lost: %q %v", nick8, err)
	}
	if err := db.QueryRow(ctx, "SELECT status, reason FROM polaris_migration_items WHERE old_id = 8").Scan(&nick8, &reason); err != nil || nick8 != "isolated" || reason != "test_account" {
		t.Fatalf("isolated record lost: %q %q %v", nick8, reason, err)
	}
	// The tightened trigger rejects new identity-less rows while keeping existing isolated rows.
	if _, err := db.Exec(ctx, "INSERT INTO users (nickname) VALUES ('无身份')"); err == nil {
		t.Fatal("new account without Polaris identity accepted after finalize")
	}
	// Server startup schema remains safe after finalize: archive and trigger survive, no sessions recreated.
	if _, err := db.Exec(ctx, usersSchema); err != nil {
		t.Fatalf("usersSchema after finalize: %v", err)
	}
	var trigger bool
	if err := db.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = 'users_polaris_identity_required' AND tgrelid = 'users'::regclass AND NOT tgisinternal)").Scan(&trigger); err != nil || !trigger {
		t.Fatalf("identity trigger lost: %v %v", trigger, err)
	}
	if err := db.QueryRow(ctx, "SELECT to_regclass('sessions') IS NOT NULL").Scan(&sessionsExists); err != nil || sessionsExists {
		t.Fatalf("startup recreated sessions: %v %v", sessionsExists, err)
	}
	// Check still passes after finalize by reading the archived phones; a second finalize is a no-op.
	chkRes := runMigration(t, bin, []string{"check"}, env)
	if chkRes.code != 0 {
		t.Fatalf("check after finalize exit %d: %s", chkRes.code, chkRes.combined)
	}
	again := runMigration(t, bin, []string{"finalize"}, env)
	if again.code != 0 {
		t.Fatalf("second finalize exit %d: %s", again.code, again.combined)
	}
	rep = finalizeReportTest{}
	if err := json.Unmarshal([]byte(again.stdout), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.ArchivedPhones != 0 || rep.RevokedSessions != 0 || rep.DroppedSessionsTable || rep.ConstraintAdded {
		t.Fatalf("second finalize not a no-op: %+v", rep)
	}
}

// After finalize, isolated unbound rows stay recoverable and updatable: restoring an archived phone
// (the documented recovery) and updating other columns (e.g. fillNicknames) both work, while new rows
// without a Polaris identity are still rejected.
func TestMigrationCLIFinalizeAllowsIsolatedRowRecoveryAndUpdates(t *testing.T) {
	db := migrationDB(t)
	ctx := context.Background()
	f := newFakeManagement(t)
	if _, err := db.Exec(ctx, `
		INSERT INTO users (id, phone, nickname) VALUES
			(9, '13800000009', '老李'),
			(10, '13900000010', NULL);`); err != nil {
		t.Fatal(err)
	}
	approvals := writeApprovals(t, "9,13800000009,")
	env := migrationEnvFor(os.Getenv("TEST_DATABASE_URL"), f, approvals, "13900000010:123456")
	bin := migrationBinary(t)
	if res := runMigration(t, bin, []string{"apply"}, env); res.code != 0 {
		t.Fatalf("apply exit %d: %s", res.code, res.combined)
	}
	if res := runMigration(t, bin, []string{"check"}, env); res.code != 0 {
		t.Fatalf("check exit %d: %s", res.code, res.combined)
	}
	backup := filepath.Join(t.TempDir(), "stars-backup.dump")
	if err := os.WriteFile(backup, []byte("pg_dump-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	env["POLARIS_BACKUP_FILE"] = backup
	if res := runMigration(t, bin, []string{"finalize"}, env); res.code != 0 {
		t.Fatalf("finalize exit %d: %s", res.code, res.combined)
	}
	// Updating a non-identity column of the isolated unbound row must not hit the identity rule.
	if _, err := db.Exec(ctx, "UPDATE users SET nickname = '默认名' WHERE id = 10 AND nickname IS NULL"); err != nil {
		t.Fatalf("update isolated row: %v", err)
	}
	var nick string
	if err := db.QueryRow(ctx, "SELECT nickname FROM users WHERE id = 10").Scan(&nick); err != nil || nick != "默认名" {
		t.Fatalf("isolated nickname: %q %v", nick, err)
	}
	// The documented archived-phone restore must succeed for bound and isolated rows alike.
	if _, err := db.Exec(ctx, `UPDATE users u SET phone = l.phone FROM polaris_legacy_phones l WHERE u.id = l.old_id AND u.phone IS NULL`); err != nil {
		t.Fatalf("restore archived phones: %v", err)
	}
	for id, want := range map[int64]string{9: "13800000009", 10: "13900000010"} {
		var phone string
		if err := db.QueryRow(ctx, "SELECT phone FROM users WHERE id = $1", id).Scan(&phone); err != nil || phone != want {
			t.Fatalf("restored phone %d: %q %v", id, phone, err)
		}
	}
	// New rows still require a complete Polaris identity.
	if _, err := db.Exec(ctx, "INSERT INTO users (nickname) VALUES ('无身份')"); err == nil {
		t.Fatal("new account without Polaris identity accepted after finalize")
	}
}
