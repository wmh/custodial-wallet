// Package httpapi exposes the integrator-facing API (HMAC-signed) and the
// internal/ops API (account provisioning, rescans, scanner ingestion).
package httpapi

import (
	"github.com/gin-gonic/gin"
	"github.com/wmh/custodial-wallet/internal/account"
	"github.com/wmh/custodial-wallet/internal/coins"
	"github.com/wmh/custodial-wallet/internal/concentration"
	"github.com/wmh/custodial-wallet/internal/indexer"
	"github.com/wmh/custodial-wallet/internal/ingest"
	"github.com/wmh/custodial-wallet/internal/wallet"
	"github.com/wmh/custodial-wallet/internal/webhook"
	"github.com/wmh/custodial-wallet/internal/withdraw"
)

// Server wires the API handlers to their services.
type Server struct {
	accounts      *account.Service
	wallet        *wallet.Service
	withdraws     *withdraw.Service
	coins         *coins.Service
	indexer       *indexer.Service
	ingest        *ingest.Service
	concentration *concentration.Service
	webhook       *webhook.Service
}

func NewServer(
	accounts *account.Service,
	wallet *wallet.Service,
	withdraws *withdraw.Service,
	coins *coins.Service,
	idx *indexer.Service,
	ing *ingest.Service,
	conc *concentration.Service,
	wh *webhook.Service,
) *Server {
	return &Server{accounts: accounts, wallet: wallet, withdraws: withdraws, coins: coins, indexer: idx, ingest: ing, concentration: conc, webhook: wh}
}

// Router builds the gin engine with all routes registered.
func (s *Server) Router() *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())

	r.GET("/healthz", func(c *gin.Context) { c.JSON(200, gin.H{"status": "ok"}) })

	// Internal ops console (unauthenticated; localhost-only in production).
	s.registerAdmin(r)

	// Internal / ops API — bind to localhost in production; no HMAC.
	internal := r.Group("/internal/v1")
	{
		internal.POST("/accounts", s.handleCreateAccount)
		internal.GET("/chains", s.handleChains)
		internal.GET("/head", s.handleHead)
		internal.POST("/rescan/block", s.handleRescanBlock)
		internal.POST("/rescan/tx", s.handleRescanTx)
		internal.POST("/ingest/deposit", s.handleIngestDeposit)
		internal.POST("/ingest/confirmation", s.handleIngestConfirmation)
	}

	// Integrator API — HMAC-signed.
	api := r.Group("/api/v1", s.authMiddleware())
	{
		api.POST("/addresses", s.handleCreateAddress)
		api.GET("/addresses", s.handleListAddresses)
		api.POST("/withdrawals", s.handleCreateWithdrawal)
		api.GET("/withdrawals/:id", s.handleGetWithdrawal)
		api.GET("/deposits", s.handleListDeposits)
		api.GET("/balances", s.handleBalances)
	}
	return r
}
