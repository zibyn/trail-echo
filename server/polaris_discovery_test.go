package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type polarisHTTPResult struct {
	code    int
	body    string
	err     error
	elapsed time.Duration
}

func polarisHTTPDo(ctx context.Context, method, url, token, body string, headers ...string) polarisHTTPResult {
	started := time.Now()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return polarisHTTPResult{err: err, elapsed: time.Since(started)}
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return polarisHTTPResult{err: err, elapsed: time.Since(started)}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return polarisHTTPResult{code: resp.StatusCode, body: string(b), elapsed: time.Since(started)}
}

func (op *fakePolaris) hangDiscovery(t *testing.T) (started <-chan struct{}, restore func()) {
	t.Helper()
	startedCh := make(chan struct{}, 32)
	release := make(chan struct{})
	op.mu.Lock()
	op.discoveryHang = true
	op.discoveryStarted = startedCh
	op.discoveryRelease = release
	op.mu.Unlock()
	var once sync.Once
	restore = func() {
		once.Do(func() {
			op.mu.Lock()
			op.discoveryHang = false
			op.discoveryStarted = nil
			op.discoveryRelease = nil
			op.mu.Unlock()
			close(release)
		})
	}
	t.Cleanup(restore)
	return startedCh, restore
}

func loginProofToken(t *testing.T, op *fakePolaris, set map[string]any) string {
	t.Helper()
	now := time.Now().Unix()
	c := map[string]any{
		"iss": op.URL, "aud": testClientID, "sub": "user-1", "sid": "sid-1",
		"iat": now, "exp": now + 600, "auth_time": now,
	}
	for k, v := range set {
		c[k] = v
	}
	return op.sign(t, "JWT", c, nil)
}

