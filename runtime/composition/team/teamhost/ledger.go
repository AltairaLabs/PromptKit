package teamhost

import (
	"context"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Ledger keeps what the teams of each run have cost, on every instance that runs their members.
// With it, ToolPolicy.MaxCostUSD bounds the run with the members of all its teams, and the run
// has their cost.
//
// Package teamtest checks an implementation (RunLedger).
type Ledger interface {
	// Charge adds c.Cost, nil for none, and returns what all teams of c.Run have cost so far, in
	// USD. A Charge that is sent again with the same Key counts once.
	//
	// It is called with the cost of each model call as it returns, before the tools the model
	// asked for run, and with no cost before the next one. Costs of a start that was replaced, or
	// that come after the end of the team, were spent too: it takes them.
	//
	// A cost that gets an error is sent once more, with its Key, as the start ends: the ledger may
	// have taken it. ctx has no deadline, and does not end with the member: set a time limit, or a
	// ledger that hangs holds up the member even when it is cut off.
	//
	// An error that matches limits.ErrBudgetExhausted ends the team, for a host with a limit of
	// its own. Record the cost first: it is not sent again. To pause the team at a limit instead,
	// close the Job.HandBack of its members. With any other error, RunTeamMember ends with an
	// error and the team goes on: the host reports the member as gone, and it is due again.
	Charge(ctx context.Context, c *Charge) (float64, error)
	// Total returns what one team of a run has cost, and nil when nothing was charged.
	Total(ctx context.Context, run, team string) (*types.CostInfo, error)
}

// Charge is what a member spent.
type Charge struct {
	// Run is the run of the composition (Team.Request.RunID), and Team the team's ID on its
	// board.
	Run  string `json:"run"`
	Team string `json:"team"`
	// Member is who spent it, and in which start.
	Member team.Member `json:"member"`
	// Key names the charge.
	Key  string          `json:"key"`
	Cost *types.CostInfo `json:"cost,omitempty"`
}

// NewMemoryLedger returns a Ledger that is kept in this process.
func NewMemoryLedger() Ledger {
	return &memoryLedger{runs: map[string]*account{}}
}

type memoryLedger struct {
	mu   sync.Mutex
	runs map[string]*account
}

type account struct {
	usd     float64
	teams   map[string]*types.CostInfo
	charged map[string]bool // by key
}

// Charge implements Ledger.
func (l *memoryLedger) Charge(_ context.Context, c *Charge) (float64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.runs[c.Run]
	if a == nil {
		a = &account{teams: map[string]*types.CostInfo{}, charged: map[string]bool{}}
		l.runs[c.Run] = a
	}
	if c.Cost != nil && !a.charged[c.Key] {
		a.charged[c.Key] = true
		a.usd += c.Cost.TotalCost
		before := a.teams[c.Team]
		total := base.AggregateCost(before, c.Cost)
		if before != nil && (c.Cost.ProviderName != before.ProviderName || c.Cost.Model != before.Model) {
			total.ProviderName, total.Model = "", "" // it is no one model's
		}
		a.teams[c.Team] = &total
	}
	return a.usd, nil
}

// Total implements Ledger.
func (l *memoryLedger) Total(_ context.Context, run, id string) (*types.CostInfo, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.runs[run]
	if a == nil || a.teams[id] == nil {
		return nil, nil //nolint:nilnil // nothing was charged
	}
	total := *a.teams[id]
	return &total, nil
}
