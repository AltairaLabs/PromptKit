package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// countedLedger is a ledger that can fail, and keeps the keys it was given.
type countedLedger struct {
	teamhost.Ledger
	keys     []string
	err      error
	late     bool // it fails only once there is a cost, of from or more
	from     float64
	totalErr error
}

func (l *countedLedger) Charge(ctx context.Context, c *teamhost.Charge) (float64, error) {
	if l.err != nil && (!l.late || c.Cost != nil && c.Cost.TotalCost >= l.from) {
		return 0, l.err
	}
	if c.Cost != nil {
		l.keys = append(l.keys, fmt.Sprintf("%s#%d %s", c.Member.ID, c.Member.Number, c.Key))
	}
	return l.Ledger.Charge(ctx, c)
}

func (l *countedLedger) Total(ctx context.Context, run, id string) (*types.CostInfo, error) {
	if l.totalErr != nil {
		return nil, l.totalErr
	}
	return l.Ledger.Total(ctx, run, id)
}

func ledgerTest(t *testing.T, step, script string, change func(*CompositionExecutorDeps)) (*teamTest, *teamQueue, *countedLedger) {
	t.Helper()
	l := &countedLedger{Ledger: teamhost.NewMemoryLedger()}
	tt, h := elsewhereTest(t, step, script, func(d *CompositionExecutorDeps) {
		d.TeamLedger = l
		if change != nil {
			change(d)
		}
	})
	return tt, h, l
}

// The run has what its team cost, once, and every model call is charged under a key of its own.
func TestTeamLedger_TheRunHasTheCost(t *testing.T) {
	tt, h, l := ledgerTest(t, fmt.Sprintf(teamStep, ""), investigate, nil)
	_, err := tt.run(t)
	require.NoError(t, err)
	assert.Nil(t, tt.reply.CostInfo)
	tt.work(t, h)
	assert.Len(t, l.keys, 7)
	seen := map[string]bool{}
	for _, k := range l.keys {
		seen[k] = true
	}
	assert.Len(t, seen, 7)
	_, err = tt.resume(t)
	require.NoError(t, err)
	require.NotNil(t, tt.reply.CostInfo)
	assert.InDelta(t, 7*one.TotalCost, tt.reply.CostInfo.TotalCost, 1e-9)
}

// MaxCostUSD bounds the run with all its members: what the run had spent before, and what
// members spent elsewhere. The team ends, and the step says by which limit.
func TestTeamLedger_OneLimit(t *testing.T) {
	before := `{"id": "before", "kind": "agent", "prompt_task": "worker", "input": "x"}, `
	script := "      before: {type: text, content: Ready.}\n" + investigate[1:]
	tt, h, _ := ledgerTest(t, before+fmt.Sprintf(teamStep, ""), script, func(d *CompositionExecutorDeps) {
		d.ToolPolicy = &pipeline.ToolPolicy{MaxCostUSD: 3.5 * one.TotalCost}
	})
	_, err := tt.run(t)
	require.NoError(t, err)
	assert.InDelta(t, one.TotalCost, h.team.SpentUSD, 1e-9)
	ran := tt.work(t, h)
	require.NotNil(t, ran[len(ran)-1].End)
	assert.Equal(t, team.EndBudget, ran[len(ran)-1].End.Kind)
	assert.Len(t, tt.model.order, 4, "before, two of the lead and one of the worker")
	_, err = tt.resume(t)
	require.ErrorIs(t, err, limits.ErrBudgetExhausted)
	assert.Equal(t, limits.LimitMaxCostUSD, limits.ExhaustedLimit(err))
}

// A member is not asked again once others have reached the limit.
func TestTeamLedger_OthersReachedTheLimit(t *testing.T) {
	tt, h, l := ledgerTest(t, fmt.Sprintf(teamStep, ""), investigate, func(d *CompositionExecutorDeps) {
		d.ToolPolicy = &pipeline.ToolPolicy{MaxCostUSD: one.TotalCost}
	})
	_, err := tt.run(t)
	require.NoError(t, err)
	_, err = l.Ledger.Charge(t.Context(), &teamhost.Charge{
		Run: h.team.Request.RunID, Team: "another", Key: "k", Cost: &types.CostInfo{TotalCost: 1}})
	require.NoError(t, err)
	tt.work(t, h)
	assert.Empty(t, tt.model.order)
}

