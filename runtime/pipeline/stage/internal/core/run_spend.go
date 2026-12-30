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
}

// NewRunSpend returns the spend of a run that has cost spent, in USD, already.
func NewRunSpend(spent float64) *RunSpend { return &RunSpend{total: spent} }

// Add counts a cost, nil for none, and returns the total.
func (s *RunSpend) Add(cost *types.CostInfo) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cost != nil {
		s.total += cost.TotalCost
	}
	return s.total
}

// Total returns what the run has cost.
func (s *RunSpend) Total() float64 { return s.Add(nil) }
