package solana

import (
	"errors"
	"testing"

	sol "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
)

func TestValidateAddress(t *testing.T) {
	c := &Chain{}
	// 32 zero bytes base58 = the System Program id, a structurally valid pubkey.
	if !c.ValidateAddress("11111111111111111111111111111111") {
		t.Fatal("expected valid base58 pubkey to validate")
	}
	if c.ValidateAddress("0xabc") {
		t.Fatal("EVM-style hex must not validate as Solana")
	}
	if c.ValidateAddress("not-base58-!@#") {
		t.Fatal("garbage must not validate")
	}
}

func TestIsSkippedSlot(t *testing.T) {
	for _, msg := range []string{
		"Slot 123 was skipped, or missing due to ledger jump to recent snapshot",
		"-32007: something",
		"Block not available for slot 5",
	} {
		if !isSkippedSlot(errors.New(msg)) {
			t.Fatalf("expected %q to be treated as skipped slot", msg)
		}
	}
	if isSkippedSlot(errors.New("some other rpc failure")) {
		t.Fatal("unrelated error must not be treated as skipped slot")
	}
	if isSkippedSlot(nil) {
		t.Fatal("nil error is not a skipped slot")
	}
}

func TestTransfersFromPartsNativeAndSPL(t *testing.T) {
	payer := sol.MustPublicKeyFromBase58("11111111111111111111111111111111")
	recipient := sol.NewWallet().PublicKey()
	watched := recipient.String()

	parsed := &sol.Transaction{}
	parsed.Message.AccountKeys = []sol.PublicKey{payer, recipient}

	// Native: recipient (index 1) gains 0.5 SOL; payer is the sender.
	meta := &rpc.TransactionMeta{
		PreBalances:  []uint64{1_000_000_000, 0},
		PostBalances: []uint64{499_995_000, 500_000_000},
	}

	got := transfersFromParts("SIGabc", parsed, meta, map[string]bool{watched: true}, 42)
	if len(got) != 1 {
		t.Fatalf("native: expected 1 transfer, got %d", len(got))
	}
	if got[0].To != watched || got[0].From != payer.String() || got[0].AmountBase.String() != "500000000" || got[0].Contract != "" {
		t.Fatalf("native transfer wrong: %+v", got[0])
	}

	// SPL: recipient's token account (owner=recipient) gains 1 USDC; sender's
	// token account (owner=payer) decreases.
	mint := sol.NewWallet().PublicKey()
	amt := func(s string) *rpc.UiTokenAmount { return &rpc.UiTokenAmount{Amount: s} }
	metaSPL := &rpc.TransactionMeta{
		PreTokenBalances: []rpc.TokenBalance{
			{AccountIndex: 3, Owner: &payer, Mint: mint, UiTokenAmount: amt("1000000")},
			{AccountIndex: 4, Owner: &recipient, Mint: mint, UiTokenAmount: amt("0")},
		},
		PostTokenBalances: []rpc.TokenBalance{
			{AccountIndex: 3, Owner: &payer, Mint: mint, UiTokenAmount: amt("0")},
			{AccountIndex: 4, Owner: &recipient, Mint: mint, UiTokenAmount: amt("1000000")},
		},
	}
	got = transfersFromParts("SIGspl", parsed, metaSPL, map[string]bool{watched: true}, 42)
	if len(got) != 1 {
		t.Fatalf("spl: expected 1 transfer, got %d", len(got))
	}
	if got[0].To != watched || got[0].From != payer.String() || got[0].Contract != mint.String() || got[0].AmountBase.String() != "1000000" {
		t.Fatalf("spl transfer wrong: %+v", got[0])
	}
}
