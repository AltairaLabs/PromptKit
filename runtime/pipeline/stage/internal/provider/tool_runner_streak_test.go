package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// projectExec is a project a turn edits: "write" changes it, "check" and
// "status" report it. "status" always gives the same answer. A round's calls
// run concurrently, so the version is atomic.
type projectExec struct{ version atomic.Int64 }

func (e *projectExec) Name() string { return "project" }

func (e *projectExec) Execute(
	_ context.Context, d *tools.ToolDescriptor, _ json.RawMessage,
) (json.RawMessage, error) {
	switch d.Name {
	case "write":
		e.version.Add(1)
		return json.RawMessage(`"written"`), nil
	case "check":
		return json.RawMessage(fmt.Sprintf(`"version %d"`, e.version.Load())), nil
	}
	return json.RawMessage(`"idle"`), nil
}

// projectTurn starts a turn over the project's tools under policy.
func projectTurn(t *testing.T, policy *pipeline.ToolPolicy) *ToolTurn {
	t.Helper()
	registry := tools.NewRegistry()
	registry.RegisterExecutor(&projectExec{})
	for _, name := range []string{"write", "check", "status"} {
		require.NoError(t, registry.Register(&tools.ToolDescriptor{
			Name: name, Description: name, InputSchema: json.RawMessage(`{"type":"object"}`), Mode: "project",
		}))
	}
	return (&ToolRunner{Registry: registry, Policy: func() *pipeline.ToolPolicy { return policy }}).NewTurn(nil, 50)
}

func projectCall(id, name string) types.MessageToolCall {
	return types.MessageToolCall{ID: id, Name: name, Args: json.RawMessage(`{}`)}
}

// answered returns each result's text, in order.
func answered(results []types.Message) []string {
	out := make([]string, len(results))
	for i := range results {
		out[i] = results[i].ToolResult.GetTextContent()
	}
	return out
}

func repeatedText(name string, times int) string {
	return fmt.Sprintf(`Repeated call ignored: %q has been called %d times with identical arguments and was NOT `+
		"executed again — the result will not change. Stop repeating this exact call: change the "+
		"arguments, use a different tool, or finish the task.", name, times)
}

// write(a) → check → write(b) → check → …: each check sees a project the
// turn changed and answers differently, so repeating it is not a loop (#3098).
// The default threshold, 3, compares the two answers before a third call.
func TestToolTurn_RepeatWithAChangedResultIsNotALoop(t *testing.T) {
	turn := projectTurn(t, &pipeline.ToolPolicy{})
	ctx := context.Background()

	for n := 1; n <= 4; n++ {
		write := types.MessageToolCall{
			ID: fmt.Sprintf("w%d", n), Name: "write", Args: json.RawMessage(fmt.Sprintf(`{"n":%d}`, n)),
		}
		out := turn.RunRound(ctx, []types.MessageToolCall{write}, RoundRef{Round: 2*n - 1})
		require.NoError(t, out.Err)
		assert.Equal(t, []string{"written"}, answered(out.Results))

		out = turn.RunRound(ctx, []types.MessageToolCall{projectCall(fmt.Sprintf("c%d", n), "check")},
			RoundRef{Round: 2 * n})
		require.NoError(t, out.Err, "check %d", n)
		assert.False(t, out.Nudged, "check %d", n)
		assert.Equal(t, []string{fmt.Sprintf("version %d", n)}, answered(out.Results), "check %d", n)
	}
}

