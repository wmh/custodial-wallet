package httpapi

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/wmh/custodial-wallet/internal/domain"
	"github.com/wmh/custodial-wallet/internal/port"
	"github.com/wmh/custodial-wallet/internal/store"
	"github.com/wmh/custodial-wallet/internal/wallet"
	"github.com/wmh/custodial-wallet/internal/withdraw"
)

// --- internal / ops ---

func (s *Server) handleCreateAccount(c *gin.Context) {
	var body struct {
		Name        string `json:"name"`
		Mode        string `json:"mode"` // "live" (default) or "test"
		CallbackURL string `json:"callback_url"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Name == "" {
		abort(c, http.StatusBadRequest, "name required")
		return
	}
	apiKey, secret, id, err := s.accounts.Create(c.Request.Context(), body.Name, body.Mode, body.CallbackURL)
	if err != nil {
		abort(c, http.StatusBadRequest, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"account_id": id,
		"api_key":    apiKey,
		"api_secret": secret, // shown once
	})
}

func (s *Server) handleChains(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"chains": s.indexer.ChainInfos()})
}

func (s *Server) handleHead(c *gin.Context) {
	chain := c.Query("chain")
	if chain == "" {
		abort(c, http.StatusBadRequest, "chain required")
		return
	}
	head, err := s.indexer.Head(c.Request.Context(), chain)
	if err != nil {
		abort(c, http.StatusBadRequest, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"chain": chain, "head": head})
}

func (s *Server) handleRescanBlock(c *gin.Context) {
	var body struct {
		Chain     string `json:"chain"`
		Number    uint64 `json:"number"`
		Reconcile bool   `json:"reconcile"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		abort(c, http.StatusBadRequest, "invalid body")
		return
	}
	if err := s.indexer.RescanBlock(c.Request.Context(), body.Chain, body.Number, body.Reconcile); err != nil {
		abort(c, http.StatusBadRequest, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "chain": body.Chain, "block": body.Number, "reconcile": body.Reconcile})
}

func (s *Server) handleRescanTx(c *gin.Context) {
	var body struct {
		Chain     string `json:"chain"`
		TxHash    string `json:"tx_hash"`
		Reconcile bool   `json:"reconcile"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		abort(c, http.StatusBadRequest, "invalid body")
		return
	}
	if err := s.indexer.RescanTx(c.Request.Context(), body.Chain, body.TxHash, body.Reconcile); err != nil {
		abort(c, http.StatusBadRequest, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "chain": body.Chain, "tx_hash": body.TxHash, "reconcile": body.Reconcile})
}

// handleIngestDeposit lets an external (other-language) scanner report a deposit
// through the same ledger write-path as the in-process indexer.
func (s *Server) handleIngestDeposit(c *gin.Context) {
	var body struct {
		Chain       string `json:"chain"`
		Coin        string `json:"coin"`
		BlockNumber uint64 `json:"block_number"`
		TxHash      string `json:"tx_hash"`
		LogIndex    uint   `json:"log_index"`
		From        string `json:"from"`
		To          string `json:"to"`
		AmountBase  string `json:"amount_base"`
		Confirmations uint64 `json:"confirmations"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		abort(c, http.StatusBadRequest, "invalid body")
		return
	}
	ev := port.DepositEvent{
		Chain: body.Chain, Coin: body.Coin, BlockNumber: body.BlockNumber,
		TxHash: body.TxHash, LogIndex: body.LogIndex, From: body.From, To: body.To,
		AmountBase: body.AmountBase,
	}
	if err := s.indexer.Ingestor().RecordDeposit(c.Request.Context(), ev); err != nil {
		abort(c, http.StatusInternalServerError, err.Error())
		return
	}
	if body.Confirmations > 0 {
		_ = s.indexer.Ingestor().UpdateConfirmations(c.Request.Context(), body.Chain, body.TxHash, body.LogIndex, body.Confirmations)
	}
	c.JSON(http.StatusOK, gin.H{"status": "recorded"})
}

