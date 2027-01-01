package stage

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// hostsTeam reports whether an attempt is at a team whose members the host runs.
func (deps *CompositionExecutorDeps) hostsTeam(a *engine.Attempt) bool {
	return deps.TeamHost != nil && a.Step.Kind == composition.KindTeam
}

// teamElsewhere is a team step whose members the host runs: it hands the team over, and is
// pending until the team has ended.
func (deps *CompositionExecutorDeps) teamElsewhere(
	ctx context.Context, run *compositionRun, a *engine.Attempt, req *steps.Request,
) (*steps.Result, error) {
	own, _ := deps.forAttempt(run, a, nil)
	r := own.newTeamRun(ctx, run, a)
	r.board = own.TeamBoard
	end, err := r.handOverTeam(ctx, req)
	if end == nil || err != nil {
		if errors.As(err, new(*stepInputError)) {
			return resultOf(nil, err), nil
		}
		return &steps.Result{Status: steps.StatusPending}, err
	}
	if replyErr := r.lastReplies(ctx, end); replyErr != nil {
		return nil, replyErr
	}
	result := resultOf(r.outcome(ctx, end))
	result.GatePassed = a.Gate != nil && end.Kind == team.EndAccepted
	r.keepRecord(ctx)
	if ledger := deps.TeamLedger; ledger != nil {
		if result.Cost, err = ledger.Total(ctx, run.ID, r.id); err != nil {
			return nil, err
		}
		run.teamCost(a.Key(), result.Cost)
	}
	return result, nil
}

// handOverTeam gives the host the team, and returns how it ended, or nil while it has not.
func (r *teamRun) handOverTeam(ctx context.Context, req *steps.Request) (*team.End, error) {
	if r.attempt.TimeIsUp() {
		return r.inTime(ctx)
	}
	if err := r.deps.checkTeam(r.attempt); err != nil {
		return nil, err
	}
	if err := r.board.Create(ctx, r.id, r.config()); err != nil {
		return nil, err
	}
	if end, err := r.board.Ended(ctx, r.id); end != nil || err != nil {
		return end, err
	}
	due, err := r.board.Due(ctx, r.id)
	if err != nil {
		return nil, err
	}
	return nil, r.deps.TeamHost.Start(ctx, &teamhost.Team{
		Composition: r.deps.composition, Request: req, Pack: r.deps.PackDigest,
		SpentUSD: r.runs.spentBesideTeams(), Variables: r.deps.teamVariables(), TurnIndex: r.deps.ParentTurnState.TurnIndex(),
	}, membersOf(due))
}

// membersOf leaves out of due that the run can go on.
func membersOf(due []team.Due) []team.Due {
	return slices.DeleteFunc(slices.Clone(due), func(d team.Due) bool { return d.Member == "" })
}

// inTime is how a team ended that is asked for after its step's deadline, or nil when it has
// not: the step times out then, and endOverdue ends the team.
func (r *teamRun) inTime(ctx context.Context) (*team.End, error) {
	end, err := r.board.Ended(ctx, r.id)
	if errors.Is(err, team.ErrNoTeam) {
		return nil, nil //nolint:nilnil // it never came to one
	}
	return end, err
}

// endOverdue ends the teams whose steps have timed out, and has the host stop their members.
// One that the board did not take, or whose cost is not known, is tried again when the run is next
// gone on with.
func (r *compositionRun) endOverdue(ctx context.Context, deps *CompositionExecutorDeps) {
	r.mu.Lock()
	overdue := r.Overdue
	r.Overdue = nil
	r.mu.Unlock()
	if deps.TeamHost == nil || deps.TeamBoard == nil {
		return // the members ran here, and ended with the step
	}
	ctx = context.WithoutCancel(ctx)
	for _, key := range overdue {
		t := &teamRun{deps: deps, board: deps.TeamBoard, id: r.dispatchKey(key)}
		res, err := t.board.Apply(ctx, t.id, &team.Command{
			ID: t.id + "/timeout", Kind: team.DoEnd,
			End: &team.End{Kind: team.EndCanceled, Reason: engine.ErrStepTimedOut.Error()},
		})
		if errors.Is(err, team.ErrEnded) || errors.Is(err, team.ErrNoTeam) {
			res, err = &team.Result{}, nil
		}
		if err == nil && len(res.Stop) > 0 {
			t.signal("stop members", deps.TeamHost.Stop(ctx, t.id, res.Stop))
		}
		if err == nil {
			err = r.countTeam(ctx, deps, key)
		}
		if err != nil {
			logger.Warn("a team whose step timed out could not be ended and counted", "team", t.id, "error", err)
			r.mu.Lock()
			r.Overdue = append(r.Overdue, key)
			r.mu.Unlock()
		}
	}
}

