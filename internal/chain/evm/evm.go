// Package evm implements port.Chain for EVM chains via go-ethereum's ethclient.
// It handles native ETH and ERC20 transfers, EIP-1559 fees, and block/tx
// scanning for the indexer.
package evm

import (
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/wmh/custodial-wallet/internal/port"
)

// transferTopic is keccak256("Transfer(address,uint256)").
var transferTopic = common.HexToHash("0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef")

// erc20TransferSelector is the 4-byte selector of transfer(address,uint256).
var erc20TransferSelector = []byte{0xa9, 0x05, 0x9c, 0xbb}

// defaultERC20Gas is used when on-chain gas estimation fails (e.g. the from
// address has no token balance yet at build time).
const defaultERC20Gas = 100_000

// Chain is an EVM port.Chain implementation.
type Chain struct {
	name    string
	client  *ethclient.Client
	chainID *big.Int
	signer  types.Signer
}

var _ port.Chain = (*Chain)(nil)

// New dials the RPC endpoint and returns a Chain.
func New(name, rpc string, chainID int64) (*Chain, error) {
	client, err := ethclient.Dial(rpc)
	if err != nil {
		return nil, fmt.Errorf("dial %s rpc: %w", name, err)
	}
	cid := big.NewInt(chainID)
	return &Chain{
		name:    name,
		client:  client,
		chainID: cid,
		signer:  types.LatestSignerForChainID(cid),
	}, nil
}

func (c *Chain) Name() string { return c.name }

// BuildTransfer fills nonce, gas and EIP-1559 fees and returns an unsigned tx.
func (c *Chain) BuildTransfer(ctx context.Context, req port.TransferRequest) (port.UnsignedTx, error) {
	from := common.HexToAddress(req.From)
	var nonce uint64
	if req.Nonce != nil {
		nonce = *req.Nonce // RBF: reuse the stuck tx's nonce
	} else {
		n, err := c.client.PendingNonceAt(ctx, from)
		if err != nil {
			return nil, fmt.Errorf("pending nonce: %w", err)
		}
		nonce = n
	}
	p, err := c.txParams(ctx, req)
	if err != nil {
		return nil, err
	}
	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   c.chainID,
		Nonce:     nonce,
		GasTipCap: p.tipCap,
		GasFeeCap: p.feeCap,
		Gas:       p.gas,
		To:        &p.to,
		Value:     p.value,
		Data:      p.data,
	})
	return &unsignedTx{tx: tx, signer: c.signer, from: req.From}, nil
}

// EstimateTransferFee returns the worst-case gas fee (gas * feeCap) in wei for a
// transfer, used to size native sweeps and ERC20 gas funding.
func (c *Chain) EstimateTransferFee(ctx context.Context, req port.TransferRequest) (*big.Int, error) {
	p, err := c.txParams(ctx, req)
	if err != nil {
		return nil, err
	}
	return new(big.Int).Mul(new(big.Int).SetUint64(p.gas), p.feeCap), nil
}

type txParamsResult struct {
	to             common.Address
	value          *big.Int
	data           []byte
	tipCap, feeCap *big.Int
	gas            uint64
}

// txParams computes destination, value, calldata, EIP-1559 fees and gas for a
// transfer (shared by BuildTransfer and EstimateTransferFee).
func (c *Chain) txParams(ctx context.Context, req port.TransferRequest) (txParamsResult, error) {
	from := common.HexToAddress(req.From)
	tipCap, err := c.client.SuggestGasTipCap(ctx)
	if err != nil {
		return txParamsResult{}, fmt.Errorf("suggest tip: %w", err)
	}
	head, err := c.client.HeaderByNumber(ctx, nil)
	if err != nil {
		return txParamsResult{}, fmt.Errorf("head: %w", err)
	}
	// feeCap = 2*baseFee + tip, the standard headroom for one base-fee bump.
	feeCap := new(big.Int).Add(new(big.Int).Mul(head.BaseFee, big.NewInt(2)), tipCap)

	// RBF floors: a replacement tx must raise both caps above the stuck tx.
	if req.MinGasTipCap != nil && tipCap.Cmp(req.MinGasTipCap) < 0 {
		tipCap = req.MinGasTipCap
	}
	if req.MinGasFeeCap != nil && feeCap.Cmp(req.MinGasFeeCap) < 0 {
		feeCap = req.MinGasFeeCap
	}

	p := txParamsResult{tipCap: tipCap, feeCap: feeCap}
	if req.Contract == "" {
		p.to = common.HexToAddress(req.To)
		p.value = req.AmountBase
		p.gas = 21000
	} else {
		p.to = common.HexToAddress(req.Contract)
		p.value = big.NewInt(0)
		p.data = encodeERC20Transfer(common.HexToAddress(req.To), req.AmountBase)
		est, err := c.client.EstimateGas(ctx, ethereum.CallMsg{From: from, To: &p.to, Data: p.data})
		if err != nil {
			p.gas = defaultERC20Gas
		} else {
			p.gas = est + est/5 // +20% headroom
		}
	}
	return p, nil
}

