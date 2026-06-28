// Command indexer runs the continuous deposit/withdrawal scanner for every
// configured chain. Each chain scans in its own goroutine.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/wmh/custodial-wallet/internal/app"
)

func main() {
	cfgPath := flag.String("config", "config.yaml", "path to config file")
	flag.Parse()

	a, err := app.Build(*cfgPath)
	if err != nil {
		log.Fatalf("build app: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var wg sync.WaitGroup
	for _, name := range a.Chains.Names() {
		wg.Add(1)
		go func(chain string) {
			defer wg.Done()
			if err := a.Indexer.Run(ctx, chain); err != nil && err != context.Canceled {
				log.Printf("[indexer] %s stopped: %v", chain, err)
			}
		}(name)
	}
	log.Printf("[indexer] running for chains: %v", a.Chains.Names())

	<-ctx.Done()
	log.Println("[indexer] shutting down")
	wg.Wait()

	_ = os.Stdout.Sync()
}
