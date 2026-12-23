package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5/pgxpool"

	"trail-echo/server/api"
)

// testWebhookSecret is a Standard Webhooks key ("whsec_" + base64 of 32 bytes).
const testWebhookSecret = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"

// polarisDeleteServer is the real HTTP server with PostGIS, teams and media directories,
// with a dedicated fake issuer and the test webhook secret configured.
func polarisDeleteServer(t *testing.T, op *fakePolaris) (http.Handler, *pgxpool.Pool, *cloud, *teams) {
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
	if _, err := db.Exec(ctx, "DROP TABLE IF EXISTS polaris_webhook_events, pending_media_deletions, polaris_approved_sids, polaris_deletions, public_tracks, sync_photos, sync_waypoints, sync_groups, sync_tracks, team_tracks, team_messages, team_images, team_positions, team_members, teams, sessions, users CASCADE; DROP SEQUENCE IF EXISTS sync_rev;"+usersSchema+teamsSchema+syncSchema+publicTracksSchema); err != nil {
		t.Fatal(err)
	}
	auth, err := newPolarisAuth(op.URL, testAudience, testClientID)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("POLARIS_WEBHOOK_SECRET", testWebhookSecret)
	dir := t.TempDir()
	tm := newTeams(pgTeams{db}, dir)
	cl := newCloud(db, dir, 1<<30)
	h := withMiddleware(routes(1, okDB, nil, nil, nil, nil, newAccounts(auth, pgUsers{db}), tm, cl), 1)
	return h, db, cl, tm
}