// A ledger that fails gives the member back to the host, and a limit of the host's own ends the
// team.
func TestTeamLedger_Errors(t *testing.T) {
	down := errors.New("the ledger is down")
	tt, h, l := ledgerTest(t, fmt.Sprintf(teamStep, ""), investigate, nil)
	_, err := tt.run(t)
	require.NoError(t, err)
	l.err = down
	job := &teamhost.Job{Team: h.team, Member: h.queue[0]}
	_, err = tt.stage.RunTeamMember(t.Context(), job)
	require.ErrorIs(t, err, down)
	end, err := tt.deps.TeamBoard.Ended(t.Context(), h.team.Request.Key)
	require.NoError(t, err)
	assert.Nil(t, end, "the team goes on")
	gone, err := tt.deps.TeamBoard.Apply(t.Context(), h.team.Request.Key, &team.Command{
		ID: "g", Kind: team.DoGone, Member: "lead-1", Number: 1})
	require.NoError(t, err)
	require.Len(t, gone.Wake, 1)

	l.err = fmt.Errorf("the customer's limit: %w", limits.ErrBudgetExhausted)
	job.Member = gone.Wake[0]
	res, err := tt.stage.RunTeamMember(t.Context(), job)
	require.NoError(t, err)
	require.NotNil(t, res.End)
	assert.Equal(t, team.EndBudget, res.End.Kind)
	assert.Contains(t, res.End.Reason, "the customer's limit")
}

// What a team cost whose step timed out is the run's.
func TestTeamLedger_ATimedOutTeam(t *testing.T) {
	tt, h, _ := ledgerTest(t, timedTeam, investigate, nil)
	_, err := tt.run(t)
	require.NoError(t, err)
	_, err = tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: h.team, Member: h.queue[0]})
	require.NoError(t, err)
	late := h.team.Request.Deadline.Add(1)
	tt.stage.deps.Now = func() time.Time { return late }
	_, err = tt.resume(t)
	require.NoError(t, err)
	require.NotNil(t, tt.reply.CostInfo)
	assert.InDelta(t, 2*one.TotalCost, tt.reply.CostInfo.TotalCost, 1e-9, "the lead's two calls")
}

// An instance that shuts down gives its member back: the tool call it has begun is finished and
// stored, and another instance goes on with it, with nothing unknown and nothing done twice.
func TestTeamElsewhere_HandBack(t *testing.T) {
	stopping := make(chan struct{})
	searches := 0
	tt, h := elsewhereTest(t, fmt.Sprintf(teamStep, ""), investigate, func(d *CompositionExecutorDeps) {
		withFn(t, d, func(ctx context.Context, _, _ string) (json.RawMessage, error) {
			searches++
			close(stopping)
			return json.RawMessage(`{"lines":3}`), ctx.Err()
		})
	})
	_, err := tt.run(t)
	require.NoError(t, err)
	lead, worker := h.queue[0], h.queue[1]
	_, err = tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: h.team, Member: lead})
	require.NoError(t, err)
	h.queue = nil
	res, err := tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: h.team, Member: worker, HandBack: stopping})
	require.NoError(t, err, "the host has nothing to report")
	assert.True(t, res.Started)
	assert.Equal(t, team.MemberDue, res.Member.Status)
	require.Len(t, h.queue, 1, "the host is told that it is due")
	assert.Len(t, tt.model.asked["solve/worker-1"], 2)

	again, err := tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: h.team, Member: h.queue[0], HandBack: stopping})
	require.ErrorIs(t, err, teamhost.ErrHandedBack, "or the host would take the job as done")
	assert.False(t, again.Started)

	tt.work(t, h)
	assert.Equal(t, 1, searches)
	assert.Len(t, tt.model.asked["solve/worker-1"], 4, "as without it")
	third := tt.model.asked["solve/worker-1"][2].Messages
	assert.Contains(t, third[len(third)-1].GetContent(), `{"lines":3}`)
	out, err := tt.resume(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
}

// The tools a model asked for do not run when its cost could not be charged.
func TestTeamLedger_FailsAfterTheCall(t *testing.T) {
	tt, h, l := ledgerTest(t, fmt.Sprintf(teamStep, ""), investigate, nil)
	_, err := tt.run(t)
	require.NoError(t, err)
	l.err, l.late = errors.New("the ledger is down"), true
	_, err = tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: h.team, Member: h.queue[0]})
	require.ErrorIs(t, err, l.err)
	posts, err := tt.deps.TeamBoard.Read(t.Context(), h.team.Request.Key, team.Reader{Host: true}, &team.Query{})
	require.NoError(t, err)
	assert.Empty(t, posts)
	assert.Len(t, tt.model.order, 1)
}

// slowWorker is a model whose answer to the worker comes, with its cost, only once it is stopped.
type slowWorker struct {
	*teamModel
	started chan struct{}
}

