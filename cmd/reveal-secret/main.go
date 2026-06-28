// Command reveal-secret is an operator-only tool that decrypts and prints the
// HMAC api_secret(s) stored for accounts. Secrets are shown once at creation;
// this recovers them using the configured WALLET_KEK (the same key the server
// uses to verify request signatures).
//
// SECURITY: prints plaintext secrets. Run only on a trusted operator machine.
package main

import (
	"flag"
	"fmt"
	"log"

	"github.com/wmh/custodial-wallet/internal/config"
	"github.com/wmh/custodial-wallet/internal/crypto"
	"github.com/wmh/custodial-wallet/internal/store"
)

func main() {
	cfgPath := flag.String("config", "config.yaml", "path to config file")
	apiKey := flag.String("api-key", "", "reveal only this api key (default: all accounts)")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	db, err := store.Open(cfg.Database)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	enc, err := crypto.NewAESGCM(cfg.Crypto.KEKHex)
	if err != nil {
		log.Fatalf("init key encryptor: %v", err)
	}

	q := db
	if *apiKey != "" {
		q = q.Where("api_key = ?", *apiKey)
	}
	var accounts []store.Account
	if err := q.Order("id").Find(&accounts).Error; err != nil {
		log.Fatalf("query accounts: %v", err)
	}

	for _, a := range accounts {
		// Policy gate: only test/demo accounts may have their secret revealed.
		// (Live secrets remain KEK-encrypted so the server can verify HMACs, but
		// operators are not allowed to recover them here.)
		if a.Mode != store.AccountModeTest {
			fmt.Printf("#%d %-24s api_key=%s  [mode=%s — secret not revealable; only 'test' accounts can be revealed]\n",
				a.ID, a.Name, a.APIKey, a.Mode)
			continue
		}
		secret, err := enc.Decrypt(a.APISecretEnc, a.APISecretNonce)
		if err != nil {
			fmt.Printf("#%d %-24s api_key=%s  [decrypt failed: %v]\n", a.ID, a.Name, a.APIKey, err)
			continue
		}
		fmt.Printf("#%d %-24s api_key=%s  api_secret=%s\n", a.ID, a.Name, a.APIKey, string(secret))
	}
}
