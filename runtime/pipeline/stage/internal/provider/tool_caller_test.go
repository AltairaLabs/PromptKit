package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// callingExecutor runs the tool "program", which calls other tools, and the tools
// it calls, which answer with their arguments.
type callingExecutor struct {
	program func(ctx context.Context, call tools.ToolCall)
	mu      sync.Mutex
	ran     []string
	nested  bool // a tool called by the program could call tools too
}

func (e *callingExecutor) Name() string { return "calling" }
func (e *callingExecutor) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, errors.New("called without its call")
}
func (e *callingExecutor) ExecuteCallAsync(
	ctx context.Context, _ *tools.ToolDescriptor, call tools.ToolCall,
) (*tools.ToolExecutionResult, error) {
	switch call.Name {
	case "program":
		e.program(ctx, call)
		return &tools.ToolExecutionResult{Status: tools.ToolStatusComplete, Content: json.RawMessage(`"done"`)}, nil
	case "later":
		return &tools.ToolExecutionResult{Status: tools.ToolStatusPending, PendingInfo: &tools.PendingToolInfo{}}, nil
	case "broken":
		return nil, errors.New("it broke")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.nested = e.nested || call.CallTool != nil
	e.ran = append(e.ran, call.ID+" "+call.Name+string(call.Args))
	return &tools.ToolExecutionResult{Status: tools.ToolStatusComplete, Content: call.Args}, nil
}

type nestedHook struct{ hooks.ToolHook }

func (nestedHook) Name() string { return "nested" }
func (nestedHook) BeforeExecution(_ context.Context, req hooks.ToolRequest) hooks.Decision {
	if req.Name == "denied" {
		return hooks.Deny("not today")
	}
	return hooks.Allow
}
func (nestedHook) AfterExecution(context.Context, hooks.ToolRequest, hooks.ToolResponse) hooks.Decision {
	return hooks.Allow
}

// callingTurn is a turn of a runner whose tool "program" does program.
func callingTurn(
	t *testing.T, policy *pipeline.ToolPolicy, program func(ctx context.Context, call tools.ToolCall),
) (*ToolTurn, *callingExecutor) {
	t.Helper()
	exec := &callingExecutor{program: program}
	registry := tools.NewRegistry()
	registry.RegisterExecutor(exec)
	for _, name := range []string{"program", "lookup", "later", "broken", "denied", "approved", "hidden", "blocked"} {
		require.NoError(t, registry.Register(&tools.ToolDescriptor{
			Name: name, Description: name, InputSchema: json.RawMessage(`{"type":"object"}`), Mode: "calling"}))
	}
	r := &ToolRunner{
		Registry: registry, Policy: func() *pipeline.ToolPolicy { return policy },
		HookRegistry: hooks.NewRegistry(hooks.WithToolHook(nestedHook{})),
		Config: ToolRunnerConfig{ApprovalChecker: func(_ context.Context, _, name string, _ map[string]any) *tools.PendingToolInfo {
			if name == "approved" {
				return &tools.PendingToolInfo{Reason: "ask"}
			}
			return nil
		}},
		Availability: func(called []*tools.ToolDescriptor, excluded map[string]bool) RoundRefusals {
			return RefuseAmong(called, func(name string) (string, bool) {
				return NotAvailableRefusal(name), name == "hidden" || excluded[name]
			})
		},
	}
	return r.NewTurn(nil, 10), exec
}

func programCall(id string) types.MessageToolCall {
	return types.MessageToolCall{ID: id, Name: "program", Args: json.RawMessage(`{"id":"` + id + `"}`)}
}

// A tool's calls are held to everything the model's are.
func TestCallTool_IsHeldToTheModelsRules(t *testing.T) {
	got := map[string]string{}
	turn, exec := callingTurn(t, &pipeline.ToolPolicy{Blocklist: []string{"blocked"}}, func(ctx context.Context, call tools.ToolCall) {
		for _, name := range []string{"lookup", "missing", "hidden", "excluded", "blocked", "denied", "approved", "later", "broken"} {
			args := json.RawMessage(`{"n":1}`)
			if name == "excluded" {
				name, args = "lookup", nil
			}
			result := call.CallTool(ctx, name, args)
			got[result.ID+" "+name] = result.Error
			if result.Error == "" {
				got[result.ID+" "+name] = "ok " + result.GetTextContent()
			}
		}
	})
	out := turn.RunRound(t.Context(), []types.MessageToolCall{programCall("p")}, RoundRef{Round: 1})

	require.NoError(t, out.Err)
	require.Len(t, out.Results, 1, "the model is given the program's result alone")
	assert.Empty(t, out.Pending)
	assert.Equal(t, map[string]string{
		"p.1 lookup":   "ok {\n  \"n\": 1\n}",
		"p.2 missing":  "tool not found: missing",
		"p.3 hidden":   NotAvailableRefusal("hidden"),
		"p.4 lookup":   "ok {}",
		"p.5 blocked":  "Tool blocked is blocked by policy",
		"p.6 denied":   "Tool denied blocked by hook: not today",
		"p.7 approved": "tool approved cannot be called by another tool: it needs approval",
		"p.8 later":    "tool later cannot be called by another tool: its result comes later",
		"p.9 broken":   "it broke",
	}, got)
	assert.Equal(t, []string{`p.1 lookup{"n":1}`, `p.4 lookup{}`}, exec.ran)
	assert.False(t, exec.nested, "a tool called by a tool calls none itself")
}

// Calls a tool makes count toward the turn's cap, made at the same time or not,
// and the turn's exclusions hold for them.
func TestCallTool_CountsTowardTheTurnsCap(t *testing.T) {
	var mu sync.Mutex
	results := map[string]int{}
	turn, exec := callingTurn(t, &pipeline.ToolPolicy{MaxToolCallsPerTurn: 6}, func(ctx context.Context, call tools.ToolCall) {
		var wg sync.WaitGroup
		for i := range 10 {
			wg.Go(func() {
				result := call.CallTool(ctx, "lookup", json.RawMessage(fmt.Sprintf(`{"n":%d}`, i)))
				hidden := call.CallTool(ctx, "broken", nil)
				mu.Lock()
				defer mu.Unlock()
				results[result.Error]++
				results[hidden.Error]++
			})
		}
		wg.Wait()
	})
	turn.Excluded["broken"] = true
	out := turn.RunRound(t.Context(), []types.MessageToolCall{programCall("p"), programCall("q")}, RoundRef{Round: 1})

	require.NoError(t, out.Err)
	assert.True(t, out.OfferExhausted)
	assert.Len(t, exec.ran, 4, "six calls, less the two programs")
	assert.Equal(t, map[string]int{
		"": 4, "Tool lookup not executed: the tool call limit for this turn is reached": 16, NotAvailableRefusal("broken"): 20,
	}, results)
}

func TestCallTool_CountsTowardTheWorkflowsLimit(t *testing.T) {
	var got []string
	turn, exec := callingTurn(t, nil, func(ctx context.Context, call tools.ToolCall) {
		for range 3 {
			got = append(got, call.CallTool(ctx, "lookup", nil).Error)
		}
	})
	limited, machine := limitedRunner(t, 3, ToolRunnerConfig{})
	turn.r.StateResolver = limited.StateResolver
	out := turn.RunRound(t.Context(), []types.MessageToolCall{programCall("p")}, RoundRef{Round: 1})
	require.NoError(t, out.Err)
	assert.Len(t, exec.ran, 3)
	assert.Equal(t, []string{"", "", ""}, got)
	require.Error(t, machine.CheckToolCall(0), "the limit is spent")

	got = nil
	turn.RunRound(t.Context(), []types.MessageToolCall{programCall("q")}, RoundRef{Round: 2})
	assert.Empty(t, got, "the program itself is over the limit")
}

// Each call publishes its own events, which name the call that made it.
func TestCallTool_Events(t *testing.T) {
	bus := events.NewEventBus()
	defer bus.Close()
	var got []string
	bus.SubscribeAll(func(e *events.Event) {
		if d, ok := e.Data.(*events.ToolCallEventData); ok {
			got = append(got, fmt.Sprintf("%s %s parent=%q round=%d", e.Type, d.CallID, d.ParentCallID, d.Round))
		}
	})
	turn, _ := callingTurn(t, nil, func(ctx context.Context, call tools.ToolCall) {
		call.CallTool(ctx, "lookup", nil)
		call.CallTool(ctx, "later", nil)
	})
	turn.r.Emitter = events.NewEmitter(bus, "run", "session", "conv")
	turn.RunRound(t.Context(), []types.MessageToolCall{programCall("p")}, RoundRef{Round: 2})
	bus.Close()
	assert.ElementsMatch(t, []string{
		`tool.call.started p parent="" round=2`,
		`tool.call.started p.1 parent="p" round=2`, `tool.call.completed p.1 parent="p" round=2`,
		`tool.call.started p.2 parent="p" round=2`, `tool.call.failed p.2 parent="p" round=2`,
		`tool.call.completed p parent="" round=2`,
	}, got)
}
