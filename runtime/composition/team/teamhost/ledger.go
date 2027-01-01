package teamhost

import (
	"context"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Ledger keeps what each team has cost, on every instance that runs its members. With it,
// ToolPolicy.MaxCostUSD bounds the run with all its members, and the run has their cost.
//
// id names the team, as on its board. Package teamtest checks an implementation (RunLedger).
type Ledger interface {
	// Charge adds cost, nil for none, and returns what the team has cost so far, in USD. key
	// names what is charged: a Charge that is sent again with the same key counts once.
	//
	// It is called with the cost of each model call as it returns, before the tools the model
	// asked for run, and with nil before the next one. Costs of a start that was replaced, or
	// that come after the end of the team, were spent too: it takes them.
	//
	// An error that matches limits.ErrBudgetExhausted ends the team, for a host with a limit of
	// its own. With any other, RunTeamMember ends with an error and the team goes on: the host
	// reports the member as gone, and it is due again.
	Charge(ctx context.Context, id string, m team.Member, key string, cost *types.CostInfo) (float64, error)
	// Total returns what the team has cost, and nil when nothing was charged.
	Total(ctx context.Context, id string) (*types.CostInfo, error)
}

// NewMemoryLedger returns a Ledger that is kept in this process.
func NewMemoryLedger() Ledger {
	return &memoryLedger{teams: map[string]*account{}}
}

type memoryLedger struct {
	mu    sync.Mutex
	teams map[string]*account
}

type account struct {
	total   *types.CostInfo
	charged map[string]bool // by key
}

// Charge implements Ledger.
func (l *memoryLedger) Charge(
	_ context.Context, id string, _ team.Member, key string, cost *types.CostInfo,
) (float64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.teams[id]
	if a == nil {
		a = &account{charged: map[string]bool{}}
		l.teams[id] = a
	}
	if cost != nil && !a.charged[key] {
		a.charged[key] = true
		total := base.AggregateCost(a.total, cost)
		if a.total != nil && (cost.ProviderName != a.total.ProviderName || cost.Model != a.total.Model) {
			total.ProviderName, total.Model = "", "" // it is no one model's
		}
		a.total = &total
	}
	if a.total == nil {
		return 0, nil
	}
	return a.total.TotalCost, nil
}

// Total implements Ledger.
func (l *memoryLedger) Total(_ context.Context, id string) (*types.CostInfo, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.teams[id]
	if a == nil || a.total == nil {
		return nil, nil //nolint:nilnil // nothing was charged
	}
	total := *a.total
	return &total, nil
}