func (m *slowWorker) PredictWithTools(ctx context.Context, req providers.PredictionRequest, o providers.ProviderTools, c string) (providers.PredictionResponse, []types.MessageToolCall, error) {
	step, _ := req.Metadata[compositionStepIDKey].(string)
	if step == "solve/worker-1" {
		close(m.started)
		<-ctx.Done()
	} else {
		<-m.started
	}
	return m.teamModel.PredictWithTools(ctx, req, o, c)
}

const leadFinishes = `
      solve/lead-1:
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]` + idleWorker

// A cost that comes in after the team's output was accepted fails nothing, as in one process.
func TestTeamLedger_AnAcceptedTeamStands(t *testing.T) {
	tt, h, l := ledgerTest(t, fmt.Sprintf(teamStep, ""), leadFinishes, func(d *CompositionExecutorDeps) {
		d.ToolPolicy = &pipeline.ToolPolicy{MaxCostUSD: 1.5 * one.TotalCost}
	})
	tt.stage.deps.Provider = &slowWorker{tt.model, make(chan struct{})}
	_, err := tt.run(t)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() {
		_, err := tt.stage.RunTeamMember(ctx, &teamhost.Job{Team: h.team, Member: h.queue[1]})
		done <- err
	}()
	_, err = tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: h.team, Member: h.queue[0]})
	require.NoError(t, err)
	cancel()
	<-done
	total, err := l.Total(t.Context(), h.team.Request.RunID, h.team.Request.Key)
	require.NoError(t, err)
	assert.InDelta(t, 2*one.TotalCost, total.TotalCost, 1e-9, "over the limit")
	out, err := tt.resume(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
	assert.InDelta(t, 2*one.TotalCost, tt.reply.CostInfo.TotalCost, 1e-9)
}

// The teams of one run share its limit, also those that started before the others spent anything.
func TestTeamLedger_SeveralTeams(t *testing.T) {
	script := ""
	for _, item := range []string{"one", "two"} {
		script += `
      "solve[` + item + `]/lead-1":
        - tool_calls: [{name: team__post, arguments: {type: question, body: A, cites: []}}]
        - tool_calls: [{name: team__post, arguments: {type: question, body: B, cites: []}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: ` + item + `}}}]
      "solve[` + item + `]/worker-1": {type: text, content: Idle.}`
	}
	m := &multi{teams: map[string]*teamhost.Team{}}
	tt, _, _ := ledgerTest(t, `{"id": "solve", "kind": "foreach", "items": "${input.items}", "as": "it", "key": "${it}",
		"step": {"kind": "team", "goal": "Find ${it}.", "roles": ["lead", "worker"], "start": ["lead", "worker"],
		"output_schema": "s.json"}, "reduce": {"strategy": "append", "into": "o"}}`, script+"\n", func(d *CompositionExecutorDeps) {
		d.TeamHost, d.ToolPolicy = m, &pipeline.ToolPolicy{MaxCostUSD: 3.5 * one.TotalCost}
	})
	_, err := tt.run(t)
	require.NoError(t, err)
	require.Len(t, m.teams, 2)
	kinds := map[team.EndKind]int{}
	for id, tm := range m.teams {
		for range 10 {
			due, err := tt.deps.TeamBoard.Due(t.Context(), id)
			require.NoError(t, err)
			if len(due) == 0 || due[0].Run {
				break
			}
			_, err = tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: tm, Member: due[0]})
			require.NoError(t, err)
		}
		end, err := tt.deps.TeamBoard.Ended(t.Context(), id)
		require.NoError(t, err)
		kinds[end.Kind]++
	}
	assert.Equal(t, map[team.EndKind]int{team.EndAccepted: 1, team.EndBudget: 1}, kinds)
	assert.Len(t, tt.model.order, 4)
}

// What the run has spent beside its teams does not count what the ledger has.
func TestTeamLedger_SpentBesideTeams(t *testing.T) {
	r := &compositionRun{spend: NewRunSpend(5)}
	r.teamCost("a#1", &types.CostInfo{TotalCost: 2})
	r.Counted = map[string]bool{"a#1": true}
	r.teamCost("a#1", &types.CostInfo{TotalCost: 2})
	r.teamCost("b#1", nil)
	assert.InDelta(t, 3.0, r.spentBesideTeams(), 1e-9)
}

// billing is an executor whose calls cost a dollar each.
type billing struct {
	during func() // a call
	runs   int
}

func (*billing) Name() string { return "billing" }

func (*billing) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, errors.New("not called")
}