// Broadcast attaches the sender signature and submits the tx.
func (c *Chain) Broadcast(ctx context.Context, utx port.UnsignedTx, sigs map[string][]byte) (string, error) {
	ev, ok := utx.(*unsignedTx)
	if !ok {
		return "", fmt.Errorf("unexpected UnsignedTx type %T", utx)
	}
	sig, ok := sigs[ev.from]
	if !ok {
		return "", fmt.Errorf("missing signature for sender %s", ev.from)
	}
	signed, err := ev.tx.WithSignature(c.signer, sig)
	if err != nil {
		return "", fmt.Errorf("attach signature: %w", err)
	}
	if err := c.client.SendTransaction(ctx, signed); err != nil {
		return "", fmt.Errorf("broadcast: %w", err)
	}
	return signed.Hash().Hex(), nil
}

func (c *Chain) LatestBlock(ctx context.Context) (uint64, error) {
	return c.client.BlockNumber(ctx)
}

// BlockHeader returns a block's hash and parent hash.
func (c *Chain) BlockHeader(ctx context.Context, number uint64) (string, string, error) {
	h, err := c.client.HeaderByNumber(ctx, new(big.Int).SetUint64(number))
	if err != nil {
		return "", "", err
	}
	return h.Hash().Hex(), h.ParentHash.Hex(), nil
}

// ScanBlock returns native + ERC20 transfers in a block whose recipient is in watch.
func (c *Chain) ScanBlock(ctx context.Context, number uint64, watch []string) ([]port.Transfer, error) {
	set := addrSet(watch)
	if len(set) == 0 {
		return nil, nil
	}
	var out []port.Transfer

	// Native transfers: iterate block transactions.
	block, err := c.client.BlockByNumber(ctx, new(big.Int).SetUint64(number))
	if err != nil {
		return nil, fmt.Errorf("block %d: %w", number, err)
	}
	for _, tx := range block.Transactions() {
		out = appendNativeTransfer(out, tx, c.signer, set, number)
	}

	// ERC20 transfers: one getLogs over the block filtered by the Transfer topic.
	bn := new(big.Int).SetUint64(number)
	logs, err := c.client.FilterLogs(ctx, ethereum.FilterQuery{
		FromBlock: bn, ToBlock: bn, Topics: [][]common.Hash{{transferTopic}},
	})
	if err != nil {
		return nil, fmt.Errorf("filter logs %d: %w", number, err)
	}
	for _, lg := range logs {
		if t, ok := erc20TransferFromLog(lg, set); ok {
			out = append(out, t)
		}
	}
	return out, nil
}

// ScanTx returns transfers within a single tx (filtered by watch) plus its
// confirmation status.
func (c *Chain) ScanTx(ctx context.Context, txHash string, watch []string) ([]port.Transfer, port.TxConfirmation, error) {
	set := addrSet(watch)
	hash := common.HexToHash(txHash)

	receipt, err := c.client.TransactionReceipt(ctx, hash)
	if err == ethereum.NotFound {
		return nil, port.TxConfirmation{Found: false}, nil
	}
	if err != nil {
		return nil, port.TxConfirmation{}, fmt.Errorf("receipt: %w", err)
	}
	conf := c.confirmationFromReceipt(ctx, receipt)

	var out []port.Transfer
	if len(set) > 0 {
		tx, _, err := c.client.TransactionByHash(ctx, hash)
		if err == nil {
			out = appendNativeTransfer(out, tx, c.signer, set, conf.BlockNumber)
		}
		for _, lg := range receipt.Logs {
			if lg == nil || len(lg.Topics) == 0 || lg.Topics[0] != transferTopic {
				continue
			}
			if t, ok := erc20TransferFromLog(*lg, set); ok {
				out = append(out, t)
			}
		}
	}
	return out, conf, nil
}

func (c *Chain) TxStatus(ctx context.Context, txHash string) (port.TxConfirmation, error) {
	receipt, err := c.client.TransactionReceipt(ctx, common.HexToHash(txHash))
	if err == ethereum.NotFound {
		return port.TxConfirmation{Found: false}, nil
	}
	if err != nil {
		return port.TxConfirmation{}, err
	}
	return c.confirmationFromReceipt(ctx, receipt), nil
}

