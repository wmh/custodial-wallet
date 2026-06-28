// Package webhook delivers signed event callbacks to integrators. It implements
// port.Notifier: services fire-and-forget events; delivery happens asynchronously
// with retries and is recorded in webhook_deliveries for audit. The body is
// HMAC-SHA256 signed with the account's secret (same secret used for request
// signing) so the integrator can verify authenticity.
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/wmh/custodial-wallet/internal/account"
	"github.com/wmh/custodial-wallet/internal/port"
	"github.com/wmh/custodial-wallet/internal/store"
	"gorm.io/gorm"
)

const (
	maxAttempts = 3
	httpTimeout = 8 * time.Second
)

type Service struct {
	db       *gorm.DB
	accounts *account.Service
	client   *http.Client
}

func NewService(db *gorm.DB, accounts *account.Service) *Service {
	return &Service{db: db, accounts: accounts, client: &http.Client{Timeout: httpTimeout}}
}

var _ port.Notifier = (*Service)(nil)

// ListDeliveries returns recent webhook delivery records for an account.
func (s *Service) ListDeliveries(ctx context.Context, accountID uint64) ([]store.WebhookDelivery, error) {
	var out []store.WebhookDelivery
	err := s.db.WithContext(ctx).Where("account_id = ?", accountID).
		Order("id desc").Limit(200).Find(&out).Error
	return out, err
}

// Notify enqueues an event for asynchronous delivery (non-blocking).
func (s *Service) Notify(ev port.WebhookEvent) {
	go s.deliver(ev)
}

func (s *Service) deliver(ev port.WebhookEvent) {
	ctx := context.Background()
	url, secret, ok := s.accounts.Webhook(ctx, ev.AccountID)
	if !ok {
		return // no callback configured for this account
	}

	body, _ := json.Marshal(map[string]any{
		"type":      ev.Type,
		"ref_type":  ev.RefType,
		"ref_id":    ev.RefID,
		"payload":   ev.Payload,
		"timestamp": time.Now().Unix(),
	})
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	sig := hex.EncodeToString(mac.Sum(nil))

	rec := store.WebhookDelivery{
		AccountID: ev.AccountID, EventType: ev.Type, RefType: ev.RefType, RefID: ev.RefID, URL: url,
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		rec.Attempts = attempt
		code, err := s.post(ctx, url, body, ts, sig)
		rec.StatusCode = code
		if err == nil && code >= 200 && code < 300 {
			rec.Success = true
			rec.Error = ""
			break
		}
		if err != nil {
			rec.Error = err.Error()
		} else {
			rec.Error = fmt.Sprintf("http %d", code)
		}
		if attempt < maxAttempts {
			time.Sleep(time.Duration(attempt) * time.Second) // linear backoff
		}
	}
	if !rec.Success {
		log.Printf("[webhook] %s acct=%d ref=%s#%d failed after %d attempts: %s",
			ev.Type, ev.AccountID, ev.RefType, ev.RefID, rec.Attempts, rec.Error)
	}
	s.db.WithContext(ctx).Create(&rec)
}

func (s *Service) post(ctx context.Context, url string, body []byte, ts, sig string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Timestamp", ts)
	req.Header.Set("X-Signature", sig)
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}