// A repeat whose answer has not changed is a loop, whatever calls come
// between: here a whole round repeated verbatim, and a call to a tool the
// model may not call.
func TestToolTurn_RepeatWithTheSameResultIsALoop(t *testing.T) {
	t.Run("a round repeated verbatim", func(t *testing.T) {
		turn := projectTurn(t, &pipeline.ToolPolicy{MaxIdenticalToolCalls: 3})
		ctx := context.Background()
		round := func(n int) RoundOutcome {
			return turn.RunRound(ctx, []types.MessageToolCall{
				projectCall(fmt.Sprintf("c%d", n), "check"), projectCall(fmt.Sprintf("s%d", n), "status"),
			}, RoundRef{Round: n})
		}
		// Round 1's two first answers are new beside each other, so each
		// run starts again in round 2; from there nothing is new.
		for n := 1; n <= 3; n++ {
			assert.Equal(t, []string{"version 0", "idle"}, answered(round(n).Results), "round %d", n)
		}

		fourth := round(4)
		assert.True(t, fourth.Nudged)
		assert.Equal(t, []string{repeatedText("check", 3), repeatedText("status", 3)}, answered(fourth.Results))

		fifth := round(5)
		require.Error(t, fifth.Err)
		assert.True(t, fifth.Stop)
	})

	t.Run("a refused call between", func(t *testing.T) {
		turn := projectTurn(t, &pipeline.ToolPolicy{Blocklist: []string{"write"}})
		ctx := context.Background()

		for round := 1; round <= 2; round++ {
			out := turn.RunRound(ctx, []types.MessageToolCall{
				projectCall(fmt.Sprintf("c%d", round), "check"),
				{ID: fmt.Sprintf("w%d", round), Name: "write", Args: json.RawMessage(fmt.Sprintf(`{"n":%d}`, round))},
			}, RoundRef{Round: round})
			assert.Equal(t, "version 0", answered(out.Results)[0], "round %d", round)
		}
		out := turn.RunRound(ctx, []types.MessageToolCall{projectCall("c3", "check")}, RoundRef{Round: 3})

		assert.True(t, out.Nudged, "a refused write never ran, so it changed nothing, whatever its arguments")
		assert.Equal(t, []string{repeatedText("check", 3)}, answered(out.Results))
	})
}

// Identical calls in one round have no answers yet to compare: they count as
// repeats of the last answer, as before.
func TestToolTurn_IdenticalCallsInOneRoundCount(t *testing.T) {
	turn := projectTurn(t, &pipeline.ToolPolicy{MaxIdenticalToolCalls: 3})

	out := turn.RunRound(context.Background(), []types.MessageToolCall{
		projectCall("c1", "check"), projectCall("c2", "check"), projectCall("c3", "check"),
	}, RoundRef{Round: 1})

	assert.True(t, out.Nudged)
	assert.Equal(t, []string{"version 0", "version 0", repeatedText("check", 3)}, answered(out.Results))
}

// A call over max_tool_calls_per_turn did not run: it does not count toward
// the breaker.
func TestToolTurn_OverBudgetCallDoesNotCountTowardTheRepeat(t *testing.T) {
	turn := projectTurn(t, &pipeline.ToolPolicy{MaxIdenticalToolCalls: 2, MaxToolCallsPerTurn: 1})

	out := turn.RunRound(context.Background(), []types.MessageToolCall{
		projectCall("w1", "write"), projectCall("c1", "check"), projectCall("c2", "check"),
	}, RoundRef{Round: 1})

	assert.False(t, out.Nudged, "neither check ran, so neither is a repeat")
	assert.Equal(t, []string{"written",
		"Tool check not executed: the tool call limit for this turn is reached",
		"Tool check not executed: the tool call limit for this turn is reached"}, answered(out.Results))
}

// A check polled until its answer repeated still runs again once another
// call has done something new: the poll's run is stale, and the check sees
// the change.
func TestToolTurn_ARepeatedAnswerGoesStaleAfterANewOne(t *testing.T) {
	turn := projectTurn(t, &pipeline.ToolPolicy{})
	ctx := context.Background()
	run := func(round int, call types.MessageToolCall) RoundOutcome {
		return turn.RunRound(ctx, []types.MessageToolCall{call}, RoundRef{Round: round})
	}
	write := func(id, n string) types.MessageToolCall {
		return types.MessageToolCall{ID: id, Name: "write", Args: json.RawMessage(`{"n":` + n + `}`)}
	}

	run(1, write("w1", "1"))
	assert.Equal(t, []string{"version 1"}, answered(run(2, projectCall("c1", "check")).Results))
	assert.Equal(t, []string{"version 1"}, answered(run(3, projectCall("c2", "check")).Results))
	run(4, write("w2", "2"))
	out := run(5, projectCall("c3", "check"))

	assert.False(t, out.Nudged)
	assert.Equal(t, []string{"version 2"}, answered(out.Results))
}

