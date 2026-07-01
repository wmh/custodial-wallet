// Package chainreg builds and holds the configured Chain adapters, keyed by
// chain name. It is the single place that knows which concrete adapter (evm,
// and future btc/tron/...) backs each chain.
package chainreg

import (
	"fmt"

	"github.com/wmh/custodial-wallet/internal/chain/evm"
	"github.com/wmh/custodial-wallet/internal/chain/solana"
	"github.com/wmh/custodial-wallet/internal/config"
	"github.com/wmh/custodial-wallet/internal/port"
)

type entry struct {
	chain         port.Chain
	kind          string
	explorer      string
	confirmations uint64
	pollInterval  int
	startBlock    uint64
	blockBatch    uint64
	reorgDepth    uint64
}

// ChainInfo is public metadata about a configured chain (for the ops console).
type ChainInfo struct {
	Name     string `json:"name"`
	Explorer string `json:"explorer"`
}

type Registry struct {
	entries map[string]entry
}

// Build dials every configured chain and returns a registry.
func Build(cfgs []config.ChainConfig) (*Registry, error) {
	r := &Registry{entries: make(map[string]entry, len(cfgs))}
	for _, c := range cfgs {
		var ch port.Chain
		var err error
		switch c.Kind {
		case "evm":
			ch, err = evm.New(c.Name, c.RPC, c.ChainID)
		case "solana":
			ch, err = solana.New(c.Name, c.RPC, c.Commitment)
		default:
			return nil, fmt.Errorf("chain %s: unknown kind %q", c.Name, c.Kind)
		}
		if err != nil {
			return nil, fmt.Errorf("init chain %s: %w", c.Name, err)
		}
		r.entries[c.Name] = entry{
			chain:         ch,
			kind:          c.Kind,
			explorer:      c.Explorer,
			confirmations: c.Confirmations,
			pollInterval:  c.PollIntervalMs,
			startBlock:    c.StartBlock,
			blockBatch:    c.BlockBatch,
			reorgDepth:    c.ReorgDepth,
		}
	}
	return r, nil
}

// NewStub builds a registry holding only per-chain metadata (no dialed chain
// clients), for tests that exercise ledger logic without a live RPC.
func NewStub(confirmations map[string]uint64) *Registry {
	r := &Registry{entries: make(map[string]entry, len(confirmations))}
	for name, confs := range confirmations {
		r.entries[name] = entry{kind: "evm", confirmations: confs}
	}
	return r
}

// SetChain injects a chain client into an existing entry (used by tests).
func (r *Registry) SetChain(name string, c port.Chain) {
	e := r.entries[name]
	e.chain = c
	if e.kind == "" {
		e.kind = "evm"
	}
	r.entries[name] = e
}

func (r *Registry) Get(name string) (port.Chain, bool) {
	e, ok := r.entries[name]
	return e.chain, ok
}

// Kind returns the adapter kind ("evm") used by the signer to pick a key scheme.
func (r *Registry) Kind(name string) string { return r.entries[name].kind }

func (r *Registry) Confirmations(name string) uint64 { return r.entries[name].confirmations }

func (r *Registry) PollInterval(name string) int { return r.entries[name].pollInterval }

func (r *Registry) StartBlock(name string) uint64 { return r.entries[name].startBlock }

func (r *Registry) BlockBatch(name string) uint64 { return r.entries[name].blockBatch }

func (r *Registry) ReorgDepth(name string) uint64 {
	if d := r.entries[name].reorgDepth; d > 0 {
		return d
	}
	return 6
}

func (r *Registry) Has(name string) bool {
	_, ok := r.entries[name]
	return ok
}

// Names returns all configured chain names.
func (r *Registry) Names() []string {
	out := make([]string, 0, len(r.entries))
	for n := range r.entries {
		out = append(out, n)
	}
	return out
}

// Explorer returns the block explorer base URL for a chain (may be empty).
func (r *Registry) Explorer(name string) string { return r.entries[name].explorer }

// List returns public metadata for every configured chain.
func (r *Registry) List() []ChainInfo {
	out := make([]ChainInfo, 0, len(r.entries))
	for n, e := range r.entries {
		out = append(out, ChainInfo{Name: n, Explorer: e.explorer})
	}
	return out
}
