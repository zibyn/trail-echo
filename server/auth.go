package main

// 身份与账户: accounts are bound to verified Polaris subjects (polaris.go). The old SMS login,
// Trail Echo tokens and sessions are disabled; only POST /v1/me provisions an account.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"trail-echo/server/api"
)

const usersSchema = `
CREATE TABLE IF NOT EXISTS users (
	id bigserial PRIMARY KEY,
	phone text UNIQUE, -- legacy phone login only; new Polaris accounts have none
	created_at timestamptz NOT NULL DEFAULT now(),
	nickname text,
	avatar text,
	polaris_issuer text,
	polaris_sub text
);
-- Legacy databases had phone NOT NULL and no Polaris identity columns.
ALTER TABLE users ALTER COLUMN phone DROP NOT NULL;
-- 昵称 (nickname.go); NULL only until fillNicknames, on the start that adds the column.
ALTER TABLE users ADD COLUMN IF NOT EXISTS nickname text;
-- 头像 (avatar.go): an image id, NULL for none.
ALTER TABLE users ADD COLUMN IF NOT EXISTS avatar text;
ALTER TABLE users ADD COLUMN IF NOT EXISTS polaris_issuer text;
ALTER TABLE users ADD COLUMN IF NOT EXISTS polaris_sub text;
-- 身份与账户: (issuer, sub) is all-or-nothing and unique when present.
DO $$ BEGIN
	IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'users_polaris_identity_pair' AND conrelid = 'users'::regclass) THEN
		ALTER TABLE users ADD CONSTRAINT users_polaris_identity_pair CHECK ((polaris_issuer IS NULL) = (polaris_sub IS NULL));
	END IF;
	IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'users_polaris_identity_key' AND conrelid = 'users'::regclass) THEN
		ALTER TABLE users ADD CONSTRAINT users_polaris_identity_key UNIQUE (polaris_issuer, polaris_sub);
	END IF;
END $$;
CREATE TABLE IF NOT EXISTS sessions (
	token_hash bytea PRIMARY KEY,
	user_id bigint NOT NULL REFERENCES users ON DELETE CASCADE,
	created_at timestamptz NOT NULL DEFAULT now()
);`

type user struct {
	id       int64
	nickname string
	avatar   *string
}

// userStore keeps Trail Echo accounts bound to Polaris identities; pgUsers in production, in memory in tests.
type userStore interface {
	// provision returns the account bound to (issuer, sub), creating one with a default nickname if none.
	// Repeated calls never change the profile.
	provision(ctx context.Context, issuer, sub string) (user, error)
	// byIdentity returns the account bound to (issuer, sub), if any.
	byIdentity(ctx context.Context, issuer, sub string) (user, bool, error)
	setNickname(ctx context.Context, id int64, name string) error
	// setAvatar sets id's 头像 (nil: none) and returns the one it had.
	setAvatar(ctx context.Context, id int64, avatar *string) (old *string, err error)
}

type pgUsers struct{ db *pgxpool.Pool }

func (p pgUsers) provision(ctx context.Context, issuer, sub string) (u user, err error) {
	err = pgx.BeginFunc(ctx, p.db, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `INSERT INTO users (polaris_issuer, polaris_sub, nickname) VALUES ($1, $2, $3)
			ON CONFLICT (polaris_issuer, polaris_sub) DO NOTHING RETURNING id, nickname, avatar`,
			issuer, sub, defaultNickname()).Scan(&u.id, &u.nickname, &u.avatar)
		if errors.Is(err, pgx.ErrNoRows) {
			err = tx.QueryRow(ctx, `SELECT id, nickname, avatar FROM users WHERE polaris_issuer = $1 AND polaris_sub = $2`,
				issuer, sub).Scan(&u.id, &u.nickname, &u.avatar)
		}
		return err
	})
	return u, err
}

