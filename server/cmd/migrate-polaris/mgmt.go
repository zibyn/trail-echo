package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// mgmtClient speaks to Polaris Management API with a temporary M2M application's
// client_credentials token (users:write). It never logs tokens or response bodies.
type mgmtClient struct {
	issuer, id, secret string
	http               *http.Client
	token              string
}

func newMgmtClient(cfg config) *mgmtClient {
	return &mgmtClient{issuer: strings.TrimRight(cfg.issuer, "/"), id: cfg.mgmtID, secret: cfg.mgmtSecret,
		http: &http.Client{Timeout: 15 * time.Second}}
}

func (c *mgmtClient) authenticate(ctx context.Context) error {
	form := url.Values{"grant_type": {"client_credentials"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.issuer+"/token", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.SetBasicAuth(c.id, c.secret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
		return errors.New("management token request failed")
	}
	var body struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&body); err != nil || strings.TrimSpace(body.AccessToken) == "" {
		return errors.New("management token response lacked access_token")
	}
	c.token = body.AccessToken
	return nil
}

// createUser sends only identifier and returns HTTP status and the sub from a 200 or 409.
func (c *mgmtClient) createUser(ctx context.Context, identifier string) (int, string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		if c.token == "" {
			if err := c.authenticate(ctx); err != nil {
				return 0, "", err
			}
		}
		body, _ := json.Marshal(map[string]string{"identifier": identifier})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.issuer+"/v1/management/users", strings.NewReader(string(body)))
		if err != nil {
			return 0, "", err
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Content-Type", "application/json")
		res, err := c.http.Do(req)
		if err != nil {
			return 0, "", err
		}
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		res.Body.Close()
		if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
			c.token = ""
			continue
		}
		sub := ""
		if res.StatusCode == http.StatusOK || res.StatusCode == http.StatusConflict {
			var out struct {
				Sub string `json:"sub"`
			}
			if json.Unmarshal(raw, &out) == nil {
				sub = strings.TrimSpace(out.Sub)
			}
		}
		return res.StatusCode, sub, nil
	}
	return http.StatusUnauthorized, "", nil
}
