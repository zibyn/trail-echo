package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	testAudience = "api://trail-echo"
	testClientID = "trail-echo-android"
)

// fakePolaris is the external system boundary: it serves discovery and JWKS and signs
// access tokens the way Polaris does. Tests never mock the server's own verifier or routes.
type fakePolaris struct {
	*httptest.Server
	mu               sync.Mutex
	keys             []jose.JSONWebKey // keys served in JWKS; last signs new tokens
	discoveryDown    bool
	discoveryHang    bool
	discoveryStarted chan struct{}
	discoveryRelease chan struct{}
	jwksDown         bool
	jwksHang         bool
	jwksStarted      chan struct{}
	jwksRelease      chan struct{}
	seq              int
}

func newRSAKey(t *testing.T, kid string) jose.JSONWebKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return jose.JSONWebKey{Key: k, KeyID: kid, Algorithm: "RS256", Use: "sig"}
}

func newFakePolaris(t *testing.T) *fakePolaris {
	t.Helper()
	op := &fakePolaris{keys: []jose.JSONWebKey{newRSAKey(t, "k1")}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		op.mu.Lock()
		down, hang := op.discoveryDown, op.discoveryHang
		started, release := op.discoveryStarted, op.discoveryRelease
		op.mu.Unlock()
		if hang {
			if started != nil {
				select {
				case started <- struct{}{}:
				default:
				}
			}
			select {
			case <-r.Context().Done():
			case <-release:
				http.Error(w, "discovery unavailable", http.StatusServiceUnavailable)
			}
			return
		}
		if down {
			http.Error(w, "discovery unavailable", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                op.URL,
			"jwks_uri":                              op.URL + "/jwks",
			"authorization_endpoint":                op.URL + "/authorize",
			"token_endpoint":                        op.URL + "/token",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		op.mu.Lock()
		down, hang := op.jwksDown, op.jwksHang
		started, release := op.jwksStarted, op.jwksRelease
		keys := append([]jose.JSONWebKey(nil), op.keys...)
		op.mu.Unlock()
		if hang {
			if started != nil {
				select {
				case started <- struct{}{}:
				default:
				}
			}
			select {
			case <-r.Context().Done():
			case <-release:
				http.Error(w, "jwks unavailable", http.StatusServiceUnavailable)
			}
			return
		}
		if down {
			http.Error(w, "jwks unavailable", http.StatusServiceUnavailable)
			return
		}
		pub := make([]jose.JSONWebKey, len(keys))
		for i := range keys {
			pub[i] = keys[i].Public()
		}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: pub})
	})
	op.Server = httptest.NewServer(mux)
	t.Cleanup(op.Close)
	return op
}

func (op *fakePolaris) rotateKey(t *testing.T) {
	t.Helper()
	k := newRSAKey(t, "k2")
	op.mu.Lock()
	op.keys = []jose.JSONWebKey{k} // the old key leaves JWKS, as Polaris does after a grace period
	op.mu.Unlock()
}

func (op *fakePolaris) setDown(t *testing.T, discovery, jwks bool) {
	op.mu.Lock()
	op.discoveryDown, op.jwksDown = discovery, jwks
	op.mu.Unlock()
}

func (op *fakePolaris) sign(t *testing.T, typ string, claims map[string]any, key *jose.JSONWebKey) string {
	t.Helper()
	if key == nil {
		op.mu.Lock()
		k := op.keys[len(op.keys)-1]
		op.mu.Unlock()
		key = &k
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: *key},
		(&jose.SignerOptions{}).WithType(jose.ContentType(typ)))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// accessToken signs a valid user at+jwt for this API; set overrides or removes (nil) claims.
