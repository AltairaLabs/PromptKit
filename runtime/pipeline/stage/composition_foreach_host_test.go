package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// eachHost runs the steps of items in turn with one, and keeps what it was asked.
type eachHost struct {
	hostFunc
	each func(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error)
}

func (h eachHost) ExecuteForeach(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
	return h.each(ctx, req)
}

func eachComp(t *testing.T, inner string) *composition.Composition {
	t.Helper()
	var comp composition.Composition
	require.NoError(t, json.Unmarshal([]byte(`{"version": 1, "steps": [{"id": "all", "kind": "foreach",
		"items": "${input.items}", "as": "it", "reduce": {"strategy": "append", "into": "out"}, "step": `+inner+`}]}`), &comp))
	return &comp
}

func runEach(t *testing.T, comp *composition.Composition, host eachHost) (string, error) {
	t.Helper()
	cs := NewCompositionStage("comp", comp, CompositionExecutorDeps{StepExecutor: host})
	sent, err := process(t, cs, NewMessageElement(&types.Message{Role: "user", Content: `{"items":["a","b"]}`}))
	if err != nil {
		return "", err
	}
	return sent[len(sent)-1].Message.Content, nil
}

func TestCompositionForeach_Run(t *testing.T) {
	comp := eachComp(t, `{"kind": "agent", "prompt_task": "p", "input": "${it}"}`)
	host := eachHost{hostFunc: func(req *steps.Request) (*steps.Result, error) {
		return &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(fmt.Sprintf("%q", req.StepID+string(req.Input[1])))}, nil
	}}
	host.each = func(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
		asked, err := req.Requests(1, 1)
		require.NoError(t, err)
		require.Len(t, asked, 1)
		assert.Equal(t, req.RunID+"/all[1]#1", asked[0].Key)
		assert.Equal(t, steps.ForeachItem{StepID: "all[1]", Value: json.RawMessage(`"b"`)}, req.Items[1])
		a, err := req.Run(ctx, 0)
		require.NoError(t, err)
		b, err := req.Run(ctx, 1)
		require.NoError(t, err)
		return &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(fmt.Sprintf("[%s,%s]", a.Output, b.Output))}, nil
	}
	out, err := runEach(t, comp, host)
	require.NoError(t, err)
	assert.JSONEq(t, `{"out":["all[0]a","all[1]b"]}`, out)
}

func TestCompositionForeach_RunResults(t *testing.T) {
	comp := eachComp(t, `{"kind": "agent", "prompt_task": "p", "input": "${it}"}`)
	host := eachHost{hostFunc: func(req *steps.Request) (*steps.Result, error) {
		if req.StepID == "all[0]" {
			return &steps.Result{Status: steps.StatusPending}, nil
		}
		return &steps.Result{Status: steps.StatusFailed, Error: "boom", Final: true}, nil
	}}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	var kept *steps.ForeachRequest
	host.each = func(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
		kept = req
		res, err := req.Run(ctx, 0)
		require.NoError(t, err)
		assert.Equal(t, steps.StatusPending, res.Status)
		res, err = req.Run(canceled, 1)
		require.Error(t, err, "nobody knows: %v", res)
		return &steps.Result{Status: steps.StatusFailed, Error: "gave up"}, nil
	}
	_, err := runEach(t, comp, host)
	require.ErrorContains(t, err, "gave up")
	_, err = kept.Run(context.Background(), 1)
	require.ErrorContains(t, err, "has returned")

	host.each = func(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error) { return req.Run(ctx, 1) }
	_, err = runEach(t, comp, host)
	require.ErrorContains(t, err, `iteration "all[1]": boom`)
}

// A tool's call, an event and an input that does not resolve are not for a worker to take.
func TestCompositionForeach_Requests(t *testing.T) {
	for inner, want := range map[string]error{
		`{"kind": "tool", "tool": "t"}`:                                      steps.ErrUseRun,
		`{"kind": "await_event", "event": "e"}`:                              steps.ErrUseRun,
		`{"kind": "agent", "prompt_task": "p", "input": "${it.nothing.at}"}`: nil,
	} {
		host := eachHost{each: func(_ context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
			_, err := req.Requests(0, 1)
			require.Error(t, err)
			assert.Equal(t, want != nil, errors.Is(err, steps.ErrUseRun), "%s: %v", inner, err)
			return &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`[1,2]`)}, nil
		}}
		out, err := runEach(t, eachComp(t, inner), host)
		require.NoError(t, err)
		assert.JSONEq(t, `{"out":[1,2]}`, out)
	}
}

// sized is a host's own board, and keeps what it is told of its teams.
type sized struct {
	team.Board
	max []int
}

func (s *sized) Create(ctx context.Context, id string, cfg *team.Config) error {
	s.max = append(s.max, cfg.MaxMembers)
	return s.Board.Create(ctx, id, cfg)
}

