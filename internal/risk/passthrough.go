// Package risk holds risk-control engines. Passthrough approves every
// withdrawal as auto-sign (useful for tests / development); RuleEngine adds
// per-coin limits. A richer engine (velocity, SDN/AML, multi-sig routing)
// implements the same port.RiskEngine interface and can be swapped in without
// touching the withdraw flow.
package risk

import (
	"context"

	"github.com/wmh/custodial-wallet/internal/domain"
	"github.com/wmh/custodial-wallet/internal/port"
)

type Passthrough struct{}

func NewPassthrough() *Passthrough { return &Passthrough{} }

var _ port.RiskEngine = (*Passthrough)(nil)

func (p *Passthrough) Evaluate(_ context.Context, _ port.WithdrawIntent) (port.RiskDecision, error) {
	return port.RiskDecision{Approved: true, SignMethod: domain.SignAuto}, nil
}