// confirmationFromReceipt builds a TxConfirmation including the gas fee actually
// paid (gasUsed * effectiveGasPrice). Reverted txs still consume gas, so Fee is
// populated regardless of Success.
func (c *Chain) confirmationFromReceipt(ctx context.Context, receipt *types.Receipt) port.TxConfirmation {
	fee := new(big.Int)
	gasPrice := receipt.EffectiveGasPrice
	if gasPrice == nil || gasPrice.Sign() == 0 {
		// Fallback for clients that don't populate EffectiveGasPrice.
		if tx, _, err := c.client.TransactionByHash(ctx, receipt.TxHash); err == nil {
			gasPrice = tx.GasPrice()
		}
	}
	if gasPrice != nil {
		fee.Mul(new(big.Int).SetUint64(receipt.GasUsed), gasPrice)
	}
	return port.TxConfirmation{
		Found:       true,
		Success:     receipt.Status == types.ReceiptStatusSuccessful,
		BlockNumber: receipt.BlockNumber.Uint64(),
		GasUsed:     receipt.GasUsed,
		Fee:         fee,
	}
}

// ValidateAddress reports whether address is a valid EVM hex address.
func (c *Chain) ValidateAddress(address string) bool {
	return common.IsHexAddress(address)
}

// NativeBalance reads the on-chain ETH balance (wei).
func (c *Chain) NativeBalance(ctx context.Context, address string) (*big.Int, error) {
	return c.client.BalanceAt(ctx, common.HexToAddress(address), nil)
}

// balanceOfSelector is the 4-byte selector of balanceOf(address).
var balanceOfSelector = []byte{0x70, 0xa0, 0x82, 0x31}

// TokenBalance reads the on-chain ERC20 balance of contract for address.
func (c *Chain) TokenBalance(ctx context.Context, address, contract string) (*big.Int, error) {
	to := common.HexToAddress(contract)
	data := append(append([]byte{}, balanceOfSelector...), common.LeftPadBytes(common.HexToAddress(address).Bytes(), 32)...)
	out, err := c.client.CallContract(ctx, ethereum.CallMsg{To: &to, Data: data}, nil)
	if err != nil {
		return nil, fmt.Errorf("balanceOf: %w", err)
	}
	return new(big.Int).SetBytes(out), nil
}

// --- helpers ---

func appendNativeTransfer(out []port.Transfer, tx *types.Transaction, signer types.Signer, set map[common.Address]bool, blockNumber uint64) []port.Transfer {
	if tx.To() == nil || tx.Value().Sign() <= 0 || !set[*tx.To()] {
		return out
	}
	from := ""
	if f, err := types.Sender(signer, tx); err == nil {
		from = f.Hex()
	}
	return append(out, port.Transfer{
		TxHash:      tx.Hash().Hex(),
		LogIndex:    0,
		BlockNumber: blockNumber,
		From:        from,
		To:          tx.To().Hex(),
		Contract:    "",
		AmountBase:  new(big.Int).Set(tx.Value()),
	})
}

func erc20TransferFromLog(lg types.Log, set map[common.Address]bool) (port.Transfer, bool) {
	if len(lg.Topics) != 3 || lg.Topics[0] != transferTopic {
		return port.Transfer{}, false
	}
	to := common.BytesToAddress(lg.Topics[2].Bytes())
	if !set[to] {
		return port.Transfer{}, false
	}
	from := common.BytesToAddress(lg.Topics[1].Bytes())
	return port.Transfer{
		TxHash:      lg.TxHash.Hex(),
		LogIndex:    lg.Index,
		BlockNumber: lg.BlockNumber,
		From:        from.Hex(),
		To:          to.Hex(),
		Contract:    lg.Address.Hex(),
		AmountBase:  new(big.Int).SetBytes(lg.Data),
	}, true
}

func encodeERC20Transfer(to common.Address, amount *big.Int) []byte {
	data := make([]byte, 0, 4+32+32)
	data = append(data, erc20TransferSelector...)
	data = append(data, common.LeftPadBytes(to.Bytes(), 32)...)
	data = append(data, common.LeftPadBytes(amount.Bytes(), 32)...)
	return data
}

func addrSet(watch []string) map[common.Address]bool {
	set := make(map[common.Address]bool, len(watch))
	for _, a := range watch {
		set[common.HexToAddress(a)] = true
	}
	return set
}