// A host's board decides how many members a team can have, unless the host has set the limit.
// PromptKit's own takes it from the runtime.
func TestTeam_SizeIsTheBoards(t *testing.T) {
	const adds = `
      solve/lead-1:
        - tool_calls: [{name: team__add, arguments: {role: worker, count: 15}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: none}}}]
      solve/worker-1: {type: text, content: Idle.}
`
	joined := func(board team.Board, limit int) int {
		tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), adds, func(d *CompositionExecutorDeps) {
			d.TeamBoard, d.Limits.TeamMembers = board, limit
		})
		_, err := tt.run(t)
		require.NoError(t, err)
		var added struct{ Members []string }
		require.NoError(t, json.Unmarshal([]byte(tt.model.last(t, "solve/lead-1", 1)), &added))
		return len(added.Members)
	}
	own := func() *sized { return &sized{Board: team.NewBoard(team.NewMemoryJournal())} }
	assert.Equal(t, 8, joined(nil, 0), "10 in all, with the two that start")
	assert.Equal(t, 8, joined(team.NewBoard(team.NewMemoryJournal()), 0))
	host := own()
	assert.Equal(t, 15, joined(host, 0))
	assert.Equal(t, []int{0}, host.max)
	host = own()
	assert.Equal(t, 3, joined(host, 5))
	assert.Equal(t, []int{5}, host.max)
}

// downHost runs steps here until it is down.
type downHost struct{ down bool }

func (h *downHost) ExecuteStep(
	ctx context.Context, _ *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	if h.down {
		return nil, errors.New("the journal is down")
	}
	return inProcess(ctx)
}

// A team goes on once one of its calls is decided. The others still wait when the host then fails.
func TestTeam_KeepsItsOtherCallsWhenTheHostFails(t *testing.T) {
	h := &downHost{}
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: search, arguments: {path: /lead}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /worker}}]
        - {type: text, content: Seen.}