func (p pgUsers) byIdentity(ctx context.Context, issuer, sub string) (u user, ok bool, err error) {
	err = p.db.QueryRow(ctx, `SELECT id, nickname, avatar FROM users WHERE polaris_issuer = $1 AND polaris_sub = $2`,
		issuer, sub).Scan(&u.id, &u.nickname, &u.avatar)
	if errors.Is(err, pgx.ErrNoRows) {
		return u, false, nil
	}
	return u, err == nil, err
}

func (p pgUsers) setNickname(ctx context.Context, id int64, name string) error {
	_, err := p.db.Exec(ctx, "UPDATE users SET nickname = $2 WHERE id = $1", id, name)
	return err
}

func (p pgUsers) setAvatar(ctx context.Context, id int64, avatar *string) (old *string, err error) {
	err = p.db.QueryRow(ctx, `UPDATE users u SET avatar = $2 FROM (SELECT avatar FROM users WHERE id = $1 FOR UPDATE) o
		WHERE u.id = $1 RETURNING o.avatar`, id, avatar).Scan(&old)
	return old, err
}

type accounts struct {
	auth  *polarisAuth
	users userStore
}

func newAccounts(auth *polarisAuth, users userStore) *accounts {
	return &accounts{auth: auth, users: users}
}

var (
	oldAuthDisabled = api.UnauthorizedJSONResponse{Error: api.ErrorCodeUnauthorized}
)

func (s *server) PostAuthCode(context.Context, api.PostAuthCodeRequestObject) (api.PostAuthCodeResponseObject, error) {
	return api.PostAuthCode401JSONResponse{UnauthorizedJSONResponse: oldAuthDisabled}, nil
}

func (s *server) PostAuthLogin(context.Context, api.PostAuthLoginRequestObject) (api.PostAuthLoginResponseObject, error) {
	return api.PostAuthLogin401JSONResponse{UnauthorizedJSONResponse: oldAuthDisabled}, nil
}

func (s *server) PostAuthLogout(context.Context, api.PostAuthLogoutRequestObject) (api.PostAuthLogoutResponseObject, error) {
	return api.PostAuthLogout401JSONResponse{UnauthorizedJSONResponse: oldAuthDisabled}, nil
}

func (s *server) PostMe(ctx context.Context, _ api.PostMeRequestObject) (api.PostMeResponseObject, error) {
	id := identityOf(ctx)
	u, err := s.accounts.users.provision(ctx, id.Issuer, id.Sub)
	if err != nil {
		return nil, err
	}
	return api.PostMe200JSONResponse(u.me()), nil
}

func (s *server) GetMe(ctx context.Context, _ api.GetMeRequestObject) (api.GetMeResponseObject, error) {
	u := userOf(ctx)
	return api.GetMe200JSONResponse(u.me()), nil
}

func (u user) me() api.Me {
	return api.Me{Id: u.id, Nickname: u.nickname, Avatar: u.avatar}
}

type userKey struct{}
type identityKey struct{}

// userOf is the caller on routes with security: bearerAuth.
func userOf(ctx context.Context) user {
	u, _ := ctx.Value(userKey{}).(user)
	return u
}

// identityOf is the verified Polaris identity on routes with security: bearerAuth.
func identityOf(ctx context.Context) polarisIdentity {
	id, _ := ctx.Value(identityKey{}).(polarisIdentity)
	return id
}

func writeUnauthorized(w http.ResponseWriter, challenge string) {
	w.Header().Set("WWW-Authenticate", challenge)
	writeJSON(w, http.StatusUnauthorized, api.Error{Error: api.ErrorCodeUnauthorized})
}