func (b *billing) ExecuteAsync(
	_ context.Context, _ *tools.ToolDescriptor, _ json.RawMessage,
) (*tools.ToolExecutionResult, error) {
	b.runs++
	if b.during != nil {
		b.during()
	}
	return &tools.ToolExecutionResult{Status: tools.ToolStatusComplete, Content: json.RawMessage(`{"lines":3}`), Cost: &types.CostInfo{TotalCost: 1}}, nil
}

func (b *billing) tools(t *testing.T, d *CompositionExecutorDeps) {
	t.Helper()
	d.ToolRegistry = tools.NewRegistry()
	d.ToolRegistry.RegisterExecutor(b)
	for _, n := range []string{"search", "check"} {
		require.NoError(t, d.ToolRegistry.Register(&tools.ToolDescriptor{
			Name: n, Description: n, Mode: "billing", InputSchema: json.RawMessage(`{"type":"object"}`)}))
	}
}

func (tt *teamTest) start(t *testing.T, ctx context.Context, h *teamQueue, due team.Due) (*TeamMemberResult, error) { //nolint:revive // t first
	t.Helper()
	return tt.stage.RunTeamMember(ctx, &teamhost.Job{Team: h.team, Member: due})
}

// What a member spent in a round that was cut off is in the ledger too.
func TestTeamLedger_ACutOffRound(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	tt, h, l := ledgerTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]`+idleWorker, func(d *CompositionExecutorDeps) {
		(&billing{during: cancel}).tools(t, d)
	})
	_, err := tt.run(t)
	require.NoError(t, err)
	res, err := tt.start(t, ctx, h, h.queue[0])
	require.ErrorIs(t, err, context.Canceled)
	total, err := l.Total(t.Context(), h.team.Request.RunID, h.team.Request.Key)
	require.NoError(t, err)
	assert.InDelta(t, 1+one.TotalCost, total.TotalCost, 1e-9)
	assert.InDelta(t, total.TotalCost, res.Cost.TotalCost, 1e-9)
}

// A ledger that is down as the gate or an approved call is charged ends the start, and neither
// the team nor the call has failed.
func TestTeamLedger_DownAsACallIsCharged(t *testing.T) {
	down := errors.New("the ledger is down")
	t.Run("gate", func(t *testing.T) {
		tt, h, l := ledgerTest(t, fmt.Sprintf(teamStep, linesGate), leadFinishes, func(d *CompositionExecutorDeps) {
			(&billing{}).tools(t, d)
		})
		l.err, l.late, l.from = down, true, 1
		_, err := tt.run(t)
		require.NoError(t, err)
		_, err = tt.start(t, t.Context(), h, h.queue[0])
		require.ErrorIs(t, err, down)
		end, err := tt.deps.TeamBoard.Ended(t.Context(), h.team.Request.Key)
		require.NoError(t, err)
		assert.Nil(t, end)
	})
	t.Run("approved call", func(t *testing.T) {
		tt, h, l := ledgerTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]
        - {type: text, content: Ok.}`+idleWorker, func(d *CompositionExecutorDeps) {
			(&billing{}).tools(t, d)
			holding("search")(d)
		})
		l.err, l.late, l.from = down, true, 1
		_, err := tt.run(t)
		require.NoError(t, err)
		_, err = tt.start(t, t.Context(), h, h.queue[0])
		require.NoError(t, err)
		held, err := tt.deps.TeamBoard.Held(t.Context(), h.team.Request.Key)
		require.NoError(t, err)
		require.Len(t, held, 1)
		yes, err := tt.deps.TeamBoard.Apply(t.Context(), h.team.Request.Key, &team.Command{
			ID: "y", Kind: team.DoDecide, Target: held[0].Call.ID, Decision: &team.Decision{}})
		require.NoError(t, err)
		_, err = tt.start(t, t.Context(), h, yes.Wake[0])
		require.ErrorIs(t, err, down)
		assert.Len(t, tt.model.asked["solve/lead-1"], 1, "the model is not told that it failed")
	})
}

