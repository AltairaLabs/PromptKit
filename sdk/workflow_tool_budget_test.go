package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// budgetTurnRepo scripts the LLM by call order rather than turn number: the
// first provider round asks for two tools, every later round replies with text
// so the loop terminates.
type budgetTurnRepo struct {
	mu    sync.Mutex
	calls int
}

func (r *budgetTurnRepo) GetResponse(ctx context.Context, p mock.ResponseParams) (string, error) {
	t, err := r.GetTurn(ctx, p)
	if err != nil {
		return "", err
	}
	return t.Content, nil
}

func (r *budgetTurnRepo) GetTurn(_ context.Context, _ mock.ResponseParams) (*mock.Turn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.calls == 1 {
		return &mock.Turn{
			Type:    "tool_calls",
			Content: "Noting both.",
			ToolCalls: []mock.ToolCall{
				{Name: "note", Arguments: map[string]any{"text": "one"}},
				{Name: "note", Arguments: map[string]any{"text": "two"}},
			},
		}, nil
	}
	return &mock.Turn{Type: "text", Content: "Done."}, nil
}

// A workflow whose engine.budget caps tool calls at 2.
const toolBudgetPackJSON = `{
	"$schema": "https://promptpack.org/schema/2025.1/promptpack.schema.json",
	"schema_version": "2025.1",
	"id": "tool-budget-pack",
	"version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {
		"work_prompt": {
			"id": "work_prompt", "name": "Work", "description": "does work",
			"version": "1.0.0", "system_template": "You work.", "tools": ["note"]
		},
		"done_prompt": {
			"id": "done_prompt", "name": "Done", "description": "finishes",
			"version": "1.0.0", "system_template": "You are done."
		}
	},
	"tools": {
		"note": {"name": "note", "description": "record a note",
			"parameters": {"type": "object", "properties": {"text": {"type": "string"}}}}
	},
	"workflow": {
		"version": 1,
		"entry": "work",
		"engine": {"budget": {"max_tool_calls": 2}},
		"states": {
			"work": {"prompt_task": "work_prompt", "on_event": {"Finish": "done"}},
			"done": {"prompt_task": "done_prompt"}
		}
	}
}`

func writeToolBudgetPack(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "budget.pack.json")
	require.NoError(t, os.WriteFile(p, []byte(toolBudgetPackJSON), 0o600))
	return p
}

// RFC 0009's max_tool_calls, end to end. This is the seam the old unit tests
// could not see: machine_test.go called IncrementToolCalls directly, so the
// budget check was covered while the counter had no production caller at all
// and the limit could never fire.
func TestWorkflow_ToolCallsCountTowardBudget(t *testing.T) {
	packPath := writeToolBudgetPack(t)
	// NewToolProvider, not NewProvider: the plain mock never emits tool calls,
	// so a budget test built on it would pass by measuring nothing.
	provider := mock.NewToolProviderWithRepository("mock", "mock-model", false, &budgetTurnRepo{})

	// engine.budget limits a run only under UsePackLimits (RFC 0020).
	wc, err := OpenWorkflow(packPath, WithSkipSchemaValidation(), WithProvider(provider),
		WithLimits(Limits{UsePackLimits: true}))
	require.NoError(t, err)
	defer wc.Close()

	var noted []string
	var mu sync.Mutex
	wc.ActiveConversation().OnTool("note", func(args map[string]any) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		noted = append(noted, args["text"].(string))
		return map[string]any{"ok": true}, nil
	})

	_, err = wc.Send(context.Background(), "note two things")
	require.NoError(t, err)

	mu.Lock()
	require.Len(t, noted, 2, "both tools must actually run — otherwise the count proves nothing")
	mu.Unlock()

	assert.Equal(t, 2, wc.Context().TotalToolCalls,
		"executed tool calls must reach the workflow context")

	// Budget is 2 and 2 have run, so the next transition must refuse.
	_, err = wc.Transition("Finish")
	require.Error(t, err)
	require.ErrorIs(t, err, workflow.ErrBudgetExhausted)

	var budgetErr *workflow.BudgetExhaustedError
	require.ErrorAs(t, err, &budgetErr)
	assert.Equal(t, workflow.BudgetLimitToolCalls, budgetErr.Limit)
	assert.Equal(t, 2, budgetErr.Current)
	assert.Equal(t, 2, budgetErr.Max)
	assert.Equal(t, "work", wc.CurrentState(), "an exhausted budget must not advance the state")
}

// recordingInner counts forwarded calls for the holder delegation test.
type recordingInner struct {
	workflowStateResolver
	got []int
}

func (r *recordingInner) RecordToolCalls(n int) { r.got = append(r.got, n) }

// The holder is what the pipeline installs, so a RecordToolCalls that stops at
// the holder reaches no workflow at all — the exact shape of the bug being
// fixed here, one layer up.
func TestWorkflowResolverHolder_RecordToolCallsDelegates(t *testing.T) {
	inner := &recordingInner{}
	holder := &workflowResolverHolder{}
	holder.set(inner)

	holder.RecordToolCalls(3)

	assert.Equal(t, []int{3}, inner.got, "the holder must forward the count to the inner resolver")
}