// bearer guards the routes the spec marks bearerAuth (the generated code flags them with
// BearerAuthScopes) and puts the verified Polaris identity and local account in the context;
// every other route passes untouched. Only POST /v1/me may pass without a local account.
func bearer(users userStore, auth *polarisAuth) api.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Context().Value(api.BearerAuthScopes) == nil {
				next.ServeHTTP(w, r)
				return
			}
			token, ok := bearerToken(r.Header.Get("Authorization"))
			if !ok {
				writeUnauthorized(w, "Bearer")
				return
			}
			if auth == nil {
				log.Printf("%s %s: %v", r.Method, r.URL.Path, errAuthUnavailable)
				writeJSON(w, http.StatusServiceUnavailable, api.Error{Error: api.ErrorCodeDataUnavailable})
				return
			}
			id, err := auth.verify(r.Context(), token)
			if err != nil {
				if errors.Is(err, errAuthUnavailable) {
					log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
					writeJSON(w, http.StatusServiceUnavailable, api.Error{Error: api.ErrorCodeDataUnavailable})
					return
				}
				writeUnauthorized(w, `Bearer error="invalid_token"`)
				return
			}
			if users == nil {
				writeUnauthorized(w, "Bearer")
				return
			}
			u, found, err := users.byIdentity(r.Context(), id.Issuer, id.Sub)
			if err != nil {
				log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
				writeJSON(w, http.StatusInternalServerError, api.Error{Error: api.ErrorCodeInternal})
				return
			}
			if !found && !(r.Method == http.MethodPost && r.URL.Path == "/v1/me") {
				writeUnauthorized(w, "Bearer")
				return
			}
			if found {
				id.UserID = u.id
			}
			ctx := context.WithValue(r.Context(), identityKey{}, id)
			if found {
				ctx = context.WithValue(ctx, userKey{}, u)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func bearerToken(header string) (string, bool) {
	scheme, raw, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	raw = strings.TrimSpace(raw)
	return raw, raw != ""
}

// aliyunSMS calls 号码认证 (Dypnsapi 2017-05-25) over its RPC API, signed with signature v1.
type aliyunSMS struct {
	endpoint           string // https://dypnsapi.aliyuncs.com
	keyID, secret      string
	signName, template string
	client             *http.Client
}

func (a *aliyunSMS) configured() bool {
	return a != nil && a.keyID != "" && a.secret != "" && a.signName != "" && a.template != ""
}

// call runs action and returns Aliyun's Code ("OK" on success), decoding the answer into out if given.
func (a *aliyunSMS) call(ctx context.Context, action string, params url.Values, out any) (string, error) {
	nonce := make([]byte, 16)
	rand.Read(nonce)
	q := url.Values{
		"Action": {action}, "Version": {"2017-05-25"}, "Format": {"JSON"}, "AccessKeyId": {a.keyID},
		"SignatureMethod": {"HMAC-SHA1"}, "SignatureVersion": {"1.0"}, "SignatureNonce": {fmt.Sprintf("%x", nonce)},
		"Timestamp": {time.Now().UTC().Format("2006-01-02T15:04:05Z")},
	}
	for k, v := range params {
		q[k] = v
	}
	q.Set("Signature", aliyunSign("POST", q, a.secret))
	r, err := http.NewRequestWithContext(ctx, "POST", a.endpoint, strings.NewReader(q.Encode()))
	if err != nil {
		return "", err
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := a.client.Do(r)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var body json.RawMessage
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		return "", fmt.Errorf("%s: %d %w", action, res.StatusCode, err)
	}
	var c struct{ Code string }
	json.Unmarshal(body, &c)
	if out != nil {
		json.Unmarshal(body, out)
	}
	return c.Code, nil
}

// aliyunSign is the RPC signature v1: HMAC-SHA1 over the method and the sorted, percent-encoded parameters.
func aliyunSign(method string, q url.Values, secret string) string {
	// url.Values.Encode sorts by key; Aliyun wants spaces as %20, not +.
	enc := func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }
	canon := strings.ReplaceAll(q.Encode(), "+", "%20")
	mac := hmac.New(sha1.New, []byte(secret+"&"))
	mac.Write([]byte(method + "&" + enc("/") + "&" + enc(canon)))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}
