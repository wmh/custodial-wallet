// Command migrate creates/updates the database schema and seeds default coins.
package main

import (
	"flag"
	"log"

	"github.com/wmh/custodial-wallet/internal/config"
	"github.com/wmh/custodial-wallet/internal/store"
)

func main() {
	cfgPath := flag.String("config", "config.yaml", "path to config file")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	db, err := store.Open(cfg.Database)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	if err := store.Migrate(db); err != nil {
		log.Fatalf("migrate: %v", err)
	}
	if err := store.SeedCoins(db); err != nil {
		log.Fatalf("seed: %v", err)
	}
	log.Println("migrate + seed complete")
}
