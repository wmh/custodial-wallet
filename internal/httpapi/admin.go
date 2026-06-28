package httpapi

import (
	_ "embed"
	"math/big"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/wmh/custodial-wallet/internal/domain"
	"github.com/wmh/custodial-wallet/internal/store"
	"github.com/wmh/custodial-wallet/internal/wallet"
	"github.com/wmh/custodial-wallet/internal/withdraw"
)

//go:embed admin.html
var adminHTML []byte

// registerAdmin mounts the internal ops console and its account-id-scoped API.
// These routes are unauthenticated by design and must be bound to localhost /
// an internal network in production (same trust level as the other /internal
// routes). The console drives them so operators never handle HMAC secrets.
func (s *Server) registerAdmin(r *gin.Engine) {
	r.GET("/admin", func(c *gin.Context) {
		c.Data(http.StatusOK, "text/html; charset=utf-8", adminHTML)
	})

	g := r.Group("/internal/v1/admin")
	{
		g.GET("/accounts", s.adminListAccounts)
		g.POST("/addresses", s.adminCreateAddress)
		g.GET("/addresses", s.adminListAddresses)
		g.GET("/balances", s.adminBalances)
		g.GET("/onchain-balance", s.adminOnChainBalance)
		g.GET("/ledger", s.adminLedger)
		g.GET("/deposits", s.adminListDeposits)
		g.POST("/withdrawals", s.adminCreateWithdrawal)
		g.GET("/withdrawals", s.adminListWithdrawals)
		g.GET("/withdrawals/stuck", s.adminListStuck)
		g.POST("/withdrawals/bump", s.adminBumpWithdrawal)
		g.POST("/adjust", s.adminAdjust)
		g.POST("/concentration", s.adminConcentrate)
		g.POST("/concentration/advance", s.adminConcentrateAdvance)
		g.GET("/concentrations", s.adminListConcentrations)
		g.GET("/coins", s.adminListCoins)
		g.POST("/coins", s.adminUpsertCoin)
		g.POST("/accounts/callback", s.adminSetCallback)
		g.GET("/webhooks", s.adminListWebhooks)
	}
}

