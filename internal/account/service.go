// Package account manages integrating-party API credentials. Secrets are
// generated server-side and stored KEK-encrypted so the API can reproduce the
// HMAC used for request signing.
package account

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/wmh/custodial-wallet/internal/crypto"
	"github.com/wmh/custodial-wallet/internal/store"
	"gorm.io/gorm"
)

type Service struct {
	db  *gorm.DB
	enc crypto.KeyEncryptor
}

func NewService(db *gorm.DB, enc crypto.KeyEncryptor) *Service {
	return &Service{db: db, enc: enc}
}

// Create provisions a new account, returning the api key and the plaintext
// secret (shown once; only the encrypted form is persisted). mode is "live"
// (default; secret never revealable) or "test" (secret recoverable by operators).
func (s *Service) Create(ctx context.Context, name, mode, callbackURL string) (apiKey, secret string, accountID uint64, err error) {
	if mode == "" {
		mode = store.AccountModeLive
	}
	if mode != store.AccountModeLive && mode != store.AccountModeTest {
		return "", "", 0, fmt.Errorf("invalid mode %q (want live or test)", mode)
	}
	apiKey = "ak_" + randHex(16)
	secret = randHex(32)
	cipherHex, nonceHex, err := s.enc.Encrypt([]byte(secret))
	if err != nil {
		return "", "", 0, err
	}
	acc := store.Account{
		Name:           name,
		APIKey:         apiKey,
		APISecretEnc:   cipherHex,
		APISecretNonce: nonceHex,
		Mode:           mode,
		CallbackURL:    callbackURL,
		Status:         "active",
	}
	if err := s.db.WithContext(ctx).Create(&acc).Error; err != nil {
		return "", "", 0, fmt.Errorf("create account: %w", err)
	}
	return apiKey, secret, acc.ID, nil
}

// List returns all accounts (for the internal admin console).
func (s *Service) List(ctx context.Context) ([]store.Account, error) {
	var out []store.Account
	err := s.db.WithContext(ctx).Order("id").Find(&out).Error
	return out, err
}

// SetCallback updates an account's webhook callback URL.
func (s *Service) SetCallback(ctx context.Context, accountID uint64, url string) error {
	return s.db.WithContext(ctx).Model(&store.Account{}).
		Where("id = ?", accountID).Update("callback_url", url).Error
}

// Webhook returns the account's callback URL and decrypted signing secret.
func (s *Service) Webhook(ctx context.Context, accountID uint64) (url, secret string, ok bool) {
	var acc store.Account
	if err := s.db.WithContext(ctx).First(&acc, accountID).Error; err != nil {
		return "", "", false
	}
	if acc.CallbackURL == "" {
		return "", "", false
	}
	plain, err := s.enc.Decrypt(acc.APISecretEnc, acc.APISecretNonce)
	if err != nil {
		return "", "", false
	}
	return acc.CallbackURL, string(plain), true
}

// Authenticate returns the account and its decrypted HMAC secret for an api key.
func (s *Service) Authenticate(ctx context.Context, apiKey string) (store.Account, string, error) {
	var acc store.Account
	err := s.db.WithContext(ctx).Where("api_key = ?", apiKey).First(&acc).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return store.Account{}, "", errors.New("unknown api key")
	}
	if err != nil {
		return store.Account{}, "", err
	}
	if acc.Status != "active" {
		return store.Account{}, "", errors.New("account not active")
	}
	secret, err := s.enc.Decrypt(acc.APISecretEnc, acc.APISecretNonce)
	if err != nil {
		return store.Account{}, "", fmt.Errorf("decrypt secret: %w", err)
	}
	return acc, string(secret), nil
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
