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
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// countedLedger is a ledger that can fail, and keeps the keys it was given.
type countedLedger struct {
	teamhost.Ledger
	keys []string
	err  error
	late bool // it fails only once there is a cost
}

func (l *countedLedger) Charge(
	ctx context.Context, id string, m team.Member, key string, cost *types.CostInfo,
) (float64, error) {
	if l.err != nil && (!l.late || cost != nil) {
		return 0, l.err
	}
	if cost != nil {
		l.keys = append(l.keys, fmt.Sprintf("%s#%d %s", m.ID, m.Number, key))
	}
	return l.Ledger.Charge(ctx, id, m, key, cost)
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
	_, err = l.Ledger.Charge(t.Context(), h.team.Request.Key, team.Member{ID: "worker-9"}, "k", &types.CostInfo{TotalCost: 1})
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
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	searches := 0
	tt, h := elsewhereTest(t, fmt.Sprintf(teamStep, ""), investigate, func(d *CompositionExecutorDeps) {
		withFn(t, d, func(ctx context.Context, _, _ string) (json.RawMessage, error) {
			searches++
			cancel(teamhost.ErrHandBack)
			return json.RawMessage(`{"lines":3}`), ctx.Err()
		})
	})
	_, err := tt.run(t)
	require.NoError(t, err)
	lead, worker := h.queue[0], h.queue[1]
	_, err = tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: h.team, Member: lead})
	require.NoError(t, err)
	h.queue = nil
	res, err := tt.stage.RunTeamMember(ctx, &teamhost.Job{Team: h.team, Member: worker})
	require.NoError(t, err, "the host has nothing to report")
	assert.True(t, res.Started)
	assert.Equal(t, team.MemberDue, res.Member.Status)
	require.Len(t, h.queue, 1, "the host is told that it is due")
	assert.Len(t, tt.model.asked["solve/worker-1"], 2)

	again, err := tt.stage.RunTeamMember(ctx, &teamhost.Job{Team: h.team, Member: h.queue[0]})
	require.NoError(t, err)
	assert.False(t, again.Started, "an instance that shuts down takes nobody on")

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

// What ctx says already counts before anything starts, and not once a goroutine has come to it.
func TestTeamElsewhere_CanceledBefore(t *testing.T) {
	for range 200 {
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(teamhost.ErrHandBack)
		own, handBack, stop := untilCutOff(ctx)
		require.True(t, handBack())
		require.NoError(t, own.Err())
		stop()

		ctx, cancel = context.WithCancelCause(t.Context())
		cancel(nil)
		own, _, stop = untilCutOff(ctx)
		require.ErrorIs(t, own.Err(), context.Canceled)
		stop()
	}
}