func (op *fakePolaris) accessToken(t *testing.T, set map[string]any) string {
	t.Helper()
	op.mu.Lock()
	op.seq++
	seq := op.seq
	op.mu.Unlock()
	now := time.Now().Unix()
	c := map[string]any{
		"iss": op.URL, "aud": testAudience, "sub": "user-1", "client_id": testClientID,
		"sid": "sid-" + strconv.Itoa(seq), "iat": now, "exp": now + 600,
	}
	typ := "at+jwt"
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

var (
	globalPolarisOnce sync.Once
	globalPolaris     *fakePolaris
)

func testPolaris() *fakePolaris {
	globalPolarisOnce.Do(func() { globalPolaris = newFakePolaris(&testing.T{}) })
	return globalPolaris
}

func testPolarisAuth(t *testing.T) *polarisAuth {
	t.Helper()
	auth, err := newPolarisAuth(testPolaris().URL, testAudience, testClientID)
	if err != nil {
		t.Fatal(err)
	}
	return auth
}

// polarisTestServer serves real routes and a fresh PostGIS schema with a dedicated fake issuer.
func polarisTestServer(t *testing.T, op *fakePolaris) (http.Handler, *pgxpool.Pool) {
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
	if _, err := db.Exec(ctx, "DROP TABLE IF EXISTS polaris_webhook_events, pending_media_deletions, polaris_approved_sids, polaris_deletions, legacy_refs, public_tracks, sync_photos, sync_waypoints, sync_groups, sync_tracks, team_tracks, team_messages, team_images, team_positions, team_members, teams, sessions, users CASCADE; DROP SEQUENCE IF EXISTS sync_rev;"+usersSchema+teamsSchema+syncSchema+publicTracksSchema); err != nil {
		t.Fatal(err)
	}
	auth, err := newPolarisAuth(op.URL, testAudience, testClientID)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	tm := newTeams(pgTeams{db}, dir)
	cl := newCloud(db, dir, 1<<30)
	return withMiddleware(routes(1, okDB, nil, nil, nil, nil, newAccounts(auth, pgUsers{db}), tm, cl), 1), db
}

// The old auth routes are gone from the contract and the router; no old token or route works.
func TestPolarisOldAuthRoutesAreGone(t *testing.T) {
	op := newFakePolaris(t)
	h, db := polarisTestServer(t, op)
	for _, c := range []struct{ path, body string }{
		{"/v1/auth/code", `{"phone":"13800138000"}`},
		{"/v1/auth/login", `{"phone":"13800138000","code":"123456"}`},
		{"/v1/auth/logout", ``},
	} {
		w := postJSON(h, c.path, c.body, "X-Client-Version", "10203")
		if w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s: got %d %s, want 404 or 405", c.path, w.Code, w.Body)
		}
	}
	var n int
	if err := db.QueryRow(context.Background(), "SELECT count(*) FROM users").Scan(&n); err != nil || n != 0 {
		t.Fatalf("old auth created users: %d %v", n, err)
	}
	var sessionsExists bool
	if err := db.QueryRow(context.Background(), "SELECT to_regclass('sessions') IS NOT NULL").Scan(&sessionsExists); err != nil || sessionsExists {
		t.Fatalf("fresh database still has a sessions table: %v %v", sessionsExists, err)
	}
	// An old opaque Trail Echo token is refused; the removed logout route changes nothing.
	oldToken := "8UDqhT_uy-_nnJQqb6bne_e0BBkA1r6gH30RNnFqL3c"
	if w := do(h, "GET", "/v1/me", oldToken, ""); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), `"unauthorized"`) {
		t.Fatalf("old token: %d %s", w.Code, w.Body)
	}
	tok := op.accessToken(t, map[string]any{"sub": "subject-logout"})
	if w := do(h, "POST", "/v1/me", tok, ""); w.Code != 200 {
		t.Fatalf("provision: %d %s", w.Code, w.Body)
	}
	if w := do(h, "POST", "/v1/auth/logout", tok, ""); w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("old logout: %d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/v1/me", tok, ""); w.Code != 200 {
		t.Fatalf("old logout affected account: %d %s", w.Code, w.Body)
	}
}