func TestWorkflowResolverHolder_RecordToolCallsIsSafeWhenUnset(t *testing.T) {
	var nilHolder *workflowResolverHolder
	empty := &workflowResolverHolder{}
	plain := &workflowResolverHolder{}
	plain.set(&workflowStateResolver{}) // inner without a RecordToolCalls method

	require.NotPanics(t, func() {
		nilHolder.RecordToolCalls(1)
		empty.RecordToolCalls(1)
		plain.RecordToolCalls(1)
	})
}

// compositionBudgetPackJSON: the entry state is a composition whose agent
// step calls note twice (budgetTurnRepo) and whose tool step calls it once,
// under a workflow budget of 2 tool calls.
const compositionBudgetPackJSON = `{
	"id": "composition-budget-pack", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {
		"work_prompt": {"id": "work_prompt", "name": "Work", "version": "1.0.0",
			"system_template": "You work.", "tools": ["note"]},
		"done_prompt": {"id": "done_prompt", "name": "Done", "version": "1.0.0", "system_template": "Done."}
	},
	"tools": {
		"note": {"name": "note", "description": "record a note",
			"parameters": {"type": "object", "properties": {"text": {"type": "string"}}}}
	},
	"workflow": {
		"version": 1, "entry": "compose",
		"engine": {"budget": {"max_tool_calls": 2}},
		"states": {
			"compose": {"orchestration": "composition", "composition": "flow", "on_event": {"Finish": "done"}},
			"done": {"prompt_task": "done_prompt"}
		}
	},
	"compositions": {"flow": {"version": 1,
		"steps": [
			{"id": "ag", "kind": "agent", "prompt_task": "work_prompt", "input": "${input}", "tools": ["note"], "termination": {"max_steps": 50}},
			{"id": "t", "kind": "tool", "tool": "note", "args": {"text": "three"}, "depends_on": ["ag"]}
		],
		"output": "t"}}
}`

// noteExecutor runs note and records each call's text.
type noteExecutor struct {
	mu    sync.Mutex
	texts []string
}

func (e *noteExecutor) Name() string { return "local" }

func (e *noteExecutor) Execute(_ context.Context, _ *tools.ToolDescriptor, args json.RawMessage) (json.RawMessage, error) {
	var in struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(args, &in)
	e.mu.Lock()
	e.texts = append(e.texts, in.Text)
	e.mu.Unlock()
	return json.RawMessage(`{"ok":true}`), nil
}

// The tool calls a composition's steps make count toward the enclosing
// workflow's tool-call limit (#1785, #2955), and stop the composition at it
// (RFC 0020 rule 3): the agent step's two calls run, and the tool step, which
// would be the third, fails with the limit's error without running.
func TestWorkflow_CompositionStepCallsStopAtTheLimit(t *testing.T) {
	provider := mock.NewToolProviderWithRepository("mock", "mock-model", false, &budgetTurnRepo{})
	// engine.budget limits a run only under UsePackLimits (RFC 0020).
	wc, err := OpenWorkflow(createTestPackFile(t, compositionBudgetPackJSON),
		WithSkipSchemaValidation(), WithProvider(provider), WithLimits(Limits{UsePackLimits: true}))
	require.NoError(t, err)
	defer wc.Close()
	exec := &noteExecutor{}
	wc.ActiveConversation().ToolRegistry().RegisterExecutor(exec)

	_, err = wc.Send(context.Background(), "go")

	var budgetErr *workflow.BudgetExhaustedError
	require.ErrorAs(t, err, &budgetErr)
	assert.Equal(t, workflow.BudgetExhaustedError{
		Limit: workflow.BudgetLimitToolCalls, Current: 2, Max: 2, CurrentState: "compose",
	}, *budgetErr)
	assert.ErrorIs(t, err, ErrBudgetExhausted)
	exec.mu.Lock()
	assert.ElementsMatch(t, []string{"one", "two"}, exec.texts, "the tool step did not run")
	exec.mu.Unlock()
	assert.Equal(t, 2, wc.Context().TotalToolCalls)
	assert.Equal(t, "compose", wc.CurrentState())
}

// noteLoopProvider calls note, with fresh arguments, every round it is
// offered tools.
type noteLoopProvider struct {
	*mock.ToolProvider
	rounds atomic.Int32
}

func (p *noteLoopProvider) SupportsStreaming() bool { return false }

func (p *noteLoopProvider) PredictWithTools(
	_ context.Context, _ providers.PredictionRequest, offered providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	if offered == nil {
		return providers.PredictionResponse{Content: "done"}, nil, nil
	}
	n := p.rounds.Add(1)
	calls := []types.MessageToolCall{{
		ID: fmt.Sprintf("n-%d", n), Name: "note", Args: []byte(fmt.Sprintf(`{"text":"%d"}`, n)),
	}}
	return providers.PredictionResponse{ToolCalls: calls}, calls, nil
}

