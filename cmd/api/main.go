// Command api serves the integrator and internal/ops HTTP API.
package main

import (
	"flag"
	"log"

	"github.com/wmh/custodial-wallet/internal/app"
	"github.com/wmh/custodial-wallet/internal/httpapi"
)

func main() {
	cfgPath := flag.String("config", "config.yaml", "path to config file")
	flag.Parse()

	a, err := app.Build(*cfgPath)
	if err != nil {
		log.Fatalf("build app: %v", err)
	}

	srv := httpapi.NewServer(a.Accounts, a.Wallet, a.Withdraw, a.Coins, a.Indexer, a.Ingest, a.Concentration, a.Webhook)
	addr := a.Config.Server.APIAddr
	log.Printf("[api] listening on %s (chains: %v)", addr, a.Chains.Names())
	if err := srv.Router().Run(addr); err != nil {
		log.Fatalf("server: %v", err)
	}
}