func TestPolarisMeProvisionIsIdempotentAndConcurrent(t *testing.T) {
	op := newFakePolaris(t)
	h, db := polarisTestServer(t, op)
	tok := op.accessToken(t, map[string]any{"sub": "subject-1"})
	provision := func(token string) *httptest.ResponseRecorder {
		return do(h, "POST", "/v1/me", token, "")
	}
	w := provision(tok)
	if w.Code != 200 {
		t.Fatalf("POST /v1/me: %d %s", w.Code, w.Body)
	}
	var first map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	id, _ := first["id"].(float64)
	nick, _ := first["nickname"].(string)
	if id == 0 || nick == "" || strings.Contains(w.Body.String(), `"phone"`) {
		t.Fatalf("provisioned Me: %s", w.Body)
	}
	// Repeating from another token/session returns the same account and default nickname.
	w = provision(op.accessToken(t, map[string]any{"sub": "subject-1"}))
	var again map[string]any
	json.Unmarshal(w.Body.Bytes(), &again)
	if w.Code != 200 || again["id"] != id || again["nickname"] != nick {
		t.Fatalf("repeat: %d %s", w.Code, w.Body)
	}
	// GET is read-only and sees the same account.
	w = do(h, "GET", "/v1/me", tok, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"id":`+strconv.FormatInt(int64(id), 10)) {
		t.Fatalf("GET /v1/me: %d %s", w.Code, w.Body)
	}
	// Concurrent first provisioning of a fresh subject creates exactly one row.
	other := op.accessToken(t, map[string]any{"sub": "subject-concurrent"})
	const n = 12
	type account struct {
		Id       int64
		Nickname string
	}
	gotCh := make(chan account, n)
	errs := make(chan string, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := do(h, "POST", "/v1/me", other, "")
			var a account
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &a) != nil || a.Id == 0 || a.Nickname == "" {
				errs <- w.Body.String()
				return
			}
			gotCh <- a
		}()
	}
	wg.Wait()
	close(gotCh)
	close(errs)
	for e := range errs {
		t.Errorf("concurrent provision: %s", e)
	}
	var got account
	for a := range gotCh {
		if got.Id == 0 {
			got = a
		} else if got != a {
			t.Errorf("concurrent accounts differ: %+v vs %+v", got, a)
		}
	}
	var rows int
	if err := db.QueryRow(context.Background(), "SELECT count(*) FROM users WHERE polaris_issuer = $1 AND polaris_sub = 'subject-concurrent'", op.URL).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("concurrent rows: %d %v", rows, err)
	}
}

// The users schema can be applied repeatedly to an existing database (keeping legacy IDs and
// foreign keys) and to an empty one, adding a nullable pair of Polaris identity columns.
func TestPolarisMeUsersSchemaMigratesSafely(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	reset := func() {
		if _, err := db.Exec(ctx, "DROP TABLE IF EXISTS polaris_webhook_events, pending_media_deletions, polaris_approved_sids, polaris_deletions, legacy_refs, public_tracks, sync_photos, sync_waypoints, sync_groups, sync_tracks, team_tracks, team_messages, team_images, team_positions, team_members, teams, sessions, users CASCADE; DROP SEQUENCE IF EXISTS sync_rev;"); err != nil {
			t.Fatal(err)
		}
	}
	reset()
	if _, err := db.Exec(ctx, `
		CREATE TABLE users (
			id bigserial PRIMARY KEY,
			phone text NOT NULL UNIQUE,
			created_at timestamptz NOT NULL DEFAULT now(),
			nickname text,
			avatar text
		);
		CREATE TABLE legacy_refs (id bigserial PRIMARY KEY, user_id bigint NOT NULL REFERENCES users ON DELETE CASCADE);
		CREATE TABLE sessions (token_hash bytea PRIMARY KEY, user_id bigint NOT NULL REFERENCES users ON DELETE CASCADE, created_at timestamptz NOT NULL DEFAULT now());
		INSERT INTO users (id, phone, nickname, avatar) VALUES (7, '13800138000', '老王', 'a1');
		INSERT INTO legacy_refs (user_id) VALUES (7);
		INSERT INTO sessions (token_hash, user_id) VALUES (decode('01','hex'), 7);`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := db.Exec(ctx, usersSchema); err != nil {
			t.Fatalf("usersSchema on existing DB: %v", err)
		}
	}
	var id int64
	var phone *string
	var nickname string
	if err := db.QueryRow(ctx, "SELECT id, phone, nickname FROM users WHERE id = 7").Scan(&id, &phone, &nickname); err != nil || id != 7 || phone == nil || *phone != "13800138000" || nickname != "老王" {
		t.Fatalf("legacy row: id=%d phone=%v nickname=%q err=%v", id, phone, nickname, err)
	}
	var refs int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM legacy_refs WHERE user_id = 7").Scan(&refs); err != nil || refs != 1 {
		t.Fatalf("legacy foreign key: %d %v", refs, err)
	}
	// Startup never destroys legacy tables/data before the explicit finalize step.
	var legacySessions int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM sessions WHERE user_id = 7").Scan(&legacySessions); err != nil || legacySessions != 1 {
		t.Fatalf("legacy sessions destroyed at startup: %d %v", legacySessions, err)
	}
	// New accounts need no phone; the pair is all-or-nothing and unique when present.
	var newID int64
	if err := db.QueryRow(ctx, "INSERT INTO users (polaris_issuer, polaris_sub, nickname) VALUES ('https://issuer', 'sub-1', '岩羊01') RETURNING id").Scan(&newID); err != nil || newID == 7 {
		t.Fatalf("new account without phone: id=%d err=%v", newID, err)
	}
	if _, err := db.Exec(ctx, "INSERT INTO legacy_refs (user_id) VALUES ($1)", newID); err != nil {
		t.Fatalf("reference to new account: %v", err)
	}
	if _, err := db.Exec(ctx, "INSERT INTO users (polaris_issuer, polaris_sub) VALUES ('https://issuer', 'sub-1')"); err == nil {
		t.Fatal("duplicate Polaris identity accepted")
	}
	if _, err := db.Exec(ctx, "INSERT INTO users (polaris_issuer) VALUES ('https://issuer')"); err == nil {
		t.Fatal("issuer without subject accepted")
	}
	if _, err := db.Exec(ctx, "INSERT INTO users (polaris_sub) VALUES ('sub-2')"); err == nil {
		t.Fatal("subject without issuer accepted")
	}
	if _, err := db.Exec(ctx, "INSERT INTO users (nickname) VALUES ('无身份'), ('无身份2')"); err != nil {
		t.Fatalf("multiple accounts without identity: %v", err)
	}
	// Empty database: same schema applies twice too.
	reset()
	for range 2 {
		if _, err := db.Exec(ctx, usersSchema); err != nil {
			t.Fatalf("usersSchema on empty DB: %v", err)
		}
	}
	var freshSessions bool
	if err := db.QueryRow(ctx, "SELECT to_regclass('sessions') IS NOT NULL").Scan(&freshSessions); err != nil || freshSessions {
		t.Fatalf("fresh schema created sessions: %v %v", freshSessions, err)
	}
	if _, err := db.Exec(ctx, "INSERT INTO users (polaris_issuer, polaris_sub, nickname) VALUES ('https://issuer', 'sub-3', '岩羊02')"); err != nil {
		t.Fatalf("insert on fresh schema: %v", err)
	}
}

// Only a user session of the Trail Echo native public client is a valid subject: a token for
// another application, an M2M token without a user session, or a missing/empty sid is refused.
func TestPolarisBearerRequiresNativeClientAndUserSession(t *testing.T) {
	op := newFakePolaris(t)
	h, _ := polarisTestServer(t, op)
	for name, set := range map[string]map[string]any{
		"other application":           {"client_id": "other-app"},
		"no client_id":                {"client_id": nil},
		"no sid (M2M)":                {"client_id": "m2m-app", "sid": nil},
		"matching client without sid": {"sid": nil},
		"empty sid":                   {"sid": ""},
		"wrong sid type":              {"sid": 42},
	} {
		t.Run(name, func(t *testing.T) {
			tok := op.accessToken(t, set)
			w := do(h, "POST", "/v1/me", tok, "")
			if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), `"unauthorized"`) || w.Header().Get("WWW-Authenticate") != `Bearer error="invalid_token"` {
				t.Fatalf("got %d %s %q", w.Code, w.Body, w.Header().Get("WWW-Authenticate"))
			}
		})
	}
}

// Bad access tokens of every kind are refused with a Bearer challenge: wrong typ, audience,
// issuer, subject, expiry or signature, and the old opaque Trail Echo tokens.
func TestPolarisBearerRejectsInvalidAccessTokens(t *testing.T) {
	op := newFakePolaris(t)
	h, _ := polarisTestServer(t, op)
	now := time.Now().Unix()
	badKey := newRSAKey(t, "untrusted")
	badSig := op.sign(t, "at+jwt", map[string]any{
		"iss": op.URL, "aud": testAudience, "sub": "user-1", "client_id": testClientID,
		"sid": "sid-1", "iat": now, "exp": now + 600,
	}, &badKey)
	cases := map[string]string{
		"wrong typ":         op.accessToken(t, map[string]any{"typ": "JWT"}),
		"wrong audience":    op.accessToken(t, map[string]any{"aud": "api://another-api"}),
		"expired":           op.accessToken(t, map[string]any{"exp": now - 60}),
		"missing subject":   op.accessToken(t, map[string]any{"sub": nil}),
		"empty subject":     op.accessToken(t, map[string]any{"sub": ""}),
		"blank subject":     op.accessToken(t, map[string]any{"sub": "   "}),
		"untrusted issuer":  op.accessToken(t, map[string]any{"iss": "https://other.example"}),
		"invalid signature": badSig,
		"old opaque token":  "8UDqhT_uy-_nnJQqb6bne_e0BBkA1r6gH30RNnFqL3c",
		"not a jwt":         "Bearerish",
	}
	for name, tok := range cases {
		t.Run(name, func(t *testing.T) {
			w := do(h, "POST", "/v1/me", tok, "")
			if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), `"unauthorized"`) || !strings.HasPrefix(w.Header().Get("WWW-Authenticate"), "Bearer") {
				t.Fatalf("got %d %s %q", w.Code, w.Body, w.Header().Get("WWW-Authenticate"))
			}
		})
	}
	// Neither query parameters nor headers can choose a different trust source.
	other := newFakePolaris(t)
	foreign := other.accessToken(t, map[string]any{"sub": "user-1"})
	r := httptest.NewRequest("POST", "/v1/me?issuer="+url.QueryEscape(other.URL), nil)
	r.Header.Set("Authorization", "Bearer "+foreign)
	r.Header.Set("X-Polaris-Issuer", other.URL)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), `"unauthorized"`) {
		t.Fatalf("request-chosen issuer: %d %s", w.Code, w.Body)
	}
}

// Verification keys can rotate; discovery and JWKS outages refuse only requests that cannot
// be verified with a retryable error, while cached keys and anonymous routes keep working.
func TestPolarisBearerKeyRotationAndOutage(t *testing.T) {
	op := newFakePolaris(t)
	h, _ := polarisTestServer(t, op)
	sub := "subject-rotation"
	first := op.accessToken(t, map[string]any{"sub": sub})
	if w := do(h, "POST", "/v1/me", first, ""); w.Code != 200 {
		t.Fatalf("initial provision: %d %s", w.Code, w.Body)
	}
	// A new signing key is fetched from JWKS after rotation.
	op.rotateKey(t)
	if w := do(h, "GET", "/v1/me", op.accessToken(t, map[string]any{"sub": sub}), ""); w.Code != 200 {
		t.Fatalf("after key rotation: %d %s", w.Code, w.Body)
	}
	// With JWKS down, a token signed by the cached key still verifies; an unseen key does not.
	op.setDown(t, true, true)
	if w := do(h, "GET", "/v1/me", op.accessToken(t, map[string]any{"sub": sub}), ""); w.Code != 200 {
		t.Fatalf("cached key while JWKS down: %d %s", w.Code, w.Body)
	}
	untrusted := newRSAKey(t, "unseen")
	unknown := op.sign(t, "at+jwt", map[string]any{
		"iss": op.URL, "aud": testAudience, "sub": sub, "client_id": testClientID,
		"sid": "sid-x", "iat": time.Now().Unix(), "exp": time.Now().Unix() + 600,
	}, &untrusted)
	if w := do(h, "GET", "/v1/me", unknown, ""); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"data_unavailable"`) {
		t.Fatalf("unverifiable token while JWKS down: %d %s", w.Code, w.Body)
	}
	if w := get(h, "/v1/version"); w.Code != 200 {
		t.Fatalf("anonymous route while JWKS down: %d", w.Code)
	}
	// Discovery being down at first use is retryable and recovers once it is back.
	op2 := newFakePolaris(t)
	op2.setDown(t, true, false)
	h2, _ := polarisTestServer(t, op2)
	tok := op2.accessToken(t, map[string]any{"sub": "subject-outage"})
	if w := postJSON(h2, "/v1/me", "", "Authorization", "Bearer "+tok); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"data_unavailable"`) {
		t.Fatalf("discovery down: %d %s", w.Code, w.Body)
	}
	if w := get(h2, "/v1/version"); w.Code != 200 {
		t.Fatalf("anonymous route while discovery down: %d", w.Code)
	}
	op2.setDown(t, false, false)
	if w := do(h2, "POST", "/v1/me", tok, ""); w.Code != 200 {
		t.Fatalf("recovered discovery: %d %s", w.Code, w.Body)
	}
}

func TestPolarisBearerRejectsInvalidStaticConfig(t *testing.T) {
	for name, cfg := range map[string][3]string{
		"missing issuer":   {"", testAudience, testClientID},
		"missing audience": {"https://issuer.example", "", testClientID},
		"missing client":   {"https://issuer.example", testAudience, ""},
		"bad url":          {"://bad", testAudience, testClientID},
		"plain http":       {"http://issuer.example", testAudience, testClientID},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := newPolarisAuth(cfg[0], cfg[1], cfg[2]); err == nil {
				t.Fatal("invalid static config accepted")
			}
		})
	}
	// With no valid verifier, old credentials are refused and anonymous routes remain available.
	h := withMiddleware(routes(1, okDB, nil, nil, nil, nil, newAccounts(nil, newMemUsers()), nil, nil), 1)
	if w := get(h, "/v1/me", "Authorization", "Bearer 8UDqhT_uy-_nnJQqb6bne_e0BBkA1r6gH30RNnFqL3c"); w.Code == 200 {
		t.Fatal("old credential accepted without Polaris config")
	}
	if w := get(h, "/v1/version"); w.Code != 200 {
		t.Fatalf("anonymous route without Polaris config: %d", w.Code)
	}
}

// A verified subject without a Trail Echo account cannot read or write anything: only POST /v1/me
// may open one, while GET /v1/me is read-only and answers 401.
func TestPolarisMeUnprovisionedSubjectIsRefusedEverywhere(t *testing.T) {
	op := newFakePolaris(t)
	h, db := polarisTestServer(t, op)
	owner := op.accessToken(t, map[string]any{"sub": "owner"})
	if w := do(h, "POST", "/v1/me", owner, ""); w.Code != 200 {
		t.Fatalf("owner provision: %d %s", w.Code, w.Body)
	}
	if w := do(h, "POST", "/v1/sync", owner, `{"tracks":[`+newTrack+`],"waypoints":[]}`); w.Code != 204 {
		t.Fatalf("owner sync: %d %s", w.Code, w.Body)
	}
	stranger := op.accessToken(t, map[string]any{"sub": "stranger"})
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/v1/me", ""},
		{"DELETE", "/v1/me", ""},
		{"PUT", "/v1/me/nickname", `{"nickname":"陌生人"}`},
		{"PUT", "/v1/me/avatar", string(testJPEG(t, 64, 64))},
		{"DELETE", "/v1/me/avatar", ""},
		{"GET", "/v1/avatars/0123456789abcdef0123456789abcdef", ""},
		{"GET", "/v1/sync", ""},
		{"POST", "/v1/sync", `{"tracks":[],"waypoints":[{"id":"` + wptID + `","time":1,"lat":34,"lon":108}]}`},
		{"POST", "/v1/sync/photos", string(testJPEG(t, 64, 64))},
		{"GET", "/v1/sync/photos/0123456789abcdef0123456789abcdef", ""},
		{"POST", "/v1/teams", `{}`},
		{"GET", "/v1/teams/join?code=1234", ""},
		{"POST", "/v1/teams/join", `{"code":"1234"}`},
		{"GET", "/v1/teams/1", ""},
		{"GET", "/v1/teams/1/live", ""},
		{"POST", "/v1/teams/1/positions", `{"positions":[{"time":1,"lat":34,"lon":108}]}`},
		{"GET", "/v1/teams/1/track", ""},
	} {
		if w := do(h, c.method, c.path, stranger, c.body); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), `"unauthorized"`) {
			t.Errorf("%s %s: %d %s", c.method, c.path, w.Code, w.Body)
		}
	}
	// None of those calls created an account or touched the owner's data.
	var users, tracks int
	if err := db.QueryRow(context.Background(), "SELECT count(*) FROM users").Scan(&users); err != nil || users != 1 {
		t.Fatalf("users after unprovisioned requests: %d %v", users, err)
	}
	if err := db.QueryRow(context.Background(), "SELECT count(*) FROM sync_tracks").Scan(&tracks); err != nil || tracks != 1 {
		t.Fatalf("tracks after unprovisioned requests: %d %v", tracks, err)
	}
	// Only POST /v1/me opens the account; GET still never creates one.
	if w := do(h, "GET", "/v1/me", stranger, ""); w.Code != 401 {
		t.Fatalf("GET before provisioning: %d %s", w.Code, w.Body)
	}
	if w := do(h, "POST", "/v1/me", stranger, ""); w.Code != 200 {
		t.Fatalf("POST provision: %d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/v1/me", stranger, ""); w.Code != 200 {
		t.Fatalf("GET after provisioning: %d %s", w.Code, w.Body)
	}
}

// Provisioning binds an existing migrated account by (issuer, sub) without overwriting its
// legacy ID or profile; a later profile change is returned unchanged by repeated POST /v1/me.
func TestPolarisMeExistingBindingIsNotOverwritten(t *testing.T) {
	op := newFakePolaris(t)
	h, db := polarisTestServer(t, op)
	ctx := context.Background()
	if _, err := db.Exec(ctx, `INSERT INTO users (id, phone, nickname, avatar, polaris_issuer, polaris_sub)
		VALUES (7, '13800138000', '老王', 'legacy-avatar', $1, 'bound-sub')`, op.URL); err != nil {
		t.Fatal(err)
	}
	tok := op.accessToken(t, map[string]any{"sub": "bound-sub"})
	w := do(h, "POST", "/v1/me", tok, "")
	var m struct {
		Id       int64
		Nickname string
		Avatar   *string
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &m) != nil || m.Id != 7 || m.Nickname != "老王" || m.Avatar == nil || *m.Avatar != "legacy-avatar" {
		t.Fatalf("existing binding: %d %s", w.Code, w.Body)
	}
	// Changing the profile sticks across another provisioning call.
	if w := do(h, "PUT", "/v1/me/nickname", tok, `{"nickname":"王哥"}`); w.Code != 200 {
		t.Fatalf("rename: %d %s", w.Code, w.Body)
	}
	if w := do(h, "POST", "/v1/me", tok, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"id":7`) || !strings.Contains(w.Body.String(), `"nickname":"王哥"`) {
		t.Fatalf("reprovision overwrote profile: %d %s", w.Code, w.Body)
	}
	var phone *string
	if err := db.QueryRow(ctx, "SELECT phone FROM users WHERE id = 7").Scan(&phone); err != nil || phone == nil || *phone != "13800138000" {
		t.Fatalf("legacy phone lost: %v %v", phone, err)
	}
	var rows int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("users: %d %v", rows, err)
	}
}
