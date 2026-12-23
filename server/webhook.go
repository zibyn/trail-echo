package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	stdwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"

	"trail-echo/server/api"
)

// maxWebhookBody limits the raw Polaris event body verified before any JSON parsing.
const maxWebhookBody = 64 << 10

// polarisWebhook verifies Polaris event deliveries with POLARIS_WEBHOOK_SECRET.
// A "whsec_" key is base64 after the prefix, as Polaris signs. Other keys are accepted as raw
// bytes (Polaris's sign) and, when also valid base64, as the Standard Webhooks base64 key.
type polarisWebhook struct {
	verifiers []*stdwebhooks.Webhook
	err       error
}

func newPolarisWebhook(secret string) *polarisWebhook {
	wh := &polarisWebhook{}
	if strings.HasPrefix(secret, "whsec_") {
		v, err := stdwebhooks.NewWebhook(secret)
		if err != nil {
			wh.err = err
			return wh
		}
		wh.verifiers = []*stdwebhooks.Webhook{v}
		return wh
	}
	raw, err := stdwebhooks.NewWebhookRaw([]byte(secret))
	if err != nil {
		wh.err = err
		return wh
	}
	wh.verifiers = append(wh.verifiers, raw)
	if b64, err := stdwebhooks.NewWebhook(secret); err == nil {
		wh.verifiers = append(wh.verifiers, b64)
	}
	return wh
}

func (w *polarisWebhook) verifyBody(body []byte, headers http.Header) error {
	var last error
	for _, v := range w.verifiers {
		if err := v.Verify(body, headers); err == nil {
			return nil
		} else {
			last = err
		}
	}
	if last == nil {
		last = stdwebhooks.ErrNoMatchingSignature
	}
	return last
}

func (s *server) PostPolarisWebhook(ctx context.Context, _ api.PostPolarisWebhookRequestObject) (api.PostPolarisWebhookResponseObject, error) {
	unavailable := api.PostPolarisWebhook503JSONResponse{DataUnavailableJSONResponse: api.DataUnavailableJSONResponse{Error: api.ErrorCodeDataUnavailable}}
	invalid := api.PostPolarisWebhook400JSONResponse{Error: api.ErrorCodeInvalidRequest}
	unauthorized := api.PostPolarisWebhook401JSONResponse{UnauthorizedJSONResponse: api.UnauthorizedJSONResponse{Error: api.ErrorCodeUnauthorized}}
	if s.accounts == nil || s.accounts.auth == nil || s.cloud == nil {
		return unavailable, nil
	}
	wh := s.accounts.webhook
	if wh == nil {
		if secret := os.Getenv("POLARIS_WEBHOOK_SECRET"); secret != "" {
			wh = newPolarisWebhook(secret)
		}
	}
	if wh == nil || wh.err != nil || len(wh.verifiers) == 0 {
		return unavailable, nil
	}
	r := requestOf(ctx)
	if r == nil {
		return invalid, nil
	}
	body, err := io.ReadAll(r.Body)
	if err != nil || len(body) == 0 || len(body) > maxWebhookBody {
		return invalid, nil
	}
	if err := wh.verifyBody(body, r.Header); err != nil {
		return unauthorized, nil
	}
	var ev struct {
		Type      string `json:"type"`
		Timestamp string `json:"timestamp"`
		Data      struct {
			Sub string `json:"sub"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return invalid, nil
	}
	// Signed events we don't handle are accepted without touching anything.
	if ev.Type != "user.deleted" {
		return api.PostPolarisWebhook204Response{}, nil
	}
	if strings.TrimSpace(ev.Data.Sub) == "" {
		return invalid, nil
	}
	deletedAt, err := time.Parse(time.RFC3339, ev.Timestamp)
	if err != nil {
		return invalid, nil
	}
	eventID := strings.TrimSpace(r.Header.Get(stdwebhooks.HeaderWebhookID))
	if eventID == "" {
		return unauthorized, nil
	}
	if err := s.processPolarisDeleted(ctx, eventID, s.accounts.auth.issuer, ev.Data.Sub, deletedAt); err != nil {
		log.Printf("polaris webhook user.deleted: %v", err)
		return unavailable, nil
	}
	return api.PostPolarisWebhook204Response{}, nil
}

// processPolarisDeleted runs the same cleanup as DELETE /v1/me, idempotent by event id and subject.
// Cleanup is committed before media removal; a failed file removal keeps its identifiers and event
// state so a retry removes only the remaining files and never a newly opened account.
func (s *server) processPolarisDeleted(ctx context.Context, eventID, issuer, sub string, deletedAt time.Time) error {
	var userID int64
	var media []pendingMedia
	duplicate := false
	err := pgx.BeginFunc(ctx, s.cloud.db, func(tx pgx.Tx) error {
		if err := lockSubject(ctx, tx, issuer, sub); err != nil {
			return err
		}
		var cleanedAt, processedAt *time.Time
		err := tx.QueryRow(ctx, `INSERT INTO polaris_webhook_events (event_id, issuer, sub) VALUES ($1, $2, $3)
			ON CONFLICT (event_id, issuer, sub) DO UPDATE SET event_id = EXCLUDED.event_id
			RETURNING cleaned_at, processed_at`, eventID, issuer, sub).Scan(&cleanedAt, &processedAt)
		if err != nil {
			return err
		}
		if processedAt != nil {
			duplicate = true
			return nil
		}
		if cleanedAt == nil {
			userID, media, err = deleteSubjectLockedTx(ctx, tx, issuer, sub, deletedAt)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE polaris_webhook_events SET cleaned_at = now()
				WHERE event_id = $1 AND issuer = $2 AND sub = $3`, eventID, issuer, sub); err != nil {
				return err
			}
		} else {
			// Cleanup already committed (another replica or before a crash): resolve the subject's
			// current account so a retry still cuts its sockets where possible.
			err := tx.QueryRow(ctx, `SELECT id FROM users WHERE polaris_issuer = $1 AND polaris_sub = $2`, issuer, sub).Scan(&userID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if errors.Is(err, pgx.ErrNoRows) {
				userID = 0
			}
			rows, err := tx.Query(ctx, `SELECT kind, id FROM pending_media_deletions WHERE issuer = $1 AND sub = $2 ORDER BY kind, id`, issuer, sub)
			if err != nil {
				return err
			}
			media, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (m pendingMedia, err error) {
				err = r.Scan(&m.Kind, &m.ID)
				return m, err
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil || duplicate {
		return err
	}
	s.disconnectUser(userID)
	if err := s.removeMedia(ctx, issuer, sub, media); err != nil {
		return err
	}
	_, err = s.cloud.db.Exec(ctx, `UPDATE polaris_webhook_events SET processed_at = now()
		WHERE event_id = $1 AND issuer = $2 AND sub = $3`, eventID, issuer, sub)
	return err
}