`, func(d *CompositionExecutorDeps) { holding("search")(d); d.StepExecutor = h })
	held, pending := tt.turn(t, nil, goMessage())
	require.Len(t, pending, 2)
	h.down = true
	sent, err := process(t, tt.stage, fromHistory(held), approved(pending[1].CallID, "search", `{"lines":1}`))
	require.ErrorContains(t, err, "the journal is down")
	var open []string
	for i := range sent {
		for _, call := range sent[i].Meta.PendingTools {
			open = append(open, call.CallID)
		}
	}
	assert.Equal(t, []string{pending[0].CallID}, open)
}

// The call of a tool step counted when the host was given it. One the run does not know of counts
// when the host reports it, once.
func TestCompositionForeach_WorkCountsOnce(t *testing.T) {
	calls := new(countedCalls)
	deps := &CompositionExecutorDeps{ToolCallRecorder: calls, collected: &turnCollector{}}
	run := &compositionRun{ID: "r", Cleared: map[string]bool{"all[a]#1": true, "all[b]#1": false}, Unkept: map[string]bool{"all[d]#1": true}}
	did := func(key string) steps.Work {
		return steps.Work{Key: key, ToolCalls: []types.NestedToolCall{{Name: "t", Ran: true}, {Name: "t"}}}
	}
	assert.False(t, run.settleWork(deps, []steps.Work{did("r/all[a]#1")}))
	assert.Zero(t, int(*calls))
	run.settleWork(deps, []steps.Work{did("r/all[b]#1"), did("r/all[c]#1"), did("r/all[c]#1"), did("r/all[d]#1"), did("other/all[e]#1")})
	assert.Equal(t, 2, int(*calls))
	assert.Len(t, deps.collected.take().calls, 6, "those of a, b and c")
}

// What a worker can be given: a parallel's branches, unless one tries again by itself, and a step
// that tries again, as the foreach's own attempts.
func TestCompositionForeach_RequestsOfBranches(t *testing.T) {
	const branches = `{"kind": "parallel", "reduce": {"strategy": "append", "into": "r"}, "branches": [
		{"id": "x", "kind": "agent", "prompt_task": "p", "input": "${it}"},
		{"id": "y", "kind": "agent", "prompt_task": "p", "input": "${it}"%s}]}`
	const retry = `, "modifiers": {"retry": {}}`
	for inner, want := range map[string][]string{
		fmt.Sprintf(branches, ""):    {"all[1].x", "all[1].y"},
		fmt.Sprintf(branches, retry): nil,
		`{"kind": "agent", "prompt_task": "p", "input": "${it}"` + retry + `}`: {"all[1]"},
	} {
		host := eachHost{each: func(_ context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
			asked, err := req.Requests(1, 3)
			var paths []string
			for _, r := range asked {
				paths = append(paths, r.StepID)
				assert.Equal(t, 3, r.Attempt)
			}
			assert.Equal(t, want, paths)
			assert.Equal(t, want == nil, errors.Is(err, steps.ErrUseRun))
			return &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`[1,2]`)}, nil
		}}
		_, err := runEach(t, eachComp(t, inner), host)
		require.NoError(t, err)
	}
}

// A foreach whose steps have an exit gate needs the host's word that each passed. What Run ran has
// it.
func TestCompositionForeach_Gate(t *testing.T) {
	const gate = `"termination": {"gate": {"tool": "check", "args": {}, "pass": {"path": "${gate.output}", "op": "equals", "value": 1}}}`
	gated := `{"kind": "agent", "prompt_task": "p", "input": "${it}", ` + gate + `}`
	branch := `{"kind": "parallel", "reduce": {"strategy": "append", "into": "r"}, "branches": [
		{"id": "x", "kind": "agent", "prompt_task": "p", "input": "${it}"}, {"id": "y", ` + gated[1:] + `]}`
	plain := `{"kind": "agent", "prompt_task": "p", "input": "${it}"}`
	for inner, needs := range map[string]bool{gated: true, branch: true, plain: false} {
		for _, passed := range []bool{true, false} {
			host := eachHost{
				hostFunc: func(*steps.Request) (*steps.Result, error) {
					return &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`1`), GatePassed: true}, nil
				},
				each: func(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
					res, err := req.Run(ctx, 0)
					require.NoError(t, err)
					assert.Equal(t, needs, res.GatePassed)
					return &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`[1,2]`), GatePassed: passed}, nil
				},
			}
			_, err := runEach(t, eachComp(t, inner), host)
			if needs && !passed {
				require.ErrorIs(t, err, errGateNotRun)
			} else {
				require.NoError(t, err)
			}
		}
	}
}

// The host is told what is left to spend, and a failure it passes on is the one that Run had.
func TestCompositionForeach_CostLeftAndFailure(t *testing.T) {
	for limit, want := range map[float64]*float64{0: nil, 2: new(2.0)} {
		host := eachHost{
			hostFunc: func(*steps.Request) (*steps.Result, error) {
				return &steps.Result{Status: steps.StatusFailed, Error: "spent", Budget: true}, nil
			},
			each: func(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
				assert.Equal(t, want, req.CostLeftUSD)
				res, err := req.Run(ctx, 0)
				require.NoError(t, err)
				assert.False(t, res.GatePassed)
				return &steps.Result{Status: steps.StatusFailed, Error: res.Error}, nil
			},
		}
		cs := NewCompositionStage("comp", eachComp(t, `{"kind": "agent", "prompt_task": "p", "input": "${it}"}`),
			CompositionExecutorDeps{StepExecutor: host, ToolPolicy: &pipeline.ToolPolicy{MaxCostUSD: limit}})
		_, err := process(t, cs, NewMessageElement(&types.Message{Role: "user", Content: `{"items":["a"]}`}))
		require.ErrorIs(t, err, limits.ErrBudgetExhausted)
	}
}

// A paused run lists once each what it waits for, whether or not it came to it this time.
func TestCompositionRun_KeepWaiting(t *testing.T) {
	call := waitingCall{ID: "c"}
	run := &compositionRun{
		ID:      "r",
		Waiting: map[string]*waitingCalls{"a#1": {Calls: []waitingCall{call}}, "b#2": {Calls: []waitingCall{call}}, "over#1": {}},
		Awaits:  map[string]string{"x#1": "go", "y#1": "go", "had#1": "go", "over#1": "go"},
		Done:    map[string]*stepOutcome{"over#1": {}},
		events:  map[string]json.RawMessage{"had": json.RawMessage(`1`)},
	}
	suspended := &engine.SuspendedError{Waiting: []engine.WaitingStep{
		{StepID: "a", Attempt: 1, Err: &callsPendingError{calls: []waitingCall{call}}},
		{StepID: "b", Attempt: 2, Err: stepPendingError{}}, // the host failed: its call is kept
		{StepID: "x", Attempt: 1, Err: stepPendingError{}},
	}}
	run.keepWaiting(suspended)
	assert.Len(t, openCalls(suspended), 2)
	var listed []string
	for _, step := range run.unfinishedSteps(suspended) {
		listed = append(listed, step.Key+" "+step.Event)
	}
	assert.Equal(t, []string{"r/b#2 ", "r/x#1 go", "r/y#1 go"}, listed)

	run.handed = map[string]types.WaitingStep{"x#1": {Key: "r/x#1"}}
	left := run.leftWaiting()
	require.Len(t, left.steps, 2)
	assert.Equal(t, "y", left.steps[1].StepID)
	assert.Equal(t, "go", left.steps[1].Event)
}
