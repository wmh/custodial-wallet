package store

import (
	"fmt"
	"math/big"

	"github.com/shopspring/decimal"
)

// HumanToBase converts a human-readable decimal string (e.g. "1.5") into base
// units (wei / smallest unit) as a *big.Int, given the coin's decimals.
func HumanToBase(human string, decimals uint8) (*big.Int, error) {
	d, err := decimal.NewFromString(human)
	if err != nil {
		return nil, fmt.Errorf("invalid amount %q: %w", human, err)
	}
	if d.IsNegative() {
		return nil, fmt.Errorf("amount must be non-negative: %q", human)
	}
	scaled := d.Mul(decimal.New(1, int32(decimals)))
	if !scaled.Equal(scaled.Truncate(0)) {
		return nil, fmt.Errorf("amount %q has more precision than %d decimals", human, decimals)
	}
	return scaled.BigInt(), nil
}

// BaseToHuman converts base units to a human-readable decimal string.
func BaseToHuman(base string, decimals uint8) string {
	d, err := decimal.NewFromString(base)
	if err != nil {
		return base
	}
	return d.Shift(-int32(decimals)).String()
}
