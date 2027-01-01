package core

import (
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// RunSpend is what a run has cost so far. Tool loops that share one
// (ProviderConfig.Spend) share ToolPolicy.MaxCostUSD: each adds its model calls and is
// held to the total. A composition shares one among its steps. Safe for concurrent use.
type RunSpend struct {
	mu    sync.Mutex
	total float64

	// charge keeps the total elsewhere, and err is the last error it returned.
	charge func(cost *types.CostInfo) (float64, error)
	err    error
}

// NewRunSpend returns the spend of a run that has cost spent, in USD, already.
func NewRunSpend(spent float64) *RunSpend { return &RunSpend{total: spent} }

// NewSharedSpend returns the spend of a run whose loops are not all in this process: charge
// adds a cost, nil for none, where they share it, and returns the total. Its error ends the loop
// that added the cost (Err).
func NewSharedSpend(charge func(cost *types.CostInfo) (float64, error)) *RunSpend {
	return &RunSpend{charge: charge}
}

// Err returns the error of the last Add, which a spend that is shared between processes can have.
func (s *RunSpend) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Add counts a cost, nil for none, and returns the total.
func (s *RunSpend) Add(cost *types.CostInfo) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.charge != nil {
		total, err := s.charge(cost)
		if s.err = err; err == nil {
			s.total = total
		}
		return s.total
	}
	if cost != nil {
		s.total += cost.TotalCost
	}
	return s.total
}

// Total returns what the run has cost.
func (s *RunSpend) Total() float64 { return s.Add(nil) }
