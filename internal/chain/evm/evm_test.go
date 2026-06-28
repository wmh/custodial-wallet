package evm

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestEncodeERC20Transfer(t *testing.T) {
	to := common.HexToAddress("0x1111111111111111111111111111111111111111")
	amount := big.NewInt(1500000) // 1.5 USDC (6 decimals)
	data := encodeERC20Transfer(to, amount)

	if len(data) != 4+32+32 {
		t.Fatalf("expected 68 bytes, got %d", len(data))
	}
	// selector
	for i, b := range erc20TransferSelector {
		if data[i] != b {
			t.Fatalf("selector byte %d mismatch", i)
		}
	}
	// to address right-aligned in [4,36)
	if common.BytesToAddress(data[4:36]) != to {
		t.Fatalf("to address not encoded correctly")
	}
	// amount right-aligned in [36,68)
	if new(big.Int).SetBytes(data[36:68]).Cmp(amount) != 0 {
		t.Fatalf("amount not encoded correctly")
	}
}

func TestERC20TransferFromLog(t *testing.T) {
	watched := common.HexToAddress("0x2222222222222222222222222222222222222222")
	from := common.HexToAddress("0x3333333333333333333333333333333333333333")
	contract := common.HexToAddress("0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238")
	amount := big.NewInt(2500000)

	lg := types.Log{
		Address: contract,
		Topics: []common.Hash{
			transferTopic,
			common.BytesToHash(common.LeftPadBytes(from.Bytes(), 32)),
			common.BytesToHash(common.LeftPadBytes(watched.Bytes(), 32)),
		},
		Data:   common.LeftPadBytes(amount.Bytes(), 32),
		TxHash: common.HexToHash("0xabc"),
		Index:  7,
	}

	set := addrSet([]string{watched.Hex()})
	tr, ok := erc20TransferFromLog(lg, set)
	if !ok {
		t.Fatal("expected log to match watched address")
	}
	if tr.AmountBase.Cmp(amount) != 0 {
		t.Fatalf("amount mismatch: %s", tr.AmountBase)
	}
	if tr.Contract != contract.Hex() {
		t.Fatalf("contract mismatch: %s", tr.Contract)
	}
	if tr.LogIndex != 7 {
		t.Fatalf("log index mismatch: %d", tr.LogIndex)
	}
	if tr.From != from.Hex() {
		t.Fatalf("from mismatch: %s", tr.From)
	}

	// Not watched => no match.
	other := addrSet([]string{"0x4444444444444444444444444444444444444444"})
	if _, ok := erc20TransferFromLog(lg, other); ok {
		t.Fatal("expected no match for unwatched address")
	}

	// Wrong topic count (not a standard Transfer) => no match.
	bad := lg
	bad.Topics = lg.Topics[:2]
	if _, ok := erc20TransferFromLog(bad, set); ok {
		t.Fatal("expected no match for malformed log")
	}
}
