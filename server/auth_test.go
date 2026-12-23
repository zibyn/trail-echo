package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// memUsers is userStore in memory, keyed by the verified Polaris (issuer, sub).
type memUsers struct {
	mu        sync.Mutex
	ids       map[string]int64
	nicknames []string
	avatars   []*string
}

func newMemUsers() *memUsers { return &memUsers{ids: map[string]int64{}} }

func identityKeyOf(issuer, sub string) string { return issuer + "\x00" + sub }

func (m *memUsers) provision(_ context.Context, issuer, sub, _ string, _ *time.Time) (user, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ids == nil {
		m.ids = map[string]int64{}
	}
	if id, ok := m.ids[identityKeyOf(issuer, sub)]; ok {
		return user{id, m.nicknames[id-1], m.avatars[id-1]}, nil
	}
	m.ids[identityKeyOf(issuer, sub)] = int64(len(m.nicknames) + 1)
	m.nicknames = append(m.nicknames, defaultNickname())
	m.avatars = append(m.avatars, nil)
	id := int64(len(m.nicknames))
	return user{id, m.nicknames[id-1], m.avatars[id-1]}, nil
}

func (m *memUsers) accountState(_ context.Context, issuer, sub, _ string) (accountState, error) {
	u, ok, err := m.byIdentity(context.Background(), issuer, sub)
	return accountState{user: u, found: ok}, err
}

func (m *memUsers) isDeleted(context.Context, string, string) (bool, error) { return false, nil }

func (m *memUsers) byIdentity(_ context.Context, issuer, sub string) (user, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.ids[identityKeyOf(issuer, sub)]
	if !ok {
		return user{}, false, nil
	}
	return user{id, m.nicknames[id-1], m.avatars[id-1]}, true, nil
}

func (m *memUsers) setNickname(_ context.Context, id int64, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nicknames[id-1] = name
	return nil
}

func (m *memUsers) setAvatar(_ context.Context, id int64, avatar *string) (*string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old := m.avatars[id-1]
	m.avatars[id-1] = avatar
	return old, nil
}

// avatar is user id's, for memTeams as nickname is.
func (m *memUsers) avatar(id int64) *string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id < 1 || id > int64(len(m.avatars)) {
		return nil
	}
	return m.avatars[id-1]
}

// nickname is user id's, for memTeams to show as pgTeams does; 已注销用户 for none.
func (m *memUsers) nickname(id int64) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id < 1 || id > int64(len(m.nicknames)) {
		return deletedUser
	}
	return m.nicknames[id-1]
}

func authHandler(t *testing.T) http.Handler {
	h := withMiddleware(routes(1, okDB, nil, nil, nil, nil, newAccounts(testPolarisAuth(t), newMemUsers()), nil, nil), 1)
	return h
}

func postJSON(h http.Handler, path, body string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// login returns a Polaris access token for subject after provisioning its Trail Echo account.
func login(t *testing.T, h http.Handler, subject string) string {
	t.Helper()
	tok := testPolaris().accessToken(t, map[string]any{"sub": subject})
	if w := do(h, "POST", "/v1/me", tok, ""); w.Code != 200 {
		t.Fatalf("provision %s: %d %s", subject, w.Code, w.Body)
	}
	return tok
}

func TestBearerRoutesRefuseMissingOrUnknownTokens(t *testing.T) {
	h := authHandler(t)
	for _, hdr := range [][]string{nil, {"Authorization", "Bearer nope"}, {"Authorization", "nope"}} {
		for _, c := range []struct{ method, path string }{{"GET", "/v1/me"}, {"POST", "/v1/auth/logout"}} {
			r := httptest.NewRequest(c.method, c.path, nil)
			for i := 0; i < len(hdr); i += 2 {
				r.Header.Set(hdr[i], hdr[i+1])
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 401 || !strings.Contains(w.Body.String(), `"unauthorized"`) || !strings.HasPrefix(w.Header().Get("WWW-Authenticate"), "Bearer") {
				t.Errorf("%s %s %v: %d %s %q", c.method, c.path, hdr, w.Code, w.Body, w.Header().Get("WWW-Authenticate"))
			}
		}
	}
	// Anonymous routes stay anonymous.
	if w := get(h, "/v1/version"); w.Code != 200 {
		t.Fatalf("version: %d", w.Code)
	}
}

func TestAllBearerRoutesRefuseAnonymous(t *testing.T) {
	h := authHandler(t)
	for _, c := range []struct{ method, path string }{
		{"POST", "/v1/auth/logout"},
		{"POST", "/v1/me"},
		{"GET", "/v1/me"},
		{"DELETE", "/v1/me"},
		{"PUT", "/v1/me/nickname"},
		{"PUT", "/v1/me/avatar"},
		{"DELETE", "/v1/me/avatar"},
		{"GET", "/v1/avatars/0123456789abcdef0123456789abcdef"},
		{"GET", "/v1/sync"},
		{"POST", "/v1/sync"},
		{"POST", "/v1/sync/photos"},
		{"GET", "/v1/sync/photos/0123456789abcdef0123456789abcdef"},
		{"POST", "/v1/teams"},
		{"GET", "/v1/teams/join?code=1234"},
		{"POST", "/v1/teams/join"},
		{"GET", "/v1/teams/1"},
		{"GET", "/v1/teams/1/live"},
		{"POST", "/v1/teams/1/positions"},
		{"PUT", "/v1/teams/1/sharing"},
		{"POST", "/v1/teams/1/leave"},
		{"POST", "/v1/teams/1/end"},
		{"GET", "/v1/teams/1/track"},
		{"PUT", "/v1/teams/1/track"},
		{"DELETE", "/v1/teams/1/track"},
		{"POST", "/v1/teams/1/messages"},
		{"POST", "/v1/teams/1/images"},
		{"GET", "/v1/teams/1/images/0123456789abcdef0123456789abcdef"},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(c.method, c.path, nil))
		if w.Code != 401 || !strings.Contains(w.Body.String(), `"unauthorized"`) {
			t.Errorf("%s %s: %d %s", c.method, c.path, w.Code, w.Body)
		}
	}
	// Health and version need no login either.
	if w := get(h, "/v1/health"); w.Code != 200 {
		t.Fatalf("health: %d %s", w.Code, w.Body)
	}
}

// Aliyun's documented example for signature v1 (RPC): the same canonical string gives the same signature.
func TestAliyunSignature(t *testing.T) {
	q := url.Values{"Format": {"XML"}, "AccessKeyId": {"testid"}, "Action": {"DescribeRegions"}, "SignatureMethod": {"HMAC-SHA1"},
		"SignatureNonce": {"3ee8c1b8-83d3-44af-a94f-4e0ad82fd6cf"}, "SignatureVersion": {"1.0"}, "Timestamp": {"2016-02-23T12:46:24Z"}, "Version": {"2014-05-26"}}
	if got := aliyunSign("GET", q, "testsecret"); got != "OLeaidS1JvxuMvnyHOwuJ+uX5qY=" {
		t.Fatalf("got %s", got)
	}
}