func (s *Server) handleIngestConfirmation(c *gin.Context) {
	var body struct {
		Chain         string `json:"chain"`
		TxHash        string `json:"tx_hash"`
		LogIndex      uint   `json:"log_index"`
		Confirmations uint64 `json:"confirmations"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		abort(c, http.StatusBadRequest, "invalid body")
		return
	}
	if err := s.indexer.Ingestor().UpdateConfirmations(c.Request.Context(), body.Chain, body.TxHash, body.LogIndex, body.Confirmations); err != nil {
		abort(c, http.StatusInternalServerError, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "updated"})
}

// --- integrator API ---

func (s *Server) handleCreateAddress(c *gin.Context) {
	var body struct {
		Chain string `json:"chain"`
		Type  string `json:"type"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Chain == "" {
		abort(c, http.StatusBadRequest, "chain required")
		return
	}
	addr, err := s.wallet.CreateAddress(c.Request.Context(), accountID(c), body.Chain, domain.AddressType(body.Type))
	if err != nil {
		abort(c, http.StatusBadRequest, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"id": addr.ID, "chain": addr.Chain, "address": addr.Address, "type": addr.Type,
	})
}

func (s *Server) handleListAddresses(c *gin.Context) {
	addrs, err := s.wallet.ListAddresses(c.Request.Context(), accountID(c))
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

func (s *Server) handleCreateWithdrawal(c *gin.Context) {
	var body struct {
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
	if body.ClientWithdrawID == "" || body.Chain == "" || body.Coin == "" || body.To == "" || body.Amount == "" {
		abort(c, http.StatusBadRequest, "client_withdraw_id, chain, coin, to, amount required")
		return
	}
	w, err := s.withdraws.Create(c.Request.Context(), accountID(c), withdraw.Request{
		ClientWithdrawID: body.ClientWithdrawID, Chain: body.Chain, Coin: body.Coin,
		From: body.From, To: body.To, Amount: body.Amount,
	})
	if err != nil {
		// The withdrawal row may still exist (failed); return what we have.
		abort(c, http.StatusBadRequest, err.Error())
		return
	}
	c.JSON(http.StatusOK, s.withdrawalJSON(c, w))
}

func (s *Server) handleGetWithdrawal(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		abort(c, http.StatusBadRequest, "invalid id")
		return
	}
	w, err := s.withdraws.Get(c.Request.Context(), accountID(c), id)
	if err != nil {
		abort(c, http.StatusNotFound, "withdrawal not found")
		return
	}
	c.JSON(http.StatusOK, s.withdrawalJSON(c, w))
}

func (s *Server) handleListDeposits(c *gin.Context) {
	deps, err := s.wallet.ListDeposits(c.Request.Context(), accountID(c), wallet.DepositFilter{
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

func (s *Server) handleBalances(c *gin.Context) {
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

// --- helpers ---

func (s *Server) withdrawalJSON(c *gin.Context, w store.Withdrawal) gin.H {
	out := gin.H{
		"id": w.ID, "client_withdraw_id": w.ClientWithdrawID, "chain": w.Chain, "coin": w.Coin,
		"from": w.FromAddr, "to": w.ToAddr,
		"amount": s.human(c, w.Chain, w.Coin, w.Amount), "amount_base": w.Amount,
		"sign_method": w.SignMethod, "status": w.Status, "tx_hash": w.TxHash,
		"error_reason": w.ErrorReason,
	}
	// On-chain settlement details parsed by the indexer (fee in native coin).
	if tx, ok := s.withdraws.Transaction(c.Request.Context(), w.ID); ok {
		out["nonce"] = tx.Nonce
		out["gas_used"] = tx.GasUsed
		out["block_number"] = tx.BlockNumber
		out["confirmations"] = tx.Confirmations
		out["fee_paid_base"] = tx.FeePaid
		out["fee_paid"] = s.nativeHuman(c, w.Chain, tx.FeePaid)
		out["tx_status"] = tx.Status
	}
	return out
}

// nativeHuman renders a native-coin base amount (e.g. gas fee in wei) as human.
func (s *Server) nativeHuman(c *gin.Context, chain, base string) string {
	if base == "" {
		return "0"
	}
	coin, err := s.coins.Native(c.Request.Context(), chain)
	if err != nil {
		return base
	}
	return store.BaseToHuman(base, coin.Decimals)
}

func (s *Server) human(c *gin.Context, chain, symbol, base string) string {
	coin, err := s.coins.Get(c.Request.Context(), chain, symbol)
	if err != nil {
		return base
	}
	return store.BaseToHuman(base, coin.Decimals)
}
