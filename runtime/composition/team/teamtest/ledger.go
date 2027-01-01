package teamtest

import (
	"context"
	"fmt"
	"math"
	"sync"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// RunLedger checks a teamhost.Ledger. newLedger returns an empty one for each check.
func RunLedger(t *testing.T, newLedger func(t *testing.T) teamhost.Ledger) {
	t.Helper()
	for _, wrong := range checkLedger(t.Context(), func() teamhost.Ledger { return newLedger(t) }) {
		t.Error(wrong)
	}
}

// checkLedger returns what is wrong with a ledger.
func checkLedger(ctx context.Context, newLedger func() teamhost.Ledger) []string {
	var wrong []string
	for _, check := range ledgerChecks {
		b := &books{ctx: ctx, Ledger: newLedger()}
		check.run(b)
		for _, w := range b.wrong {
			wrong = append(wrong, check.name+": "+w)
		}
	}
	return wrong
}

const (
	cent  = 0.01
	runID = "run-1"
)

// books is a ledger that is checked.
type books struct {
	teamhost.Ledger
	ctx   context.Context //nolint:containedctx // of one check
	mu    sync.Mutex
	wrong []string
}

func (b *books) saysf(format string, args ...any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.wrong = append(b.wrong, fmt.Sprintf(format, args...))
}

// charge charges usd, 0 for no cost, to the first team, and returns the run's total.
func (b *books) charge(m team.Member, key string, usd float64) float64 {
	return b.chargeTo(teamID, m, key, usd)
}

func (b *books) chargeTo(id string, m team.Member, key string, usd float64) float64 {
	var cost *types.CostInfo
	if usd > 0 {
		cost = &types.CostInfo{InputTokens: 1, TotalCost: usd}
	}
	total, err := b.Charge(b.ctx, &teamhost.Charge{Run: runID, Team: id, Member: m, Key: key, Cost: cost})
	if err != nil {
		b.saysf("Charge %s: %v", key, err)
	}
	return total
}

func (b *books) same(what string, got, want float64) {
	if math.Abs(got-want) > cent/2 {
		b.saysf("%s: got %v, want %v", what, got, want)
	}
}

func (b *books) total(id string, want float64) {
	var got float64
	total, err := b.Total(b.ctx, runID, id)
	if err != nil {
		b.saysf("Total: %v", err)
	}
	if total != nil {
		got = total.TotalCost
	}
	b.same("Total", got, want)
}

var ledgerChecks = []struct {
	name string
	run  func(b *books)
}{
	{"nothing was charged", func(b *books) {
		b.total(teamID, 0)
		b.same("a charge of nothing", b.charge(start(1), "a", 0), 0)
		b.total(teamID, 0)
	}},
	{"what every member spent counts once", func(b *books) {
		b.same("the first", b.charge(start(1), "a", cent), cent)
		b.same("sent again", b.charge(start(1), "a", cent), cent)
		b.same("another's", b.charge(team.Member{ID: secondID, Number: 1}, "b", cent), cent+cent)
		b.same("a charge of nothing", b.charge(start(1), "c", 0), cent+cent)
		b.total(teamID, cent+cent)
	}},
	{"a start that was replaced has spent it too", func(b *books) {
		b.charge(start(1+1), "a", cent)
		b.charge(start(1), "b", cent)
		b.total(teamID, cent+cent)
	}},
	{"the teams of a run share its total", func(b *books) {
		const second = teamID + "2"
		b.charge(start(1), "a", cent)
		b.total(second, 0)
		b.same("the run", b.chargeTo(second, start(1), "b", cent), cent+cent)
		b.total(teamID, cent)
		b.total(second, cent)
		other, err := b.Charge(b.ctx, &teamhost.Charge{Run: "run-2", Team: "other", Member: start(1), Key: "a"})
		if err != nil {
			b.saysf("Charge of another run: %v", err)
		}
		b.same("another run", other, 0)
	}},
	{"many charge at once", func(b *books) {
		const members = 20
		var wg sync.WaitGroup
		for i := range members {
			wg.Go(func() { b.charge(team.Member{ID: fmt.Sprintf("worker-%d", i), Number: 1}, fmt.Sprint(i), cent) })
		}
		wg.Wait()
		b.total(teamID, cent*members)
	}},
}

var someCause = &team.Cause{Final: true, Budget: true, Limit: "a limit"}

// checkCause checks that the end of a team says what kind of error it was.
func (p *play) checkCause() {
	p.t.Helper()
	end, err := p.board.Ended(p.t.Context(), p.id)
	if err != nil || end == nil {
		p.t.Fatalf("Ended: got %+v and %v, want an end", end, err)
	}
	same(p.t, "its cause", end.Cause, someCause)
}

func checkLostLead(t *testing.T, b team.Board) {
	p := newPlay(t, b, config(lead))
	p.start(leadID)
	p.do(team.Command{Kind: team.DoGone, Member: leadID, Number: 1, Lost: true, Cause: someCause})
	p.checkCause()
}

func checkGateError(t *testing.T, b team.Board) {
	cfg := config(lead)
	cfg.Gated = true
	p := newPlay(t, b, cfg)
	p.start(leadID)
	p.do(team.Command{Kind: team.DoFinish, Member: leadID, Output: []byte(`{"answer":"disk"}`)})
	p.do(team.Command{Kind: team.DoGate, Member: leadID, Gate: team.GateError, Cause: someCause})
	p.checkCause()
}