// A call held pending in every round of a realtime turn is a loop: a held
// call's answer is "pending" each time.
func TestToolTurn_AHeldCallRepeatedPastPendingIsALoop(t *testing.T) {
	turn := pastPendingTurn(t, 50)
	ctx := context.Background()
	held := func(round int) RoundOutcome {
		return turn.RunRoundPastPending(ctx, []types.MessageToolCall{
			{ID: fmt.Sprintf("h%d", round), Name: "probe", Args: json.RawMessage(`{}`)},
		}, RoundRef{Round: round})
	}

	for round := 1; round <= 2; round++ {
		out := held(round)
		require.Len(t, out.Pending, 1, "round %d holds its call", round)
		assert.False(t, out.Nudged)
	}
	third := held(3)

	assert.True(t, third.Nudged)
	assert.Empty(t, third.Pending, "the looping call is not held again")
	assert.Equal(t, []string{repeatedText("probe", 3)}, answered(third.Results))
}

// The calls of one round run together, so their order in it does not decide
// anything: a new answer in a round makes only earlier rounds' runs stale.
func TestToolTurn_ARoundsCallOrderDoesNotMatter(t *testing.T) {
	for name, order := range map[string][]string{"check first": {"check", "write"}, "write first": {"write", "check"}} {
		t.Run(name, func(t *testing.T) {
			turn := projectTurn(t, &pipeline.ToolPolicy{MaxIdenticalToolCalls: 2})
			ctx := context.Background()
			calls := func(round int) []types.MessageToolCall {
				var out []types.MessageToolCall
				for _, n := range order {
					args := `{}`
					if n == "write" {
						args = fmt.Sprintf(`{"n":%d}`, round)
					}
					out = append(out, types.MessageToolCall{ID: fmt.Sprintf("%s%d", n, round), Name: n,
						Args: json.RawMessage(args)})
				}
				return out
			}

			turn.RunRound(ctx, calls(1), RoundRef{Round: 1})
			second := turn.RunRound(ctx, calls(2), RoundRef{Round: 2})

			assert.False(t, second.Nudged, "the write in round 1 was new, so round 2's check runs")
		})
	}
}

// A run that went stale starts again at one: after a new answer, the check
// gets MaxIdenticalToolCalls - 1 more runs before it is a loop.
func TestToolTurn_AStaleRunStartsAgain(t *testing.T) {
	turn := projectTurn(t, &pipeline.ToolPolicy{})
	ctx := context.Background()
	check := func(round int) RoundOutcome {
		return turn.RunRound(ctx, []types.MessageToolCall{projectCall(fmt.Sprintf("c%d", round), "check")},
			RoundRef{Round: round})
	}

	check(1)
	check(2)
	turn.RunRound(ctx, []types.MessageToolCall{projectCall("s", "status")}, RoundRef{Round: 3})
	assert.False(t, check(4).Nudged, "status's first answer was new: the check runs")
	assert.False(t, check(5).Nudged, "its run started again at one, so a second run is allowed")
	assert.True(t, check(6).Nudged, "a third call with no new answer since is a loop")
}

// A call's own first answer is new, but it does not make its own run stale:
// the same call next, with nothing else new, extends its run, and the third
// in a row is a loop.
func TestToolTurn_ACallsOwnNewAnswerKeepsItsRunCurrent(t *testing.T) {
	turn := projectTurn(t, &pipeline.ToolPolicy{})
	ctx := context.Background()
	check := func(round int) RoundOutcome {
		return turn.RunRound(ctx, []types.MessageToolCall{projectCall(fmt.Sprintf("c%d", round), "check")},
			RoundRef{Round: round})
	}

	assert.Equal(t, []string{"version 0"}, answered(check(1).Results))
	assert.Equal(t, []string{"version 0"}, answered(check(2).Results))
	third := check(3)

	assert.True(t, third.Nudged)
	assert.Equal(t, []string{repeatedText("check", 3)}, answered(third.Results))
}