func (s *Server) adminSetCallback(c *gin.Context) {
	var body struct {
		AccountID   uint64 `json:"account_id"`
		CallbackURL string `json:"callback_url"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.AccountID == 0 {
		abort(c, http.StatusBadRequest, "account_id required")
		return
	}
	if err := s.accounts.SetCallback(c.Request.Context(), body.AccountID, body.CallbackURL); err != nil {
		abort(c, http.StatusInternalServerError, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "account_id": body.AccountID, "callback_url": body.CallbackURL})
}

func (s *Server) adminListWebhooks(c *gin.Context) {
	id, ok := queryAccountID(c)
	if !ok {
		return
	}
	ds, err := s.webhook.ListDeliveries(c.Request.Context(), id)
	if err != nil {
		abort(c, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]gin.H, 0, len(ds))
	for _, d := range ds {
		out = append(out, gin.H{
			"id": d.ID, "event_type": d.EventType, "ref_type": d.RefType, "ref_id": d.RefID,
			"url": d.URL, "attempts": d.Attempts, "status_code": d.StatusCode,
			"success": d.Success, "error": d.Error, "created_at": d.CreatedAt,
		})
	}
	c.JSON(http.StatusOK, gin.H{"webhooks": out})
}

func (s *Server) adminListCoins(c *gin.Context) {
	cs, err := s.coins.List(c.Request.Context(), c.Query("chain"))
	if err != nil {
		abort(c, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]gin.H, 0, len(cs))
	for _, coin := range cs {
		out = append(out, gin.H{
			"id": coin.ID, "chain": coin.Chain, "symbol": coin.Symbol,
			"contract_address": coin.ContractAddress, "decimals": coin.Decimals,
			"can_deposit": coin.CanDeposit, "can_withdraw": coin.CanWithdraw,
			"min_concentration": coin.MinConcentration,
			"max_withdraw":      coin.MaxWithdraw, "max_withdraw_daily": coin.MaxWithdrawDaily,
			"native": coin.ContractAddress == "",
		})
	}
	c.JSON(http.StatusOK, gin.H{"coins": out})
}

// adminUpsertCoin adds or updates a coin (e.g. a new ERC20 token). The scanner
// then auto-detects transfers of that contract to watched addresses.
func (s *Server) adminUpsertCoin(c *gin.Context) {
	var body struct {
		Chain            string `json:"chain"`
		Symbol           string `json:"symbol"`
		ContractAddress  string `json:"contract_address"`
		Decimals         uint8  `json:"decimals"`
		CanDeposit       *bool  `json:"can_deposit"`
		CanWithdraw      *bool  `json:"can_withdraw"`
		MinConcentration string `json:"min_concentration"`
		MaxWithdraw      string `json:"max_withdraw"`
		MaxWithdrawDaily string `json:"max_withdraw_daily"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Chain == "" || body.Symbol == "" {
		abort(c, http.StatusBadRequest, "chain and symbol required")
		return
	}
	canDeposit, canWithdraw := true, true
	if body.CanDeposit != nil {
		canDeposit = *body.CanDeposit
	}
	if body.CanWithdraw != nil {
		canWithdraw = *body.CanWithdraw
	}
	coin, err := s.coins.Upsert(c.Request.Context(), store.Coin{
		Chain: body.Chain, Symbol: body.Symbol, ContractAddress: body.ContractAddress,
		Decimals: body.Decimals, CanDeposit: canDeposit, CanWithdraw: canWithdraw,
		MinConcentration: body.MinConcentration,
		MaxWithdraw:      body.MaxWithdraw, MaxWithdrawDaily: body.MaxWithdrawDaily,
	})
	if err != nil {
		abort(c, http.StatusBadRequest, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "id": coin.ID, "chain": coin.Chain, "symbol": coin.Symbol})
}

// adminConcentrate sweeps one deposit address (if address given) or every
// eligible deposit address of the account into its hot wallet.
func (s *Server) adminConcentrate(c *gin.Context) {
	var body struct {
		AccountID uint64 `json:"account_id"`
		Chain     string `json:"chain"`
		Coin      string `json:"coin"`
		Address   string `json:"address"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.AccountID == 0 || body.Chain == "" || body.Coin == "" {
		abort(c, http.StatusBadRequest, "account_id, chain, coin required")
		return
	}
	ctx := c.Request.Context()
	if body.Address != "" {
		conc, err := s.concentration.Sweep(ctx, body.AccountID, body.Chain, body.Coin, body.Address)
		if err != nil {
			abort(c, http.StatusBadRequest, err.Error())
			return
		}
		c.JSON(http.StatusOK, gin.H{"started": 1, "concentrations": []gin.H{concentrationJSON(conc)}})
		return
	}
	started, err := s.concentration.SweepEligible(ctx, body.AccountID, body.Chain, body.Coin)
	if err != nil {
		abort(c, http.StatusBadRequest, err.Error())
		return
	}
	out := make([]gin.H, 0, len(started))
	for _, conc := range started {
		out = append(out, concentrationJSON(conc))
	}
	c.JSON(http.StatusOK, gin.H{"started": len(started), "concentrations": out})
}

// adminConcentrateAdvance manually progresses unfinished concentrations (for when
// the continuous indexer isn't running).
func (s *Server) adminConcentrateAdvance(c *gin.Context) {
	var body struct {
		Chain string `json:"chain"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Chain == "" {
		abort(c, http.StatusBadRequest, "chain required")
		return
	}
	ctx := c.Request.Context()
	head, err := s.indexer.Head(ctx, body.Chain)
	if err != nil {
		abort(c, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.concentration.Advance(ctx, body.Chain, head); err != nil {
		abort(c, http.StatusBadRequest, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "advanced", "chain": body.Chain, "head": head})
}

func (s *Server) adminListConcentrations(c *gin.Context) {
	id, ok := queryAccountID(c)
	if !ok {
		return
	}
	cs, err := s.concentration.List(c.Request.Context(), id)
	if err != nil {
		abort(c, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]gin.H, 0, len(cs))
	for _, conc := range cs {
		out = append(out, concentrationJSON(conc))
	}
	c.JSON(http.StatusOK, gin.H{"concentrations": out})
}

func concentrationJSON(c store.Concentration) gin.H {
	return gin.H{
		"id": c.ID, "chain": c.Chain, "coin": c.Coin, "from": c.FromAddr, "to": c.ToAddr,
		"amount_base": c.Amount, "status": c.Status, "gas_wallet": c.GasWallet,
		"gas_fund_tx": c.GasFundTx, "sweep_tx": c.SweepTx, "error_reason": c.ErrorReason,
	}
}

// adminAdjust handles operator corrections: either void a wrongly-credited
// deposit (auto-reverses its credit) or apply a signed balance correction.
func (s *Server) adminAdjust(c *gin.Context) {
	var body struct {
		VoidDepositID uint64 `json:"void_deposit_id"`
		Address       string `json:"address"`
		Chain         string `json:"chain"`
		Coin          string `json:"coin"`
		DeltaAmount   string `json:"delta_amount"` // signed, base units
		Operator      string `json:"operator"`
		Note          string `json:"note"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		abort(c, http.StatusBadRequest, "invalid body")
		return
	}
	if body.Operator == "" {
		abort(c, http.StatusBadRequest, "operator required")
		return
	}
	ctx := c.Request.Context()

	if body.VoidDepositID > 0 {
		if err := s.ingest.VoidDeposit(ctx, body.VoidDepositID, body.Operator, body.Note); err != nil {
			abort(c, http.StatusBadRequest, err.Error())
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "voided", "deposit_id": body.VoidDepositID})
		return
	}

	if body.Address == "" || body.Chain == "" || body.Coin == "" || body.DeltaAmount == "" {
		abort(c, http.StatusBadRequest, "address, chain, coin, delta_amount required (or void_deposit_id)")
		return
	}
	delta, ok := new(big.Int).SetString(body.DeltaAmount, 10)
	if !ok {
		abort(c, http.StatusBadRequest, "delta_amount must be a base-unit integer")
		return
	}
	if err := s.ingest.AdjustBalance(ctx, body.Address, body.Chain, body.Coin, delta, body.Operator, body.Note); err != nil {
		abort(c, http.StatusBadRequest, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "adjusted", "address": body.Address, "delta": body.DeltaAmount})
}

func (s *Server) adminListAccounts(c *gin.Context) {
	accs, err := s.accounts.List(c.Request.Context())
	if err != nil {
		abort(c, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]gin.H, 0, len(accs))
	for _, a := range accs {
		out = append(out, gin.H{
			"id": a.ID, "name": a.Name, "api_key": a.APIKey, "mode": a.Mode,
			"status": a.Status, "created_at": a.CreatedAt,
		})
	}
	c.JSON(http.StatusOK, gin.H{"accounts": out})
}

func (s *Server) adminCreateAddress(c *gin.Context) {
	var body struct {
		AccountID uint64 `json:"account_id"`
		Chain     string `json:"chain"`
		Type      string `json:"type"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.AccountID == 0 || body.Chain == "" {
		abort(c, http.StatusBadRequest, "account_id and chain required")
		return
	}
	addr, err := s.wallet.CreateAddress(c.Request.Context(), body.AccountID, body.Chain, domain.AddressType(body.Type))
	if err != nil {
		abort(c, http.StatusBadRequest, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": addr.ID, "chain": addr.Chain, "address": addr.Address, "type": addr.Type})
}

func (s *Server) adminListAddresses(c *gin.Context) {
	id, ok := queryAccountID(c)
	if !ok {
		return
	}
	addrs, err := s.wallet.ListAddresses(c.Request.Context(), id)
	if err != nil {
		abort(c, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]gin.H, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, gin.H{"id": a.ID, "chain": a.Chain, "address": a.Address, "type": a.Type})
	}
	c.JSON(http.StatusOK, gin.H{"addresses": out})
}

func (s *Server) adminBalances(c *gin.Context) {
	address := c.Query("address")
	if address == "" {
		abort(c, http.StatusBadRequest, "address required")
		return
	}
	bals, err := s.wallet.Balances(c.Request.Context(), address)
	if err != nil {
		abort(c, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]gin.H, 0, len(bals))
	for _, b := range bals {
		out = append(out, gin.H{
			"coin": b.Coin, "chain": b.Chain,
			"amount": s.human(c, b.Chain, b.Coin, b.Amount), "amount_base": b.Amount,
			"locked": s.human(c, b.Chain, b.Coin, b.LockedAmount), "locked_base": b.LockedAmount,
		})
	}
	c.JSON(http.StatusOK, gin.H{"address": address, "balances": out})
}

// adminOnChainBalance reads the live on-chain balance and compares it with the
// ledger balance (helps spot drift).
func (s *Server) adminOnChainBalance(c *gin.Context) {
	chain, address, symbol := c.Query("chain"), c.Query("address"), c.Query("coin")
	if chain == "" || address == "" || symbol == "" {
		abort(c, http.StatusBadRequest, "chain, address, coin required")
		return
	}
	ctx := c.Request.Context()
	coin, err := s.coins.Get(ctx, chain, symbol)
	if err != nil {
		abort(c, http.StatusBadRequest, err.Error())
		return
	}
	onchain, err := s.indexer.OnChainBalance(ctx, chain, address, coin.ContractAddress)
	if err != nil {
		abort(c, http.StatusBadRequest, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"chain": chain, "address": address, "coin": symbol,
		"onchain_base": onchain.String(),
		"onchain":      store.BaseToHuman(onchain.String(), coin.Decimals),
	})
}

func (s *Server) adminLedger(c *gin.Context) {
	address := c.Query("address")
	if address == "" {
		abort(c, http.StatusBadRequest, "address required")
		return
	}
	entries, err := s.wallet.LedgerEntries(c.Request.Context(), address)
	if err != nil {
		abort(c, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]gin.H, 0, len(entries))
	for _, e := range entries {
		out = append(out, gin.H{
			"id": e.ID, "coin": e.Coin, "reason": e.Reason,
			"delta_amount": e.DeltaAmount, "delta_locked": e.DeltaLocked,
			"amount_after": e.AmountAfter, "locked_after": e.LockedAfter,
			"ref_type": e.RefType, "ref_id": e.RefID, "tx_hash": e.TxHash,
			"created_at": e.CreatedAt,
		})
	}
	c.JSON(http.StatusOK, gin.H{"address": address, "entries": out})
}

func (s *Server) adminListDeposits(c *gin.Context) {
	id, ok := queryAccountID(c)
	if !ok {
		return
	}
	deps, err := s.wallet.ListDeposits(c.Request.Context(), id, wallet.DepositFilter{
		Coin: c.Query("coin"), Address: c.Query("address"), Status: c.Query("status"),
	})
	if err != nil {
		abort(c, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]gin.H, 0, len(deps))
	for _, d := range deps {
		out = append(out, gin.H{
			"id": d.ID, "chain": d.Chain, "coin": d.Coin, "tx_hash": d.TxHash,
			"block_number": d.BlockNumber, "from": d.FromAddr, "to": d.ToAddr,
			"amount": s.human(c, d.Chain, d.Coin, d.Amount), "amount_base": d.Amount,
			"confirmations": d.Confirmations, "status": d.Status,
		})
	}
	c.JSON(http.StatusOK, gin.H{"deposits": out})
}

func (s *Server) adminListWithdrawals(c *gin.Context) {
	id, ok := queryAccountID(c)
	if !ok {
		return
	}
	ws, err := s.withdraws.List(c.Request.Context(), id)
	if err != nil {
		abort(c, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]gin.H, 0, len(ws))
	for _, w := range ws {
		out = append(out, s.withdrawalJSON(c, w))
	}
	c.JSON(http.StatusOK, gin.H{"withdrawals": out})
}

// stuckThreshold is the blocks-since-broadcast after which a sent withdrawal is
// considered stuck (candidate for a fee bump).
const stuckThreshold = 25

func (s *Server) adminListStuck(c *gin.Context) {
	chain := c.Query("chain")
	if chain == "" {
		abort(c, http.StatusBadRequest, "chain required")
		return
	}
	ctx := c.Request.Context()
	head, err := s.indexer.Head(ctx, chain)
	if err != nil {
		abort(c, http.StatusBadRequest, err.Error())
		return
	}
	ws, err := s.withdraws.ListStuck(ctx, chain, head, stuckThreshold)
	if err != nil {
		abort(c, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]gin.H, 0, len(ws))
	for _, w := range ws {
		out = append(out, s.withdrawalJSON(c, w))
	}
	c.JSON(http.StatusOK, gin.H{"head": head, "threshold": stuckThreshold, "stuck": out})
}

func (s *Server) adminBumpWithdrawal(c *gin.Context) {
	var body struct {
		AccountID    uint64 `json:"account_id"`
		WithdrawalID uint64 `json:"withdrawal_id"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.AccountID == 0 || body.WithdrawalID == 0 {
		abort(c, http.StatusBadRequest, "account_id and withdrawal_id required")
		return
	}
	w, err := s.withdraws.Bump(c.Request.Context(), body.AccountID, body.WithdrawalID)
	if err != nil {
		abort(c, http.StatusBadRequest, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "bumped", "id": w.ID, "tx_hash": w.TxHash})
}

func (s *Server) adminCreateWithdrawal(c *gin.Context) {
	var body struct {
		AccountID        uint64 `json:"account_id"`
		ClientWithdrawID string `json:"client_withdraw_id"`
		Chain            string `json:"chain"`
		Coin             string `json:"coin"`
		From             string `json:"from"`
		To               string `json:"to"`
		Amount           string `json:"amount"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		abort(c, http.StatusBadRequest, "invalid body")
		return
	}
	if body.AccountID == 0 || body.ClientWithdrawID == "" || body.Chain == "" || body.Coin == "" || body.To == "" || body.Amount == "" {
		abort(c, http.StatusBadRequest, "account_id, client_withdraw_id, chain, coin, to, amount required")
		return
	}
	w, err := s.withdraws.Create(c.Request.Context(), body.AccountID, withdraw.Request{
		ClientWithdrawID: body.ClientWithdrawID, Chain: body.Chain, Coin: body.Coin,
		From: body.From, To: body.To, Amount: body.Amount,
	})
	if err != nil {
		abort(c, http.StatusBadRequest, err.Error())
		return
	}
	c.JSON(http.StatusOK, s.withdrawalJSON(c, w))
}

func queryAccountID(c *gin.Context) (uint64, bool) {
	id, err := strconv.ParseUint(c.Query("account_id"), 10, 64)
	if err != nil || id == 0 {
		abort(c, http.StatusBadRequest, "account_id required")
		return 0, false
	}
	return id, true
}