// idToken signs a Polaris ID token (typ JWT, aud = the native client id) for the login-proof tests.
func (op *fakePolaris) idToken(t *testing.T, set map[string]any) string {
	t.Helper()
	now := time.Now().Unix()
	c := map[string]any{
		"iss": op.URL, "aud": testClientID, "sub": "user-1", "sid": "sid-1",
		"iat": now, "exp": now + 600, "auth_time": now,
	}
	typ := "JWT"
	for k, v := range set {
		if k == "typ" {
			typ = v.(string)
			continue
		}
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	return op.sign(t, typ, c, nil)
}

func sendWithHeaders(h http.Handler, method, path, token, body string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestPolarisReopenRequiresFreshLoginAfterDelete(t *testing.T) {
	op := newFakePolaris(t)
	h, db, _, _ := polarisDeleteServer(t, op)
	ctx := context.Background()
	oldTok := op.accessToken(t, map[string]any{"sub": "subject-reopen", "sid": "sid-old"})
	oldTok2 := op.accessToken(t, map[string]any{"sub": "subject-reopen", "sid": "sid-old-2"})

	w := do(h, "POST", "/v1/me", oldTok, "")
	if w.Code != 200 {
		t.Fatalf("initial provision: %d %s", w.Code, w.Body)
	}
	var before struct {
		Id int64 `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &before); err != nil {
		t.Fatal(err)
	}
	if w := do(h, "POST", "/v1/me", oldTok2, ""); w.Code != 200 {
		t.Fatalf("second device provision: %d %s", w.Code, w.Body)
	}
	push(t, h, oldTok, `{"tracks":[`+newTrack+`],"waypoints":[]}`)

	if w := do(h, "DELETE", "/v1/me", oldTok, ""); w.Code != 204 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	// Old authorizations are refused explicitly, not merely as unknown tokens.
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/v1/me", ""},
		{"GET", "/v1/sync", ""},
		{"POST", "/v1/sync", `{"tracks":[` + newTrack + `],"waypoints":[]}`},
		{"DELETE", "/v1/me", ""},
	} {
		w := do(h, c.method, c.path, oldTok, c.body)
		if w.Code != 401 || !strings.Contains(w.Body.String(), `"account_deleted"`) {
			t.Fatalf("old token %s %s: %d %s", c.method, c.path, w.Code, w.Body)
		}
	}

	// A token refreshed from the pre-delete session (same sid, fresh iat) with an ID token
	// whose auth_time predates the deletion cannot reopen the account.
	deletedAt := time.Now().Add(-2 * time.Second).Unix()
	staleTok := op.accessToken(t, map[string]any{"sub": "subject-reopen", "sid": "sid-old", "iat": time.Now().Unix()})
	staleID := op.idToken(t, map[string]any{"sub": "subject-reopen", "sid": "sid-old", "auth_time": deletedAt})
	w = sendWithHeaders(h, "POST", "/v1/me", staleTok, "", "X-Polaris-Id-Token", staleID)
	if w.Code != 401 || !strings.Contains(w.Body.String(), `"reauth_required"`) {
		t.Fatalf("stale reopen: %d %s", w.Code, w.Body)
	}
	var count int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&count); err != nil || count != 0 {
		t.Fatalf("users after stale reopen: %d %v", count, err)
	}

	// Only a fresh login after the deletion opens a new empty account.
	freshTok := op.accessToken(t, map[string]any{"sub": "subject-reopen", "sid": "sid-fresh"})
	freshID := op.idToken(t, map[string]any{"sub": "subject-reopen", "sid": "sid-fresh", "auth_time": time.Now().Unix() + 1})
	w = sendWithHeaders(h, "POST", "/v1/me", freshTok, "", "X-Polaris-Id-Token", freshID)
	if w.Code != 200 {
		t.Fatalf("fresh reopen: %d %s", w.Code, w.Body)
	}
	var after struct {
		Id int64 `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &after); err != nil {
		t.Fatal(err)
	}
	if after.Id == 0 || after.Id == before.Id {
		t.Fatalf("reopened id %d (old %d)", after.Id, before.Id)
	}
	if s := pull(t, h, freshTok, 0); len(s.Tracks)+len(s.Waypoints) != 0 {
		t.Fatalf("reopened account not empty: %+v", s)
	}
	// After the new account exists, the old generation's sessions (another device included) still cannot read, write or reopen.
	for _, tok := range []string{oldTok, oldTok2, staleTok} {
		if w := do(h, "GET", "/v1/me", tok, ""); w.Code != 401 || !strings.Contains(w.Body.String(), `"account_deleted"`) {
			t.Fatalf("old generation read after reopen: %d %s", w.Code, w.Body)
		}
	}
	w = sendWithHeaders(h, "POST", "/v1/me", staleTok, "", "X-Polaris-Id-Token", staleID)
	if w.Code != 401 || !strings.Contains(w.Body.String(), `"reauth_required"`) {
		t.Fatalf("old generation reopen after reopen: %d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/v1/me", freshTok, ""); w.Code != 200 {
		t.Fatalf("fresh session after reopen: %d %s", w.Code, w.Body)
	}
}

// A deleted subject's fresh access token still needs a sound Polaris ID token: right type, issuer,
// client audience, validity, matching sub/sid and a fresh auth_time. The ID token is never a Bearer.
func TestPolarisReopenRejectsUnsoundProof(t *testing.T) {
	op := newFakePolaris(t)
	h, db, _, _ := polarisDeleteServer(t, op)
	ctx := context.Background()
	oldTok := op.accessToken(t, map[string]any{"sub": "subject-proof", "sid": "sid-old"})
	if w := do(h, "POST", "/v1/me", oldTok, ""); w.Code != 200 {
		t.Fatalf("provision: %d %s", w.Code, w.Body)
	}
	if w := do(h, "DELETE", "/v1/me", oldTok, ""); w.Code != 204 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	freshTok := op.accessToken(t, map[string]any{"sub": "subject-proof", "sid": "sid-fresh"})
	now := time.Now().Unix()
	before := now - 60
	badKey := newRSAKey(t, "untrusted-id")
	base := func() map[string]any {
		return map[string]any{"iss": op.URL, "aud": testClientID, "sub": "subject-proof", "sid": "sid-fresh",
			"iat": now, "exp": now + 600, "auth_time": now + 1}
	}
	cases := map[string]string{
		"missing proof": "",
	}
	withTyp := func(typ string, set map[string]any) string {
		c := base()
		for k, v := range set {
			if k == "typ" {
				continue
			}
			if v == nil {
				delete(c, k)
			} else {
				c[k] = v
			}
		}
		return op.sign(t, typ, c, nil)
	}
	with := func(set map[string]any) string { return withTyp("JWT", set) }
	cases["wrong typ"] = withTyp("at+jwt", map[string]any{"auth_time": now + 1})
	cases["wrong issuer"] = with(map[string]any{"iss": "https://other-pool.example", "auth_time": now + 1})
	cases["wrong audience"] = with(map[string]any{"aud": testAudience, "auth_time": now + 1})
	cases["other client audience"] = with(map[string]any{"aud": "another-native-app", "auth_time": now + 1})
	cases["expired"] = with(map[string]any{"exp": now - 60, "iat": now - 120, "auth_time": now + 1})
	cases["missing auth_time"] = with(map[string]any{"auth_time": nil})
	cases["zero auth_time"] = with(map[string]any{"auth_time": 0})
	cases["fractional auth_time"] = op.sign(t, "JWT", func() map[string]any {
		c := base()
		c["auth_time"] = float64(now+1) + 0.5
		return c
	}(), nil)
	cases["sub mismatch"] = with(map[string]any{"sub": "someone-else", "auth_time": now + 1})
	cases["sid mismatch"] = with(map[string]any{"sid": "sid-other", "auth_time": now + 1})
	cases["missing sid"] = with(map[string]any{"sid": nil, "auth_time": now + 1})
	cases["missing iat"] = with(map[string]any{"iat": nil, "auth_time": now + 1})
	cases["future auth_time"] = with(map[string]any{"auth_time": now + 3600})
	cases["untrusted signature"] = op.sign(t, "JWT", base(), &badKey)
	for name, idTok := range cases {
		t.Run(name, func(t *testing.T) {
			hdr := []string(nil)
			if idTok != "" {
				hdr = []string{"X-Polaris-Id-Token", idTok}
			}
			w := sendWithHeaders(h, "POST", "/v1/me", freshTok, "", hdr...)
			if w.Code != 401 || !strings.Contains(w.Body.String(), `"reauth_required"`) {
				t.Fatalf("got %d %s", w.Code, w.Body)
			}
		})
	}
	var users int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&users); err != nil || users != 0 {
		t.Fatalf("unsound proof created users: %d %v", users, err)
	}
	// A pre-deletion auth_time is refused too, even with a fresh iat.
	old := with(map[string]any{"auth_time": before})
	w := sendWithHeaders(h, "POST", "/v1/me", freshTok, "", "X-Polaris-Id-Token", old)
	if w.Code != 401 || !strings.Contains(w.Body.String(), `"reauth_required"`) {
		t.Fatalf("old auth_time: %d %s", w.Code, w.Body)
	}
	// The ID token is not accepted as a Bearer credential.
	good := with(map[string]any{"auth_time": now + 1})
	if w := sendWithHeaders(h, "POST", "/v1/me", good, "", "X-Polaris-Id-Token", good); w.Code != 401 {
		t.Fatalf("ID token as Bearer: %d %s", w.Code, w.Body)
	}
	w = sendWithHeaders(h, "POST", "/v1/me", freshTok, "", "X-Polaris-Id-Token", good)
	if w.Code != 200 {
		t.Fatalf("valid proof: %d %s", w.Code, w.Body)
	}
}

// signStandardWebhook signs id.timestamp.body with a Standard Webhooks whsec_ key.
func signStandardWebhook(t *testing.T, secret, id string, ts int64, body []byte) string {
	t.Helper()
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%s.%d.%s", id, ts, body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func webhookPost(h http.Handler, eventID string, ts time.Time, body, secret string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/v1/webhooks/polaris", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if eventID != "" {
		r.Header.Set("webhook-id", eventID)
	}
	if !ts.IsZero() {
		r.Header.Set("webhook-timestamp", fmt.Sprint(ts.Unix()))
	}
	if secret != "" {
		r.Header.Set("webhook-signature", signStandardWebhook(&testing.T{}, secret, eventID, ts.Unix(), []byte(body)))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func deletedEvent(sub string, at time.Time) string {
	return fmt.Sprintf(`{"type":"user.deleted","timestamp":%q,"data":{"sub":%q}}`, at.UTC().Format(time.RFC3339), sub)
}

func TestPolarisWebhookCleansOnVerifiedDeletionAndIsIdempotent(t *testing.T) {
	op := newFakePolaris(t)
	h, db, _, _ := polarisDeleteServer(t, op)
	ctx := context.Background()
	oldTok := op.accessToken(t, map[string]any{"sub": "subject-hook", "sid": "sid-old"})
	if w := do(h, "POST", "/v1/me", oldTok, ""); w.Code != 200 {
		t.Fatalf("provision: %d %s", w.Code, w.Body)
	}
	var oldID int64
	if err := db.QueryRow(ctx, "SELECT id FROM users WHERE polaris_sub = 'subject-hook'").Scan(&oldID); err != nil {
		t.Fatal(err)
	}
	push(t, h, oldTok, `{"tracks":[`+newTrack+`],"waypoints":[]}`)
	// Keep the raw body padded with whitespace: verification must use these exact bytes, not re-encoded JSON.
	at := time.Now().UTC()
	body := "  " + deletedEvent("subject-hook", at) + "\n"
	w := webhookPost(h, "evt-1", time.Now(), body, testWebhookSecret)
	if w.Code/100 != 2 {
		t.Fatalf("webhook: %d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/v1/me", oldTok, ""); w.Code != 401 || !strings.Contains(w.Body.String(), `"account_deleted"`) {
		t.Fatalf("old token after webhook: %d %s", w.Code, w.Body)
	}
	var users, tracks int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&users); err != nil || users != 0 {
		t.Fatalf("users after webhook: %d %v", users, err)
	}
	if err := db.QueryRow(ctx, "SELECT count(*) FROM sync_tracks").Scan(&tracks); err != nil || tracks != 0 {
		t.Fatalf("tracks after webhook: %d %v", tracks, err)
	}
	// The webhook leaves the same re-login rule as DELETE /v1/me: stale proof refused, fresh login opens an empty account.
	freshTok := op.accessToken(t, map[string]any{"sub": "subject-hook", "sid": "sid-fresh"})
	stale := op.idToken(t, map[string]any{"sub": "subject-hook", "sid": "sid-fresh", "auth_time": at.Unix()})
	if w := sendWithHeaders(h, "POST", "/v1/me", freshTok, "", "X-Polaris-Id-Token", stale); w.Code != 401 || !strings.Contains(w.Body.String(), `"reauth_required"`) {
		t.Fatalf("stale proof after webhook: %d %s", w.Code, w.Body)
	}
	fresh := op.idToken(t, map[string]any{"sub": "subject-hook", "sid": "sid-fresh", "auth_time": at.Unix() + 1})
	if w := sendWithHeaders(h, "POST", "/v1/me", freshTok, "", "X-Polaris-Id-Token", fresh); w.Code != 200 {
		t.Fatalf("fresh reopen: %d %s", w.Code, w.Body)
	}
	var newID int64
	if err := db.QueryRow(ctx, "SELECT id FROM users WHERE polaris_sub = 'subject-hook'").Scan(&newID); err != nil || newID == oldID {
		t.Fatalf("new account id %d (old %d) err %v", newID, oldID, err)
	}
	// A duplicate delivery of the same event id and subject is accepted and does not touch the reopened account.
	if w := webhookPost(h, "evt-1", time.Now(), body, testWebhookSecret); w.Code/100 != 2 {
		t.Fatalf("duplicate: %d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/v1/me", freshTok, ""); w.Code != 200 {
		t.Fatalf("duplicate deleted reopened account: %d %s", w.Code, w.Body)
	}
}

// Bad signatures, expired timestamps, oversized bodies and unknown events never clean; unknown
// subjects are not provisioned as accounts.
func TestPolarisWebhookRejectsUnsoundDeliveriesAndIgnoresUnknownEvents(t *testing.T) {
	op := newFakePolaris(t)
	h, db, _, _ := polarisDeleteServer(t, op)
	ctx := context.Background()
	tok := op.accessToken(t, map[string]any{"sub": "subject-guard", "sid": "sid-guard"})
	if w := do(h, "POST", "/v1/me", tok, ""); w.Code != 200 {
		t.Fatalf("provision: %d %s", w.Code, w.Body)
	}
	at := time.Now().UTC()
	body := deletedEvent("subject-guard", at)
	otherSecret := "whsec_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	cases := []struct {
		name string
		req  func() *httptest.ResponseRecorder
	}{
		{"bad signature", func() *httptest.ResponseRecorder { return webhookPost(h, "evt-bad", time.Now(), body, otherSecret) }},
		{"expired timestamp", func() *httptest.ResponseRecorder {
			return webhookPost(h, "evt-old", time.Now().Add(-10*time.Minute), body, testWebhookSecret)
		}},
		{"oversized body", func() *httptest.ResponseRecorder {
			huge := `{"type":"user.deleted","timestamp":"` + at.Format(time.RFC3339) + `","data":{"sub":"subject-guard","pad":"` + strings.Repeat("a", maxWebhookBody) + `"}}`
			return webhookPost(h, "evt-big", time.Now(), huge, testWebhookSecret)
		}},
		{"missing headers", func() *httptest.ResponseRecorder {
			r := httptest.NewRequest("POST", "/v1/webhooks/polaris", strings.NewReader(body))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w
		}},
		{"malformed body", func() *httptest.ResponseRecorder {
			return webhookPost(h, "evt-malformed", time.Now(), "{not json", testWebhookSecret)
		}},
		{"malformed timestamp", func() *httptest.ResponseRecorder {
			return webhookPost(h, "evt-ts", time.Now(), `{"type":"user.deleted","timestamp":"not-a-time","data":{"sub":"subject-guard"}}`, testWebhookSecret)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := c.req()
			if w.Code/100 == 2 {
				t.Fatalf("accepted: %d %s", w.Code, w.Body)
			}
			if w := do(h, "GET", "/v1/me", tok, ""); w.Code != 200 {
				t.Fatalf("event cleaned anyway: %d %s", w.Code, w.Body)
			}
		})
	}
	// Signed events of other types are acknowledged without side effects.
	other := `{"type":"user.updated","timestamp":"` + at.Format(time.RFC3339) + `","data":{"sub":"subject-guard","changed":["phone"]}}`
	if w := webhookPost(h, "evt-update", time.Now(), other, testWebhookSecret); w.Code/100 != 2 {
		t.Fatalf("unknown event: %d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/v1/me", tok, ""); w.Code != 200 {
		t.Fatalf("unknown event affected account: %d %s", w.Code, w.Body)
	}
	// A deletion for a subject not using Trail Echo creates no account and no other subject's account is touched.
	if w := webhookPost(h, "evt-unknown", time.Now(), deletedEvent("subject-never-seen", at), testWebhookSecret); w.Code/100 != 2 {
		t.Fatalf("unknown subject: %d %s", w.Code, w.Body)
	}
	var users int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&users); err != nil || users != 1 {
		t.Fatalf("users after unknown subject: %d %v", users, err)
	}
	if w := do(h, "GET", "/v1/me", tok, ""); w.Code != 200 {
		t.Fatalf("other account touched: %d %s", w.Code, w.Body)
	}
	// A deletion keyed by another subject (or another issuer with the same sub) leaves this account alone.
	if _, err := db.Exec(ctx, `INSERT INTO users (polaris_issuer, polaris_sub, nickname) VALUES ('https://other-pool.example', 'subject-guard', '别家')`); err != nil {
		t.Fatal(err)
	}
	if w := webhookPost(h, "evt-other-issuer", time.Now(), deletedEvent("subject-guard", at), testWebhookSecret); w.Code/100 != 2 {
		t.Fatalf("delete subject: %d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/v1/me", tok, ""); w.Code != 401 {
		t.Fatalf("own account not deleted: %d %s", w.Code, w.Body)
	}
	var otherIssuer int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM users WHERE polaris_issuer = 'https://other-pool.example' AND polaris_sub = 'subject-guard'").Scan(&otherIssuer); err != nil || otherIssuer != 1 {
		t.Fatalf("other issuer account affected: %d %v", otherIssuer, err)
	}
}

// A media file that cannot be removed keeps its identifier, answers retryable 503 (not 204),
// blocks old authorizations immediately and completes on a later retry.
func TestPolarisReopenDeleteRetriesMediaRemovalAndKeepsIdentifiers(t *testing.T) {
	op := newFakePolaris(t)
	h, db, cl, _ := polarisDeleteServer(t, op)
	ctx := context.Background()
	tok := op.accessToken(t, map[string]any{"sub": "subject-media", "sid": "sid-media"})
	if w := do(h, "POST", "/v1/me", tok, ""); w.Code != 200 {
		t.Fatalf("provision: %d %s", w.Code, w.Body)
	}
	w := do(h, "POST", "/v1/sync/photos", tok, string(testJPEG(t, 64, 64)))
	var p api.Photo
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil {
		t.Fatalf("photo: %d %s", w.Code, w.Body)
	}
	// Replace the photo file with a non-empty directory so os.Remove fails.
	photoPath := cl.photoPath(p.Photo)
	if err := os.Remove(photoPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(photoPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(photoPath, "keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	w = do(h, "DELETE", "/v1/me", tok, "")
	if w.Code != 503 {
		t.Fatalf("delete with stuck media: %d %s", w.Code, w.Body)
	}
	// The account is gone immediately even though a file remains.
	if w := do(h, "GET", "/v1/me", tok, ""); w.Code != 401 || !strings.Contains(w.Body.String(), `"account_deleted"`) {
		t.Fatalf("old token after partial delete: %d %s", w.Code, w.Body)
	}
	var pending int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM pending_media_deletions WHERE id = $1", p.Photo).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("pending identifier lost: %d %v", pending, err)
	}
	// Still stuck: retry reports failure again and keeps the identifier.
	if w := do(h, "DELETE", "/v1/me", tok, ""); w.Code != 503 {
		t.Fatalf("retry still stuck: %d %s", w.Code, w.Body)
	}
	if err := db.QueryRow(ctx, "SELECT count(*) FROM pending_media_deletions WHERE id = $1", p.Photo).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("identifier lost on retry: %d %v", pending, err)
	}
	// Clear the obstruction; the same old authorization retries cleanup and succeeds.
	if err := os.RemoveAll(photoPath); err != nil {
		t.Fatal(err)
	}
	if w := do(h, "DELETE", "/v1/me", tok, ""); w.Code != 204 {
		t.Fatalf("retry after clearing: %d %s", w.Code, w.Body)
	}
	if err := db.QueryRow(ctx, "SELECT count(*) FROM pending_media_deletions").Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("pending after retry: %d %v", pending, err)
	}
	if _, err := os.Stat(photoPath); !os.IsNotExist(err) {
		t.Fatalf("photo still there: %v", err)
	}
	// Once done, the old authorization is only told the account is deleted.
	if w := do(h, "DELETE", "/v1/me", tok, ""); w.Code != 401 || !strings.Contains(w.Body.String(), `"account_deleted"`) {
		t.Fatalf("delete after completion: %d %s", w.Code, w.Body)
	}
}

// A failed webhook media removal is retryable; its retry removes only the remaining files and
// never deletes a freshly reopened account (event id + subject idempotency).
func TestPolarisWebhookRetryAfterMediaFailureKeepsReopenedAccount(t *testing.T) {
	op := newFakePolaris(t)
	h, db, cl, _ := polarisDeleteServer(t, op)
	ctx := context.Background()
	oldTok := op.accessToken(t, map[string]any{"sub": "subject-hook-retry", "sid": "sid-old"})
	if w := do(h, "POST", "/v1/me", oldTok, ""); w.Code != 200 {
		t.Fatalf("provision: %d %s", w.Code, w.Body)
	}
	w := do(h, "POST", "/v1/sync/photos", oldTok, string(testJPEG(t, 64, 64)))
	var p api.Photo
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil {
		t.Fatalf("photo: %d %s", w.Code, w.Body)
	}
	photoPath := cl.photoPath(p.Photo)
	if err := os.Remove(photoPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(photoPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(photoPath, "keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Add(-time.Second)
	body := deletedEvent("subject-hook-retry", at)
	if w := webhookPost(h, "evt-retry", time.Now(), body, testWebhookSecret); w.Code/100 == 2 {
		t.Fatalf("stuck webhook succeeded: %d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/v1/me", oldTok, ""); w.Code != 401 || !strings.Contains(w.Body.String(), `"account_deleted"`) {
		t.Fatalf("old token not blocked: %d %s", w.Code, w.Body)
	}
	// Reopen before retrying the webhook.
	freshTok := op.accessToken(t, map[string]any{"sub": "subject-hook-retry", "sid": "sid-fresh"})
	fresh := op.idToken(t, map[string]any{"sub": "subject-hook-retry", "sid": "sid-fresh", "auth_time": at.Unix() + 1})
	if w := sendWithHeaders(h, "POST", "/v1/me", freshTok, "", "X-Polaris-Id-Token", fresh); w.Code != 200 {
		t.Fatalf("reopen: %d %s", w.Code, w.Body)
	}
	if err := os.RemoveAll(photoPath); err != nil {
		t.Fatal(err)
	}
	if w := webhookPost(h, "evt-retry", time.Now(), body, testWebhookSecret); w.Code/100 != 2 {
		t.Fatalf("webhook retry: %d %s", w.Code, w.Body)
	}
	var pending int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM pending_media_deletions").Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("pending after webhook retry: %d %v", pending, err)
	}
	if _, err := os.Stat(photoPath); !os.IsNotExist(err) {
		t.Fatalf("photo still there: %v", err)
	}
	if w := do(h, "GET", "/v1/me", freshTok, ""); w.Code != 200 {
		t.Fatalf("webhook retry deleted reopened account: %d %s", w.Code, w.Body)
	}
	if w := webhookPost(h, "evt-retry", time.Now(), body, testWebhookSecret); w.Code/100 != 2 {
		t.Fatalf("duplicate webhook: %d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/v1/me", freshTok, ""); w.Code != 200 {
		t.Fatalf("duplicate webhook deleted reopened account: %d %s", w.Code, w.Body)
	}
}

// A retry of an event whose cleanup already committed (cleaned_at set, e.g. handled by another replica
// or before a crash) still resolves the subject's account and cuts that account's live sockets where possible.
func TestPolarisWebhookCleanedEventRetryCutsSubjectSockets(t *testing.T) {
	op := newFakePolaris(t)
	h, _, cl, _ := polarisDeleteServer(t, op)
	srv := httptest.NewServer(h)
	defer srv.Close()
	sub := "subject-cleaned-retry"
	oldTok := op.accessToken(t, map[string]any{"sub": sub, "sid": "sid-old"})
	if w := do(h, "POST", "/v1/me", oldTok, ""); w.Code != 200 {
		t.Fatalf("provision: %d %s", w.Code, w.Body)
	}
	w := do(h, "POST", "/v1/sync/photos", oldTok, string(testJPEG(t, 64, 64)))
	var p api.Photo
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil {
		t.Fatalf("photo: %d %s", w.Code, w.Body)
	}
	photoPath := cl.photoPath(p.Photo)
	if err := os.Remove(photoPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(photoPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(photoPath, "keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Second)
	body := deletedEvent(sub, at)
	// First delivery commits cleanup (cleaned_at) but fails media removal, leaving the event cleaned but unprocessed.
	if w := webhookPost(h, "evt-cleaned-retry", time.Now(), body, testWebhookSecret); w.Code/100 == 2 {
		t.Fatalf("stuck webhook succeeded: %d %s", w.Code, w.Body)
	}
	// Reopen and connect the subject's current account; retry the already-cleaned event.
	freshTok := op.accessToken(t, map[string]any{"sub": sub, "sid": "sid-fresh"})
	fresh := op.idToken(t, map[string]any{"sub": sub, "sid": "sid-fresh", "auth_time": at.Unix() + 1})
	if w := sendWithHeaders(h, "POST", "/v1/me", freshTok, "", "X-Polaris-Id-Token", fresh); w.Code != 200 {
		t.Fatalf("reopen: %d %s", w.Code, w.Body)
	}
	tm := teamOf(t, do(h, "POST", "/v1/teams", freshTok, `{}`))
	conn := dial(t, srv, path(tm, "/live"), freshTok)
	defer conn.Close(websocket.StatusNormalClosure, "")
	next(t, conn)
	if err := os.RemoveAll(photoPath); err != nil {
		t.Fatal(err)
	}
	if w := webhookPost(h, "evt-cleaned-retry", time.Now(), body, testWebhookSecret); w.Code/100 != 2 {
		t.Fatalf("cleaned event retry: %d %s", w.Code, w.Body)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("subject socket not cut on cleaned-event retry: %v", err)
	}
	if w := do(h, "GET", "/v1/me", freshTok, ""); w.Code != 200 {
		t.Fatalf("cleaned retry removed reopened account: %d %s", w.Code, w.Body)
	}
}

// Deleting from either entry closes every live team socket of that user at once, leaving teammates connected.
func TestLiveDeletionClosesConnections(t *testing.T) {
	op := newFakePolaris(t)
	h, _, _, _ := polarisDeleteServer(t, op)
	srv := httptest.NewServer(h)
	defer srv.Close()
	ta := op.accessToken(t, map[string]any{"sub": "subject-live-a", "sid": "sid-a"})
	tb := op.accessToken(t, map[string]any{"sub": "subject-live-b", "sid": "sid-b"})
	for _, tok := range []string{ta, tb} {
		if w := do(h, "POST", "/v1/me", tok, ""); w.Code != 200 {
			t.Fatalf("provision: %d %s", w.Code, w.Body)
		}
	}
	tm := teamOf(t, do(h, "POST", "/v1/teams", ta, `{}`))
	if w := do(h, "POST", "/v1/teams/join", tb, `{"code":"`+tm.Code+`"}`); w.Code != 200 {
		t.Fatalf("join: %d %s", w.Code, w.Body)
	}
	ca, cb := dial(t, srv, path(tm, "/live"), ta), dial(t, srv, path(tm, "/live"), tb)
	next(t, ca)
	next(t, cb)
	// DELETE /v1/me closes B's socket only.
	if w := do(h, "DELETE", "/v1/me", tb, ""); w.Code != 204 {
		t.Fatalf("delete B: %d %s", w.Code, w.Body)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := cb.Read(ctx); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("B socket: %v", err)
	}
	if w := do(h, "POST", path(tm, "/messages"), ta, `{"kind":"text","text":"还在"}`); w.Code != 200 {
		t.Fatalf("A message: %d %s", w.Code, w.Body)
	}
	if ev := next(t, ca); len(ev.Messages) == 0 || *ev.Messages[lastMessage(ev)].Text != "还在" {
		t.Fatalf("A socket affected: %+v", ev)
	}
	// A verified user.deleted closes A's socket too.
	body := deletedEvent("subject-live-a", time.Now().UTC())
	if w := webhookPost(h, "evt-live-a", time.Now(), body, testWebhookSecret); w.Code/100 != 2 {
		t.Fatalf("webhook A: %d %s", w.Code, w.Body)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	if _, _, err := ca.Read(ctx2); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("A socket: %v", err)
	}
}

func lastMessage(t api.Team) int {
	if len(t.Messages) == 0 {
		return 0
	}
	return len(t.Messages) - 1
}

// auth_time equal to the deletion time (payload timestamp) is refused; one second later is accepted.
func TestPolarisWebhookDeletionTimeBoundary(t *testing.T) {
	op := newFakePolaris(t)
	h, _, _, _ := polarisDeleteServer(t, op)
	oldTok := op.accessToken(t, map[string]any{"sub": "subject-boundary", "sid": "sid-old"})
	if w := do(h, "POST", "/v1/me", oldTok, ""); w.Code != 200 {
		t.Fatalf("provision: %d %s", w.Code, w.Body)
	}
	eventAt := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Second)
	body := deletedEvent("subject-boundary", eventAt)
	if w := webhookPost(h, "evt-boundary", time.Now(), body, testWebhookSecret); w.Code/100 != 2 {
		t.Fatalf("webhook: %d %s", w.Code, w.Body)
	}
	freshTok := op.accessToken(t, map[string]any{"sub": "subject-boundary", "sid": "sid-fresh"})
	equal := op.idToken(t, map[string]any{"sub": "subject-boundary", "sid": "sid-fresh", "auth_time": eventAt.Unix()})
	if w := sendWithHeaders(h, "POST", "/v1/me", freshTok, "", "X-Polaris-Id-Token", equal); w.Code != 401 || !strings.Contains(w.Body.String(), `"reauth_required"`) {
		t.Fatalf("equal auth_time: %d %s", w.Code, w.Body)
	}
	after := op.idToken(t, map[string]any{"sub": "subject-boundary", "sid": "sid-fresh", "auth_time": eventAt.Unix() + 1})
	if w := sendWithHeaders(h, "POST", "/v1/me", freshTok, "", "X-Polaris-Id-Token", after); w.Code != 200 {
		t.Fatalf("later auth_time: %d %s", w.Code, w.Body)
	}
}

// A global deletion cannot be preempted by an old authorization racing POST /v1/me; whichever
// transaction wins, the final state is deleted with no account.
func TestPolarisWebhookDeletionBeatsConcurrentOldReopen(t *testing.T) {
	op := newFakePolaris(t)
	h, db, _, _ := polarisDeleteServer(t, op)
	ctx := context.Background()
	for i := range 5 {
		sub := fmt.Sprintf("subject-race-%d", i)
		oldTok := op.accessToken(t, map[string]any{"sub": sub, "sid": fmt.Sprintf("sid-old-%d", i)})
		if w := do(h, "POST", "/v1/me", oldTok, ""); w.Code != 200 {
			t.Fatalf("provision %d: %d %s", i, w.Code, w.Body)
		}
		at := time.Now().UTC()
		stale := op.idToken(t, map[string]any{"sub": sub, "sid": fmt.Sprintf("sid-old-%d", i), "auth_time": at.Unix() - 60})
		var wg sync.WaitGroup
		var reopen *httptest.ResponseRecorder
		wg.Add(2)
		go func() {
			defer wg.Done()
			reopen = sendWithHeaders(h, "POST", "/v1/me", oldTok, "", "X-Polaris-Id-Token", stale)
		}()
		go func() {
			defer wg.Done()
			webhookPost(h, fmt.Sprintf("evt-race-%d", i), time.Now(), deletedEvent(sub, at), testWebhookSecret)
		}()
		wg.Wait()
		if reopen.Code/100 == 2 && reopen.Code != 200 {
			t.Fatalf("reopen race %d: %d %s", i, reopen.Code, reopen.Body)
		}
		if w := do(h, "GET", "/v1/me", oldTok, ""); w.Code != 401 || !strings.Contains(w.Body.String(), `"account_deleted"`) {
			t.Fatalf("old token survived race %d: %d %s", i, w.Code, w.Body)
		}
	}
	var users int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&users); err != nil || users != 0 {
		t.Fatalf("users after races: %d %v", users, err)
	}
}

// The same phone later given to a new subject (a different sub) must not delete the new subject's account.
func TestPolarisWebhookDeletionUsesSubjectNotPhone(t *testing.T) {
	op := newFakePolaris(t)
	h, db, _, _ := polarisDeleteServer(t, op)
	ctx := context.Background()
	oldTok := op.accessToken(t, map[string]any{"sub": "old-phone-sub", "sid": "sid-old"})
	newTok := op.accessToken(t, map[string]any{"sub": "new-phone-sub", "sid": "sid-new"})
	for _, tok := range []string{oldTok, newTok} {
		if w := do(h, "POST", "/v1/me", tok, ""); w.Code != 200 {
			t.Fatalf("provision: %d %s", w.Code, w.Body)
		}
	}
	if _, err := db.Exec(ctx, "UPDATE users SET phone = '13800138000' WHERE polaris_sub = 'old-phone-sub'"); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	if w := webhookPost(h, "evt-phone-old", time.Now(), deletedEvent("old-phone-sub", at), testWebhookSecret); w.Code/100 != 2 {
		t.Fatalf("webhook old sub: %d %s", w.Code, w.Body)
	}
	// The new subject with the reassigned phone is untouched.
	if w := do(h, "GET", "/v1/me", newTok, ""); w.Code != 200 {
		t.Fatalf("new sub deleted with old phone: %d %s", w.Code, w.Body)
	}
	var phoneHolders int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM users WHERE polaris_sub = 'new-phone-sub'").Scan(&phoneHolders); err != nil || phoneHolders != 1 {
		t.Fatalf("new sub rows: %d %v", phoneHolders, err)
	}
}

// A delayed deletion event whose timestamp predates an already-applied later deletion is treated as
// already applied: it neither deletes a legitimately reopened account nor moves deleted_at earlier.
// The documented compensation resend (new webhook-id, original deletion timestamp) obeys the same rule.
func TestPolarisWebhookLateDeletionKeepsReopenedAccountAndLatestTime(t *testing.T) {
	op := newFakePolaris(t)
	h, db, _, _ := polarisDeleteServer(t, op)
	ctx := context.Background()
	sub := "subject-late"
	oldTok := op.accessToken(t, map[string]any{"sub": sub, "sid": "sid-old"})
	if w := do(h, "POST", "/v1/me", oldTok, ""); w.Code != 200 {
		t.Fatalf("provision: %d %s", w.Code, w.Body)
	}
	t1 := time.Now().UTC().Truncate(time.Second).Add(-300 * time.Second)
	t2 := t1.Add(180 * time.Second)
	body2 := deletedEvent(sub, t2)
	if w := webhookPost(h, "evt-latest", time.Now(), body2, testWebhookSecret); w.Code/100 != 2 {
		t.Fatalf("webhook T2: %d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/v1/me", oldTok, ""); w.Code != 401 || !strings.Contains(w.Body.String(), `"account_deleted"`) {
		t.Fatalf("old token after T2: %d %s", w.Code, w.Body)
	}
	// Re-authenticate and reopen after T2.
	freshTok := op.accessToken(t, map[string]any{"sub": sub, "sid": "sid-fresh"})
	freshID := op.idToken(t, map[string]any{"sub": sub, "sid": "sid-fresh", "auth_time": t2.Unix() + 60})
	w := sendWithHeaders(h, "POST", "/v1/me", freshTok, "", "X-Polaris-Id-Token", freshID)
	if w.Code != 200 {
		t.Fatalf("reopen: %d %s", w.Code, w.Body)
	}
	var reopened struct {
		Id int64 `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reopened); err != nil || reopened.Id == 0 {
		t.Fatalf("reopened id: %d %v %s", reopened.Id, err, w.Body)
	}
	body1 := deletedEvent(sub, t1)
	// A late webhook for the earlier deletion T1 arrives after the reopen.
	if w := webhookPost(h, "evt-late", time.Now(), body1, testWebhookSecret); w.Code/100 != 2 {
		t.Fatalf("late webhook T1: %d %s", w.Code, w.Body)
	}
	// The compensation procedure resends the original deletion under a new webhook-id.
	if w := webhookPost(h, "evt-compensation", time.Now(), body1, testWebhookSecret); w.Code/100 != 2 {
		t.Fatalf("compensation webhook T1: %d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/v1/me", freshTok, ""); w.Code != 200 {
		t.Fatalf("late deletion removed reopened account: %d %s", w.Code, w.Body)
	}
	var got struct {
		Id int64 `json:"id"`
	}
	if err := json.Unmarshal(do(h, "GET", "/v1/me", freshTok, "").Body.Bytes(), &got); err != nil || got.Id != reopened.Id {
		t.Fatalf("reopened id changed: %d (want %d) err %v", got.Id, reopened.Id, err)
	}
	var deletedAt time.Time
	if err := db.QueryRow(ctx, "SELECT deleted_at FROM polaris_deletions WHERE issuer = $1 AND sub = $2", op.URL, sub).Scan(&deletedAt); err != nil {
		t.Fatal(err)
	}
	if !deletedAt.Equal(t2) {
		t.Fatalf("deleted_at = %v, want latest %v", deletedAt, t2)
	}
	// The old-session auth_time rule still uses T2: a login between T1 and T2 is refused, after T2 accepted.
	between := op.idToken(t, map[string]any{"sub": sub, "sid": "sid-fresh", "auth_time": t1.Unix() + 60})
	if w := sendWithHeaders(h, "POST", "/v1/me", freshTok, "", "X-Polaris-Id-Token", between); w.Code != 401 || !strings.Contains(w.Body.String(), `"reauth_required"`) {
		t.Fatalf("proof between T1 and T2: %d %s", w.Code, w.Body)
	}
	after := op.idToken(t, map[string]any{"sub": sub, "sid": "sid-fresh", "auth_time": t2.Unix() + 90})
	if w := sendWithHeaders(h, "POST", "/v1/me", freshTok, "", "X-Polaris-Id-Token", after); w.Code != 200 {
		t.Fatalf("proof after T2: %d %s", w.Code, w.Body)
	}
}

// An unreachable issuer while checking the login proof is temporary (503 data_unavailable), not reauth_required.
func TestPolarisReopenProofUnavailableIsRetryable(t *testing.T) {
	op := newFakePolaris(t)
	h, _, _, _ := polarisDeleteServer(t, op)
	oldTok := op.accessToken(t, map[string]any{"sub": "subject-outage", "sid": "sid-old"})
	if w := do(h, "POST", "/v1/me", oldTok, ""); w.Code != 200 {
		t.Fatalf("provision: %d %s", w.Code, w.Body)
	}
	if w := do(h, "DELETE", "/v1/me", oldTok, ""); w.Code != 204 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	freshTok := op.accessToken(t, map[string]any{"sub": "subject-outage", "sid": "sid-fresh"})
	fresh := op.idToken(t, map[string]any{"sub": "subject-outage", "sid": "sid-fresh", "auth_time": time.Now().Unix() + 2})
	op.setDown(t, true, true)
	if w := sendWithHeaders(h, "POST", "/v1/me", freshTok, "", "X-Polaris-Id-Token", fresh); w.Code != 503 || !strings.Contains(w.Body.String(), `"data_unavailable"`) {
		t.Fatalf("outage: %d %s", w.Code, w.Body)
	}
	op.setDown(t, false, false)
	if w := sendWithHeaders(h, "POST", "/v1/me", freshTok, "", "X-Polaris-Id-Token", fresh); w.Code != 200 {
		t.Fatalf("recovered: %d %s", w.Code, w.Body)
	}
}