// countTeam counts what a team has cost whose step timed out. What its members spend until they
// are stopped is in the ledger only.
func (r *compositionRun) countTeam(ctx context.Context, deps *CompositionExecutorDeps, key string) error {
	if deps.TeamLedger == nil {
		return nil
	}
	cost, err := deps.TeamLedger.Total(ctx, r.ID, r.dispatchKey(key))
	if err == nil {
		r.teamCost(key, cost)
		r.settleKey(key, deps, &steps.Result{Cost: cost})
	}
	return err
}

// teamCost notes that what the run is about to count for an attempt is a team's.
func (r *compositionRun) teamCost(key string, cost *types.CostInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cost != nil && !r.Counted[key] {
		r.TeamsUSD += cost.TotalCost
	}
}

// spentBesideTeams is what the run has cost but for its teams, which the ledger has.
func (r *compositionRun) spentBesideTeams() float64 {
	total := r.spend.Total()
	r.mu.Lock()
	defer r.mu.Unlock()
	return max(0, total-r.TeamsUSD)
}

// signal notes that the host did not take a signal. The board still says what is due.
func (r *teamRun) signal(to string, err error) {
	if err != nil {
		logger.Warn("the host of a team could not be told to "+to, "team", r.id, "error", err)
	}
}

// pass gives the host what a command of a member that runs here came to: it has the others.
func (r *teamRun) pass(ctx context.Context, cmd *team.Command, res *team.Result) {
	ctx = context.WithoutCancel(ctx)
	host := r.deps.TeamHost
	if due := membersOf(res.Wake); len(due) > 0 {
		r.signal("run members", host.Wake(ctx, r.id, due))
	}
	// A member that ends the team, or its own part in it, is left to come to its end.
	stop := slices.DeleteFunc(slices.Clone(res.Stop), func(m team.Member) bool { return m.ID == cmd.Member })
	if len(stop) > 0 {
		r.signal("stop members", host.Stop(ctx, r.id, stop))
	}
	if res.End != nil {
		r.mu.Lock()
		r.over = true // the host is told once the member has handed over what it said
		r.mu.Unlock()
	}
}

// TeamMemberResult is what one start of a member came to (CompositionStage.RunTeamMember), for
// the host's own records. The team does not need it.
type TeamMemberResult struct {
	// Started is false when there was nothing to do: the job has run, or runs, or its member
	// has left the team, or the team has ended.
	Started bool `json:"started"`
	// Member is the member as the board has it after this.
	Member team.Member `json:"member"`
	// End is how the team ended, nil while it goes on.
	End *team.End `json:"end,omitempty"`
	// Cost is what its model calls, and those of agents it asked, cost. ToolCalls are the tool
	// calls it made, and Outputs what they presented.
	Cost      *types.CostInfo         `json:"cost,omitempty"`
	ToolCalls []types.NestedToolCall  `json:"tool_calls,omitempty"`
	Outputs   []types.PresentedOutput `json:"outputs,omitempty"`
}