// A composition state whose agent step loops stops at exactly the
// workflow's tool-call limit, with budget_exhausted.
func TestWorkflow_CompositionLoopingAgentStepStopsAtTheLimit(t *testing.T) {
	provider := &noteLoopProvider{ToolProvider: mock.NewToolProvider("loop", "loop-model", false, nil)}
	wc, err := OpenWorkflow(createTestPackFile(t, compositionBudgetPackJSON),
		WithSkipSchemaValidation(), WithProvider(provider), WithLimits(Limits{WorkflowMaxToolCalls: 3}))
	require.NoError(t, err)
	defer wc.Close()
	exec := &noteExecutor{}
	wc.ActiveConversation().ToolRegistry().RegisterExecutor(exec)

	_, err = wc.Send(context.Background(), "go")

	var budgetErr *workflow.BudgetExhaustedError
	require.ErrorAs(t, err, &budgetErr, "got %v", err)
	assert.Equal(t, workflow.BudgetExhaustedError{
		Limit: workflow.BudgetLimitToolCalls, Current: 3, Max: 3, CurrentState: "compose",
	}, *budgetErr)
	assert.Equal(t, limits.LimitMaxToolCalls, limits.ExhaustedLimit(err))
	exec.mu.Lock()
	assert.Equal(t, []string{"1", "2", "3"}, exec.texts, "exactly the limit's calls run")
	exec.mu.Unlock()
	assert.Equal(t, 3, wc.Context().TotalToolCalls)
}

// parallelToolStepsPackJSON: the entry state is a composition whose parallel
// step runs six note tool steps at once.
const parallelToolStepsPackJSON = `{
	"id": "parallel-budget-pack", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {"done_prompt": {"id": "done_prompt", "name": "Done", "version": "1.0.0", "system_template": "Done."}},
	"tools": {
		"note": {"name": "note", "description": "record a note",
			"parameters": {"type": "object", "properties": {"text": {"type": "string"}}}}
	},
	"workflow": {
		"version": 1, "entry": "compose",
		"states": {
			"compose": {"orchestration": "composition", "composition": "flow", "on_event": {"Finish": "done"}},
			"done": {"prompt_task": "done_prompt"}
		}
	},
	"compositions": {"flow": {"version": 1, "output": "p",
		"steps": [{"id": "p", "kind": "parallel",
			"branches": [
				{"id": "b1", "kind": "tool", "tool": "note", "args": {"text": "1"}},
				{"id": "b2", "kind": "tool", "tool": "note", "args": {"text": "2"}},
				{"id": "b3", "kind": "tool", "tool": "note", "args": {"text": "3"}},
				{"id": "b4", "kind": "tool", "tool": "note", "args": {"text": "4"}},
				{"id": "b5", "kind": "tool", "tool": "note", "args": {"text": "5"}},
				{"id": "b6", "kind": "tool", "tool": "note", "args": {"text": "6"}}],
			"reduce": {"strategy": "barrier", "into": "out"}}]}}
}`

// slowNoteExecutor is noteExecutor taking a moment per call, so parallel
// steps overlap.
type slowNoteExecutor struct{ noteExecutor }

func (e *slowNoteExecutor) Execute(
	ctx context.Context, d *tools.ToolDescriptor, args json.RawMessage,
) (json.RawMessage, error) {
	time.Sleep(2 * time.Millisecond)
	return e.noteExecutor.Execute(ctx, d, args)
}

// Parallel tool steps cannot both take the workflow's last tool-call slot:
// exactly the limit's steps run, and the others fail with budget_exhausted.
func TestWorkflow_ParallelToolStepsNeverOverrunTheLimit(t *testing.T) {
	wc, err := OpenWorkflow(createTestPackFile(t, parallelToolStepsPackJSON), WithSkipSchemaValidation(),
		WithProvider(mock.NewToolProvider("mock", "mock-model", false, nil)),
		WithLimits(Limits{WorkflowMaxToolCalls: 3}))
	require.NoError(t, err)
	defer wc.Close()
	exec := &slowNoteExecutor{}
	wc.ActiveConversation().ToolRegistry().RegisterExecutor(exec)

	_, err = wc.Send(context.Background(), "go")

	require.ErrorIs(t, err, ErrBudgetExhausted)
	assert.Equal(t, limits.LimitMaxToolCalls, limits.ExhaustedLimit(err))
	assert.Equal(t, 3, strings.Count(err.Error(), "workflow budget exhausted: max_tool_calls 3 reached limit 3"),
		"each of the three refused steps fails at the limit: %v", err)
	exec.mu.Lock()
	assert.Len(t, exec.texts, 3, "exactly the limit's steps run")
	exec.mu.Unlock()
	assert.Equal(t, 3, wc.Context().TotalToolCalls)
}