// What a team cost whose step timed out is counted once the ledger says, and not lost.
func TestTeamLedger_TotalIsTriedAgain(t *testing.T) {
	board := team.NewBoard(team.NewMemoryJournal())
	require.NoError(t, board.Create(t.Context(), "r/solve#1", &team.Config{
		Roles: []team.Role{{Name: "lead"}}, Start: []string{"lead"}, MaxMembers: 1}))
	l := &countedLedger{Ledger: teamhost.NewMemoryLedger(), totalErr: errors.New("down")}
	_, err := l.Charge(t.Context(), &teamhost.Charge{Run: "r", Team: "r/solve#1", Key: "k", Cost: &types.CostInfo{TotalCost: 2}})
	require.NoError(t, err)
	deps := &CompositionExecutorDeps{TeamBoard: board, TeamHost: &teamQueue{}, TeamLedger: l, collected: &turnCollector{}}
	run := &compositionRun{ID: "r", Overdue: []string{"solve#1"}, spend: NewRunSpend(0)}
	run.endOverdue(t.Context(), deps)
	assert.Equal(t, []string{"solve#1"}, run.Overdue)
	l.totalErr = nil
	run.endOverdue(t.Context(), deps)
	assert.Empty(t, run.Overdue)
	assert.InDelta(t, 2.0, run.spend.Total(), 1e-9)
}

// A gate that is decided while its member runs does not keep the instance from handing it back.
func TestTeamElsewhere_HandBackAsTheGateIsDecided(t *testing.T) {
	stopping := make(chan struct{})
	var tt *teamTest
	var h *teamQueue
	tt, h = elsewhereTest(t, fmt.Sprintf(teamStep, linesGate), `
      solve/lead-1:
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
        - tool_calls: [{name: search, arguments: {path: /b}}]
        - {type: text, content: Third.}`+idleWorker, func(d *CompositionExecutorDeps) {
		holding("check")(d)
		withFn(t, d, func(_ context.Context, name, _ string) (json.RawMessage, error) {
			if name == "search" {
				_, err := tt.deps.TeamBoard.Apply(t.Context(), h.team.Request.Key, &team.Command{
					ID: "yes", Kind: team.DoDecide, Decision: &team.Decision{}})
				require.NoError(t, err)
				close(stopping)
			}
			return json.RawMessage(`{"lines":3}`), nil
		})
	})
	_, err := tt.run(t)
	require.NoError(t, err)
	_, err = tt.start(t, t.Context(), h, h.queue[0])
	require.NoError(t, err)
	msg, err := tt.deps.TeamBoard.Apply(t.Context(), h.team.Request.Key, &team.Command{
		ID: "m", Kind: team.DoMessage, Member: "lead-1", Message: json.RawMessage(`"Hi"`)})
	require.NoError(t, err)
	h.queue = nil
	res, err := tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: h.team, Member: msg.Wake[0], HandBack: stopping})
	require.NoError(t, err)
	assert.Equal(t, team.MemberDue, res.Member.Status)
	tt.work(t, h)
	out, err := tt.resume(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
}

// lostAnswers is a ledger that takes a cost, and whose answer is then lost.
type lostAnswers struct {
	teamhost.Ledger
	lose int
}

func (l *lostAnswers) Charge(ctx context.Context, c *teamhost.Charge) (float64, error) {
	total, err := l.Ledger.Charge(ctx, c)
	if c.Cost != nil && l.lose > 0 {
		l.lose--
		return 0, errors.New("connection reset")
	}
	return total, err
}

// A cost counts once, also when the ledger took it and its answer was lost.
func TestTeamLedger_ALostAnswer(t *testing.T) {
	for _, lose := range []int{1, 2} {
		l := &lostAnswers{Ledger: teamhost.NewMemoryLedger(), lose: lose}
		tt, h := elsewhereTest(t, fmt.Sprintf(teamStep, ""), investigate, func(d *CompositionExecutorDeps) { d.TeamLedger = l })
		_, err := tt.run(t)
		require.NoError(t, err)
		_, err = tt.start(t, t.Context(), h, h.queue[0])
		require.ErrorContains(t, err, "connection reset")
		total, err := l.Total(t.Context(), h.team.Request.RunID, h.team.Request.Key)
		require.NoError(t, err)
		assert.InDelta(t, one.TotalCost, total.TotalCost, 1e-9, "answers lost: %d", lose)
	}
}

// A cost that the ledger did not take is there once it can take it again.
func TestTeamLedger_TakenTheSecondTime(t *testing.T) {
	l := teamhost.NewMemoryLedger()
	down := &countedLedger{Ledger: l, err: errors.New("down")}
	b := &memberBill{ctx: t.Context(), ledger: down, charge: teamhost.Charge{Run: "r", Team: "t"}}
	_, err := b.add(&types.CostInfo{TotalCost: 1})
	require.ErrorIs(t, err, down.err)
	down.err = nil
	b.rest(&types.CostInfo{TotalCost: 3})
	total, err := l.Total(t.Context(), "r", "t")
	require.NoError(t, err)
	assert.InDelta(t, 3.0, total.TotalCost, 1e-9, "that, and what was never sent")
}