// RunTeamMember runs one start of a member of a team, for a teamhost.Host: until the member
// waits, leaves, or ends the team. Several may run at once. It needs the TeamBoard,
// TeamConversations and TeamHost that the team's step had, or that share what those have.
//
// Cancel ctx when the host's Stop names this start. Close job.HandBack when the instance is to
// shut down. With any error the board does not know
// that the member runs no more, unless the host tells it with team.DoGone, for the start
// job.Member.Number+1: the member is then due again. A member that failed for good, as one
// whose model cannot be called, is no error: the board has it as lost.
//
// What a member did is in the result with an error too, if it started. With teamhost.ErrHandedBack
// it has not, and there is nothing to report.
func (s *CompositionStage) RunTeamMember(ctx context.Context, job *teamhost.Job) (*TeamMemberResult, error) {
	deps := s.deps
	deps.collected = &turnCollector{}
	r, err := deps.teamOfJob(ctx, job)
	if err != nil {
		return nil, err
	}
	m := r.newMember(&job.Member)
	if closed(job.HandBack) { // it stays due
		return &TeamMemberResult{Member: team.Member{ID: m.id, Role: m.role, Number: job.Member.Number}},
			teamhost.ErrHandedBack
	}
	m.handBack = job.HandBack
	m.again = "-" + types.NewMessageID() // given to the board twice, a Job starts its member once
	runErr := r.settleMember(ctx, m, m.run(ctx, job.Member.Number))
	if r.over {
		r.signal("go on with the run", deps.TeamHost.Ended(context.WithoutCancel(ctx), r.id))
	}
	did := deps.collected.take()
	r.bill.rest(did.cost)
	result := &TeamMemberResult{
		Started: m.number > job.Member.Number, Member: team.Member{ID: m.id, Role: m.role, Number: m.number},
		Cost: did.cost, ToolCalls: did.calls, Outputs: did.outputs,
	}
	if runErr == nil {
		runErr = r.readMember(ctx, result)
	}
	return result, runErr
}

// closed reports whether c is, and false for nil.
func closed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// teamOfJob is the team as the instance that runs a job of it has it.
func (deps *CompositionExecutorDeps) teamOfJob(ctx context.Context, job *teamhost.Job) (*teamRun, error) {
	switch {
	case deps.TeamHost == nil:
		return nil, errors.New("this host runs no members of teams (CompositionExecutorDeps.TeamHost)")
	case job == nil || job.Team == nil || job.Team.Request == nil || job.Team.Request.Step == nil:
		return nil, errors.New("the job has no team")
	case job.Team.Pack != deps.PackDigest:
		return nil, teamhost.ErrPackChanged
	case job.Team.Composition != deps.composition:
		return nil, fmt.Errorf("%w: %q, and this is %q",
			teamhost.ErrOtherComposition, job.Team.Composition, deps.composition)
	}
	req := job.Team.Request
	own := *deps
	own.BaseVariables = job.Team.Variables
	own.ParentTurnState = &TurnState{ConversationID: req.Origin.ConversationID, Variables: job.Team.Variables}
	own.ParentTurnState.SetTurnIndex(job.Team.TurnIndex)
	own.Caller, own.CallOrigin = req.Caller, req.Origin
	own.StepExecutor, own.Events = nil, nil
	own.HoldRecorder = nil // the board has the calls that wait
	a := &engine.Attempt{
		Step: req.Step, Input: req.Input, Number: req.Attempt, Deadline: req.Deadline, Gate: req.Gate,
	}
	bill := own.newBill(ctx, job)
	run := &compositionRun{ID: req.RunID, spend: bill.spend()}
	own, _ = own.forAttempt(run, a, nil)
	own.ApprovalGate, own.ApprovalChecker = deps.ApprovalGate, deps.ApprovalChecker // each member has its own
	if own.ApprovalChecker != nil {
		own.ApprovalGate = nil // it records what it holds, and the board has that
	}
	if err := own.checkTeam(a); err != nil {
		return nil, err
	}
	r := own.newTeamRun(ctx, run, a)
	r.bill = bill
	r.board = &notedBoard{Board: own.TeamBoard, note: func(cmd *team.Command, res *team.Result) {
		r.note(cmd, res)
		r.pass(ctx, cmd, res)
	}}
	err := r.equip(own.TeamBoard)
	return r, err
}