// The login-proof verifier on POST /v1/me must behave the same: bounded discovery, fail-fast 503
// for concurrent proof checks, and anonymous routes unaffected.
func TestPolarisLoginProofDiscoveryHangFailsFastWithoutStallingRoutes(t *testing.T) {
	op := newFakePolaris(t)
	h, _ := polarisTestServer(t, op)
	srv := httptest.NewServer(h)
	defer srv.Close()
	oldTok := op.accessToken(t, map[string]any{"sub": "subject-proof-hang", "sid": "sid-old"})
	setupCtx, cancelSetup := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelSetup()
	if res := polarisHTTPDo(setupCtx, "POST", srv.URL+"/v1/me", oldTok, ""); res.err != nil || res.code != http.StatusOK {
		t.Fatalf("provision: code=%d body=%q err=%v", res.code, res.body, res.err)
	}
	if res := polarisHTTPDo(setupCtx, "DELETE", srv.URL+"/v1/me", oldTok, ""); res.err != nil || res.code != http.StatusNoContent {
		t.Fatalf("delete: code=%d body=%q err=%v", res.code, res.body, res.err)
	}
	freshTok := op.accessToken(t, map[string]any{"sub": "subject-proof-hang", "sid": "sid-fresh"})
	proof := loginProofToken(t, op, map[string]any{"sub": "subject-proof-hang", "sid": "sid-fresh", "auth_time": time.Now().Unix() + 2})
	started, restore := op.hangDiscovery(t)

	firstCtx, cancelFirst := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancelFirst()
	first := make(chan polarisHTTPResult, 1)
	go func() {
		first <- polarisHTTPDo(firstCtx, "POST", srv.URL+"/v1/me", freshTok, "", "X-Polaris-Id-Token", proof)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("issuer discovery for the login proof was never requested")
	}

	anonCtx, cancelAnon := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelAnon()
	if res := polarisHTTPDo(anonCtx, "GET", srv.URL+"/v1/version", "", ""); res.err != nil || res.code != http.StatusOK {
		t.Fatalf("anonymous route while proof discovery hangs: code=%d err=%v elapsed=%v", res.code, res.err, res.elapsed)
	}

	secondCtx, cancelSecond := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelSecond()
	second := polarisHTTPDo(secondCtx, "POST", srv.URL+"/v1/me", freshTok, "", "X-Polaris-Id-Token", proof)
	if second.err != nil || second.code != http.StatusServiceUnavailable || !strings.Contains(second.body, `"data_unavailable"`) {
		t.Fatalf("concurrent proof check: code=%d body=%q err=%v (want prompt 503 data_unavailable)", second.code, second.body, second.err)
	}

	select {
	case res := <-first:
		if res.err != nil || res.code != http.StatusServiceUnavailable || !strings.Contains(res.body, `"data_unavailable"`) {
			t.Fatalf("first proof check: code=%d body=%q err=%v", res.code, res.body, res.err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("first proof check did not time out")
	}

	restore()
	recoverCtx, cancelRecover := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRecover()
	if res := polarisHTTPDo(recoverCtx, "POST", srv.URL+"/v1/me", freshTok, "", "X-Polaris-Id-Token", proof); res.err != nil || res.code != http.StatusOK {
		t.Fatalf("proof check after discovery recovery: code=%d body=%q err=%v", res.code, res.body, res.err)
	}
}

func (op *fakePolaris) hangJWKS(t *testing.T) (started <-chan struct{}, restore func()) {
	t.Helper()
	startedCh := make(chan struct{}, 32)
	release := make(chan struct{})
	op.mu.Lock()
	op.jwksHang = true
	op.jwksStarted = startedCh
	op.jwksRelease = release
	op.mu.Unlock()
	var once sync.Once
	restore = func() {
		once.Do(func() {
			op.mu.Lock()
			op.jwksHang = false
			op.jwksStarted = nil
			op.jwksRelease = nil
			op.mu.Unlock()
			close(release)
		})
	}
	t.Cleanup(restore)
	return startedCh, restore
}

// Key rotation needs a JWKS fetch; a blackholed JWKS endpoint must time out with a retryable 503
// in bounded time instead of hanging protected requests indefinitely.
func TestPolarisJWKSFetchHangIsBoundedAndRetryable(t *testing.T) {
	op := newFakePolaris(t)
	h, _ := polarisTestServer(t, op)
	srv := httptest.NewServer(h)
	defer srv.Close()
	sub := "subject-jwks-hang"
	first := op.accessToken(t, map[string]any{"sub": sub})
	setupCtx, cancelSetup := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelSetup()
	if res := polarisHTTPDo(setupCtx, "POST", srv.URL+"/v1/me", first, ""); res.err != nil || res.code != http.StatusOK {
		t.Fatalf("provision: code=%d body=%q err=%v", res.code, res.body, res.err)
	}
	op.rotateKey(t)
	rotated := op.accessToken(t, map[string]any{"sub": sub})
	started, restore := op.hangJWKS(t)

	firstCtx, cancelFirst := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancelFirst()
	firstRes := make(chan polarisHTTPResult, 1)
	go func() {
		firstRes <- polarisHTTPDo(firstCtx, "POST", srv.URL+"/v1/me", rotated, "")
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("issuer JWKS was never requested")
	}

	anonCtx, cancelAnon := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelAnon()
	if res := polarisHTTPDo(anonCtx, "GET", srv.URL+"/v1/version", "", ""); res.err != nil || res.code != http.StatusOK {
		t.Fatalf("anonymous route while JWKS hangs: code=%d err=%v elapsed=%v", res.code, res.err, res.elapsed)
	}

	secondCtx, cancelSecond := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancelSecond()
	secondRes := make(chan polarisHTTPResult, 1)
	go func() {
		secondRes <- polarisHTTPDo(secondCtx, "POST", srv.URL+"/v1/me", rotated, "")
	}()
	for i, ch := range []chan polarisHTTPResult{firstRes, secondRes} {
		select {
		case res := <-ch:
			if res.err != nil || res.code != http.StatusServiceUnavailable || !strings.Contains(res.body, `"data_unavailable"`) {
				t.Fatalf("request %d during JWKS hang: code=%d body=%q err=%v", i+1, res.code, res.body, res.err)
			}
		case <-time.After(6 * time.Second):
			t.Fatalf("request %d during JWKS hang was not bounded", i+1)
		}
	}

	restore()
	deadline := time.Now().Add(2 * time.Second)
	for {
		recoverCtx, cancelRecover := context.WithTimeout(context.Background(), 5*time.Second)
		res := polarisHTTPDo(recoverCtx, "POST", srv.URL+"/v1/me", rotated, "")
		cancelRecover()
		if res.err == nil && res.code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("protected request after JWKS recovery: code=%d body=%q err=%v", res.code, res.body, res.err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A blocked issuer discovery must not hold a lock across the network fetch: the first protected
// request times out with a retryable 503, concurrent protected requests fail fast with 503 instead
// of queueing behind it, and anonymous routes keep working.
func TestPolarisDiscoveryHangFailsFastWithoutStallingRoutes(t *testing.T) {
	op := newFakePolaris(t)
	h, _ := polarisTestServer(t, op)
	srv := httptest.NewServer(h)
	defer srv.Close()
	tok := op.accessToken(t, map[string]any{"sub": "subject-discovery-hang"})
	started, restore := op.hangDiscovery(t)

	firstCtx, cancelFirst := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancelFirst()
	first := make(chan polarisHTTPResult, 1)
	go func() {
		first <- polarisHTTPDo(firstCtx, "POST", srv.URL+"/v1/me", tok, "")
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("issuer discovery was never requested")
	}

	anonCtx, cancelAnon := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelAnon()
	if res := polarisHTTPDo(anonCtx, "GET", srv.URL+"/v1/version", "", ""); res.err != nil || res.code != http.StatusOK {
		t.Fatalf("anonymous route while discovery hangs: code=%d err=%v elapsed=%v", res.code, res.err, res.elapsed)
	}

	secondCtx, cancelSecond := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelSecond()
	second := polarisHTTPDo(secondCtx, "POST", srv.URL+"/v1/me", tok, "")
	if second.err != nil || second.code != http.StatusServiceUnavailable || !strings.Contains(second.body, `"data_unavailable"`) {
		t.Fatalf("concurrent protected request: code=%d body=%q err=%v (want prompt 503 data_unavailable)", second.code, second.body, second.err)
	}

	select {
	case res := <-first:
		if res.err != nil || res.code != http.StatusServiceUnavailable || !strings.Contains(res.body, `"data_unavailable"`) {
			t.Fatalf("first protected request: code=%d body=%q err=%v", res.code, res.body, res.err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("first protected request did not time out")
	}

	restore()
	recoverCtx, cancelRecover := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRecover()
	if res := polarisHTTPDo(recoverCtx, "POST", srv.URL+"/v1/me", tok, ""); res.err != nil || res.code != http.StatusOK {
		t.Fatalf("protected request after discovery recovery: code=%d body=%q err=%v", res.code, res.body, res.err)
	}
}
