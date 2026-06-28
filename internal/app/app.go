// Package app wires together the configuration, database, ports and services
// shared by the api and indexer binaries, so both build the same object graph.
package app

import (
	"fmt"

	"github.com/wmh/custodial-wallet/internal/account"
	"github.com/wmh/custodial-wallet/internal/chainreg"
	"github.com/wmh/custodial-wallet/internal/coins"
	"github.com/wmh/custodial-wallet/internal/concentration"
	"github.com/wmh/custodial-wallet/internal/config"
	"github.com/wmh/custodial-wallet/internal/crypto"
	"github.com/wmh/custodial-wallet/internal/indexer"
	"github.com/wmh/custodial-wallet/internal/ingest"
	"github.com/wmh/custodial-wallet/internal/risk"
	"github.com/wmh/custodial-wallet/internal/signer"
	"github.com/wmh/custodial-wallet/internal/store"
	"github.com/wmh/custodial-wallet/internal/wallet"
	"github.com/wmh/custodial-wallet/internal/webhook"
	"github.com/wmh/custodial-wallet/internal/withdraw"
	"gorm.io/gorm"
)

// App holds the constructed services.
type App struct {
	Config   *config.Config
	DB       *gorm.DB
	Chains   *chainreg.Registry
	Accounts *account.Service
	Coins    *coins.Service
	Wallet   *wallet.Service
	Withdraw      *withdraw.Service
	Indexer       *indexer.Service
	Ingest        *ingest.Service
	Concentration *concentration.Service
	Webhook       *webhook.Service
}

// Build constructs the full object graph from a config file path.
func Build(cfgPath string) (*App, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, err
	}
	db, err := store.Open(cfg.Database)
	if err != nil {
		return nil, err
	}
	enc, err := crypto.NewAESGCM(cfg.Crypto.KEKHex)
	if err != nil {
		return nil, fmt.Errorf("init key encryptor: %w", err)
	}
	chains, err := chainreg.Build(cfg.Chains)
	if err != nil {
		return nil, err
	}

	sgn := signer.NewLocalSigner(db, enc)
	coinSvc := coins.NewService(db)
	accountSvc := account.NewService(db, enc)
	walletSvc := wallet.NewService(db, sgn, chains)
	riskEng := risk.NewRuleEngine(db) // per-coin single + daily withdrawal caps
	withdrawSvc := withdraw.NewService(db, chains, sgn, riskEng, coinSvc)
	ingestSvc := ingest.NewService(db, chains)
	indexerSvc := indexer.NewService(db, chains, walletSvc, coinSvc, ingestSvc)
	concentrationSvc := concentration.NewService(db, chains, sgn, coinSvc)
	indexerSvc.SetAdvancer(concentrationSvc) // indexer loop drives concentration state machine

	// Webhook callbacks to integrators.
	webhookSvc := webhook.NewService(db, accountSvc)
	ingestSvc.SetNotifier(webhookSvc)
	withdrawSvc.SetNotifier(webhookSvc)
	indexerSvc.SetNotifier(webhookSvc)

	return &App{
		Config: cfg, DB: db, Chains: chains,
		Accounts: accountSvc, Coins: coinSvc, Wallet: walletSvc,
		Withdraw: withdrawSvc, Indexer: indexerSvc, Ingest: ingestSvc,
		Concentration: concentrationSvc, Webhook: webhookSvc,
	}, nil
}