// memberBill charges what one start of a member spends to the team's ledger.
type memberBill struct {
	ctx    context.Context //nolint:containedctx // a member that is stopped has spent it: it does not end
	ledger teamhost.Ledger
	charge teamhost.Charge // as each is, without Key and Cost
	before float64         // what the run had cost beside its teams
	start  string
	n      int
	usd    float64           // what it took
	unsure []teamhost.Charge // what it gave no answer for
}

func (deps *CompositionExecutorDeps) newBill(ctx context.Context, job *teamhost.Job) *memberBill {
	if deps.TeamLedger == nil {
		return nil
	}
	return &memberBill{
		ctx: context.WithoutCancel(ctx), ledger: deps.TeamLedger, start: types.NewMessageID(),
		before: job.Team.SpentUSD,
		charge: teamhost.Charge{
			Run: job.Team.Request.RunID, Team: job.Team.Request.Key,
			Member: team.Member{ID: job.Member.Member, Role: job.Member.Role, Number: job.Member.Number + 1},
		},
	}
}

// spend is what ToolPolicy.MaxCostUSD bounds as the member runs: with a ledger, the run with all
// its teams.
func (b *memberBill) spend() *core.RunSpend {
	if b == nil {
		return core.NewRunSpend(0)
	}
	return core.NewSharedSpend(b.add) // which has one call at a time
}

func (b *memberBill) add(cost *types.CostInfo) (float64, error) {
	b.n++
	c := b.charge
	c.Key, c.Cost = fmt.Sprintf("%s/%s/%d", c.Member.ID, b.start, b.n), cost
	total, err := b.send(&c)
	if err != nil && !errors.Is(err, limits.ErrBudgetExhausted) {
		if cost != nil {
			b.unsure = append(b.unsure, c)
		}
		return 0, &boardError{err: fmt.Errorf("the team's ledger: %w", err)}
	}
	return b.before + total, err
}

// send makes one charge. One that the ledger refuses for a limit it has taken.
func (b *memberBill) send(c *teamhost.Charge) (float64, error) {
	total, err := b.ledger.Charge(b.ctx, c)
	if c.Cost != nil && (err == nil || errors.Is(err, limits.ErrBudgetExhausted)) {
		b.usd += c.Cost.TotalCost
	}
	return total, err
}

// rest charges what the member spent in all, but for what is charged: what the ledger did not
// answer for, as it was sent, and the calls of a round that was cut off.
func (b *memberBill) rest(all *types.CostInfo) {
	const least = 1e-9
	if b == nil || all == nil {
		return
	}
	var err error
	for i := range b.unsure {
		if _, sendErr := b.send(&b.unsure[i]); sendErr != nil && !errors.Is(sendErr, limits.ErrBudgetExhausted) {
			err = sendErr // under another key it could count twice
		}
	}
	if left := all.TotalCost - b.usd; err == nil && left > least {
		if _, err = b.add(&types.CostInfo{TotalCost: left}); errors.Is(err, limits.ErrBudgetExhausted) {
			err = nil
		}
	}
	if err != nil {
		logger.Warn("what a member spent may not be in the ledger", "team", b.charge.Team,
			"member", b.charge.Member.ID, "usd", all.TotalCost-b.usd, "error", err)
	}
}

// settleMember tells the board of a member that failed for good, and returns the error of one
// that the host has to see to.
func (r *teamRun) settleMember(ctx context.Context, m *teamMember, err error) error {
	switch {
	case err == nil, isOver(err):
		return nil
	case ctx.Err() != nil, errors.As(err, new(*boardError)):
		return fmt.Errorf("member %s: %w", m.id, err)
	}
	r.stopped(ctx, m, err)
	return r.failure()
}

// readMember completes a result with what the board has.
func (r *teamRun) readMember(ctx context.Context, result *TeamMemberResult) error {
	ctx = context.WithoutCancel(ctx)
	members, err := r.board.Members(ctx, r.id)
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(members, func(m team.Member) bool { return m.ID == result.Member.ID }); i >= 0 {
		result.Member = members[i]
	}
	result.End, err = r.board.Ended(ctx, r.id)
	return err
}
