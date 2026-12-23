package main

// Polaris access tokens are the only credentials the API accepts: the Trail Echo native public
// client receives an at+jwt for this API from the trusted issuer. The Go SDK verifies signature,
// issuer, audience, typ and expiry; we additionally require our native client_id and a user sid.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	polaris "github.com/zibyn/polaris/sdk/go"
)

// polarisFetchTimeout bounds the issuer discovery and JWKS fetches so a blackholed issuer
// cannot keep protected requests waiting.
const polarisFetchTimeout = 3 * time.Second

var polarisHTTPClient = &http.Client{Timeout: polarisFetchTimeout}

var (
	errAuthUnavailable = errors.New("polaris unavailable")
	errInvalidToken    = errors.New("invalid access token")
)

// polarisIdentity is the verified caller; UserID is the local Trail Echo account when one is bound.
type polarisIdentity struct {
	Issuer string
	Sub    string
	Sid    string
	Exp    time.Time
	UserID int64
}

type polarisAuth struct {
	issuer, audience, clientID string
	mu                         sync.Mutex
	verifier                   *polaris.Verifier
	discovering                bool
}

func newPolarisAuth(issuer, audience, clientID string) (*polarisAuth, error) {
	issuer, audience, clientID = strings.TrimSpace(issuer), strings.TrimSpace(audience), strings.TrimSpace(clientID)
	if issuer == "" || audience == "" || clientID == "" {
		return nil, errors.New("POLARIS_ISSUER, POLARIS_AUDIENCE and POLARIS_CLIENT_ID are required")
	}
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("invalid POLARIS_ISSUER %q", issuer)
	}
	loopback := u.Hostname() == "localhost"
	if ip := net.ParseIP(u.Hostname()); ip != nil && ip.IsLoopback() {
		loopback = true
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return nil, fmt.Errorf("POLARIS_ISSUER %q must be https", issuer)
	}
	return &polarisAuth{issuer: issuer, audience: audience, clientID: clientID}, nil
}

func (a *polarisAuth) verify(ctx context.Context, raw string) (polarisIdentity, error) {
	v, err := a.verifierFor(ctx)
	if err != nil {
		return polarisIdentity{}, err
	}
	verifyCtx, cancel := context.WithTimeout(ctx, polarisFetchTimeout)
	defer cancel()
	claims, err := v.VerifyAccessToken(verifyCtx, raw)
	if err != nil {
		if verifierUnavailable(err) {
			return polarisIdentity{}, fmt.Errorf("%w: %v", errAuthUnavailable, err)
		}
		return polarisIdentity{}, errInvalidToken
	}
	if claims.ClientID != a.clientID || strings.TrimSpace(claims.Sub) == "" {
		return polarisIdentity{}, errInvalidToken
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return polarisIdentity{}, errInvalidToken
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return polarisIdentity{}, errInvalidToken
	}
	var extra struct {
		Sid string `json:"sid"`
		Exp int64  `json:"exp"`
	}
	if err := json.Unmarshal(payload, &extra); err != nil || extra.Exp <= 0 || strings.TrimSpace(extra.Sid) == "" {
		return polarisIdentity{}, errInvalidToken
	}
	return polarisIdentity{Issuer: a.issuer, Sub: claims.Sub, Sid: extra.Sid, Exp: time.Unix(extra.Exp, 0)}, nil
}

// verifierFor returns the cached verifier, or builds one from a bounded discovery fetch.
// The mutex only guards the fields: network I/O happens unlocked, and concurrent callers fail
// fast with errAuthUnavailable instead of queueing behind the single in-flight discovery.
func (a *polarisAuth) verifierFor(ctx context.Context) (*polaris.Verifier, error) {
	a.mu.Lock()
	if a.verifier != nil {
		v := a.verifier
		a.mu.Unlock()
		return v, nil
	}
	if a.discovering {
		a.mu.Unlock()
		return nil, fmt.Errorf("%w: discovery in progress", errAuthUnavailable)
	}
	a.discovering = true
	a.mu.Unlock()
	fetchCtx, cancel := context.WithTimeout(ctx, polarisFetchTimeout)
	defer cancel()
	v, err := polaris.NewVerifier(oidc.ClientContext(fetchCtx, polarisHTTPClient), a.issuer, a.audience)
	a.mu.Lock()
	a.discovering = false
	if err == nil {
		a.verifier = v
	}
	a.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errAuthUnavailable, err)
	}
	return v, nil
}

// go-oidc does not expose a typed error for a failed JWKS fetch; it wraps the fetch failure
// in "fetching keys" from RemoteKeySet.verify.
func verifierUnavailable(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "fetching keys") || strings.Contains(msg, "get keys failed")
}
