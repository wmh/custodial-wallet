package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/wmh/custodial-wallet/internal/account"
	"github.com/wmh/custodial-wallet/internal/crypto"
	"github.com/wmh/custodial-wallet/internal/port"
	"github.com/wmh/custodial-wallet/internal/store"
	"gorm.io/gorm"
)

// Delivers a signed event to the account's callback URL; the receiver can verify
// the HMAC signature with its secret and the body carries the event fields.
func TestWebhookDeliverySigned(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	// Pin to one connection so the async deliver() goroutine shares the same
	// in-memory database as the test.
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	if err := db.AutoMigrate(&store.Account{}, &store.WebhookDelivery{}); err != nil {
		t.Fatal(err)
	}
	enc, _ := crypto.NewAESGCM("00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff")
	accs := account.NewService(db, enc)

	type received struct {
		sig  string
		body []byte
	}
	got := make(chan received, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- received{sig: r.Header.Get("X-Signature"), body: b}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	_, secret, accID, err := accs.Create(context.Background(), "wh", "test", srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	wh := NewService(db, accs)
	wh.Notify(port.WebhookEvent{
		Type: "deposit.confirmed", AccountID: accID, RefType: "deposit", RefID: 7,
		Payload: map[string]any{"coin": "ETH", "amount_base": "1000000000000000000"},
	})

	var rec received
	select {
	case rec = <-got:
	case <-time.After(3 * time.Second):
		t.Fatal("webhook not delivered")
	}

	// Signature verifies with the account's secret.
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(rec.body)
	if want := hex.EncodeToString(mac.Sum(nil)); !hmac.Equal([]byte(want), []byte(rec.sig)) {
		t.Fatalf("signature mismatch: header=%s want=%s", rec.sig, want)
	}

	var payload map[string]any
	if err := json.Unmarshal(rec.body, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["type"] != "deposit.confirmed" || payload["ref_id"].(float64) != 7 {
		t.Fatalf("unexpected payload: %v", payload)
	}

	// A success delivery is recorded (written after the POST returns; poll for it).
	var d store.WebhookDelivery
	for i := 0; i < 50; i++ {
		if err := db.Where("account_id = ?", accID).First(&d).Error; err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !d.Success || d.StatusCode != 200 {
		t.Fatalf("delivery success=%v code=%d", d.Success, d.StatusCode)
	}
}
