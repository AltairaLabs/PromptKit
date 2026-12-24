package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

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
	defers  bool // the program's own result comes later
	started chan struct{}
	atOnce  int
	most    int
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
		if e.defers {
			return &tools.ToolExecutionResult{Status: tools.ToolStatusPending, PendingInfo: &tools.PendingToolInfo{}}, nil
		}
		return &tools.ToolExecutionResult{Status: tools.ToolStatusComplete, Content: json.RawMessage(`"done"`)}, nil
	case "later":
		return &tools.ToolExecutionResult{Status: tools.ToolStatusPending, PendingInfo: &tools.PendingToolInfo{}}, nil
	case "broken":
		return nil, errors.New("it broke")
	case "wait":
		close(e.started)
		<-ctx.Done()
		return nil, ctx.Err()
	case "slow":
		e.count(1)
		time.Sleep(5 * time.Millisecond)
		e.count(-1)
	case "raw":
		var args struct{ Raw string }
		_ = json.Unmarshal(call.Args, &args)
		return &tools.ToolExecutionResult{Status: tools.ToolStatusComplete, Content: json.RawMessage(args.Raw)}, nil
	case "chart":
		e.ran = append(e.ran, call.ID)
		return &tools.ToolExecutionResult{
			Status: tools.ToolStatusComplete, Content: call.Args, Outputs: []types.PresentedOutput{{ID: "chart"}}}, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.nested = e.nested || call.CallTool != nil
	e.ran = append(e.ran, call.ID+" "+call.Name+string(call.Args))
	return &tools.ToolExecutionResult{Status: tools.ToolStatusComplete, Content: call.Args}, nil
}

func (e *callingExecutor) count(n int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.atOnce += n
	e.most = max(e.most, e.atOnce)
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
	for _, name := range []string{"program", "lookup", "later", "broken", "denied", "approved", "hidden", "blocked", "slow", "chart", "wait", "raw"} {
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

// The workflow's limit covers the program and its calls, made at the same time or
// not. It ends the turn, and is asked no more once it has stopped a call.
func TestCallTool_CountsTowardTheWorkflowsLimit(t *testing.T) {
	var mu sync.Mutex
	var refused []string
	turn, exec := callingTurn(t, nil, func(ctx context.Context, call tools.ToolCall) {
		var wg sync.WaitGroup
		for i := range 10 {
			wg.Go(func() {
				if r := call.CallTool(ctx, "lookup", json.RawMessage(fmt.Sprintf(`{"n":%d}`, i))); r.Error != "" {
					mu.Lock()
					defer mu.Unlock()
					refused = append(refused, r.Error)
				}
			})
		}
		wg.Wait()
	})
	limited, machine := limitedRunner(t, 3, ToolRunnerConfig{})
	resolver := &askedResolver{machineResolver: limited.StateResolver.(*machineResolver)}
	turn.r.StateResolver = resolver
	out := turn.RunRound(t.Context(), []types.MessageToolCall{programCall("p")}, RoundRef{Round: 1})

	assert.True(t, out.Stop)
	assert.Equal(t, limitStopErr(3, 3), out.Err)
	require.Len(t, out.Results, 1)
	assert.Len(t, exec.ran, 2)
	require.Len(t, refused, 8)
	assert.Equal(t, limitRefusalText("lookup", limitStopErr(3, 3)), refused[0])
	assert.Equal(t, 1, resolver.stops)
	assert.Equal(t, limitStopErr(3, 3), machine.CheckToolCall(0), "three calls are recorded")
}

// askedResolver counts the calls the limit stopped.
type askedResolver struct {
	*machineResolver
	stops int
}

func (r *askedResolver) CheckToolCall(admitted int) error {
	err := r.machineResolver.CheckToolCall(admitted)
	if err != nil {
		r.stops++
	}
	return err
}

// Calls made with a reservation are confirmed when they run, and released when they
// do not after all.
func TestCallTool_Reserves(t *testing.T) {
	turn, exec := callingTurn(t, nil, func(ctx context.Context, call tools.ToolCall) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		for range 5 {
			assert.Equal(t, context.Canceled.Error(), call.CallTool(canceled, "lookup", nil).Error)
			assert.Equal(t, NotAvailableRefusal("hidden"), call.CallTool(ctx, "hidden", nil).Error)
		}
		call.CallTool(ctx, "lookup", nil)
	})
	_, resolver := reservingRunner(t, 3, ToolRunnerConfig{})
	turn.r.StateResolver = resolver
	out := turn.RunRound(t.Context(), []types.MessageToolCall{programCall("p")}, RoundRef{Round: 1})
	require.NoError(t, out.Err)
	assert.Len(t, exec.ran, 1)
	assert.Equal(t, 2, resolver.machine.Context().TotalToolCalls, "the program and its lookup")
}

// No more calls run at once than the policy lets the model's.
func TestCallTool_RunsAsManyAtOnceAsThePolicyAllows(t *testing.T) {
	turn, exec := callingTurn(t, &pipeline.ToolPolicy{MaxParallelToolCalls: 2}, func(ctx context.Context, call tools.ToolCall) {
		var wg sync.WaitGroup
		for range 12 {
			wg.Go(func() { call.CallTool(ctx, "slow", nil) })
		}
		wg.Wait()
	})
	turn.RunRound(t.Context(), []types.MessageToolCall{programCall("p")}, RoundRef{Round: 1})
	assert.Equal(t, 2, exec.most)
}

// The calls are recorded on the program's result with the files they presented. That
// is how a resumed turn counts them, and how evals see them.
func TestCallTool_IsRecorded(t *testing.T) {
	var late tools.ToolCaller
	turn, exec := callingTurn(t, &pipeline.ToolPolicy{MaxToolCallsPerTurn: 4}, func(ctx context.Context, call tools.ToolCall) {
		call.CallTool(ctx, "chart", json.RawMessage(`{"n":1}`))
		call.CallTool(ctx, "denied", nil)
		call.CallTool(ctx, "broken", nil)
		late = call.CallTool
	})
	out := turn.RunRound(t.Context(), []types.MessageToolCall{programCall("p")}, RoundRef{Round: 1})
	require.NoError(t, out.Err)
	require.Len(t, out.Results, 1)

	raw, err := json.Marshal(out.Results[0]) // as a store keeps it
	require.NoError(t, err)
	var stored types.Message
	require.NoError(t, json.Unmarshal(raw, &stored))
	assert.Equal(t, []types.NestedToolCall{
		{ID: "p.1", Name: "chart", Args: json.RawMessage(`{"n":1}`), Ran: true, Result: "{\n  \"n\": 1\n}"},
		{ID: "p.2", Name: "denied", Args: json.RawMessage(`{}`), Result: "Tool denied blocked by hook: not today", Error: "Tool denied blocked by hook: not today", ErrorType: types.ToolErrorApproval},
		{ID: "p.3", Name: "broken", Args: json.RawMessage(`{}`), Ran: true, Result: "Tool execution failed: it broke", Error: "it broke", ErrorType: types.ToolErrorExecution},
	}, stored.NestedToolCalls())
	assert.Equal(t, []types.PresentedOutput{{ID: "chart"}}, stored.ToolResult.Outputs)

	assert.Equal(t, errCallReturned.Error(), late(t.Context(), "lookup", nil).Error, "the program is over")
	assert.Len(t, exec.ran, 1)

	history := []types.Message{{Role: "user"}, {Role: "assistant", ToolCalls: []types.MessageToolCall{programCall("p")}}, stored}
	assert.Equal(t, 3, turn.r.NewTurn(history, 10).toolCallsExecuted, "the program, chart and broken")
}

// termination.tool_called ends the turn when a program calls the tool, too.
func TestCallTool_CallsTheTerminationTool(t *testing.T) {
	for name, stops := range map[string]bool{"lookup": true, "broken": true, "denied": false, "later": false} {
		turn, _ := callingTurn(t, &pipeline.ToolPolicy{StopOnTool: name}, func(ctx context.Context, call tools.ToolCall) {
			call.CallTool(ctx, name, nil)
		})
		out := turn.RunRound(t.Context(), []types.MessageToolCall{programCall("p")}, RoundRef{Round: 1})
		require.NoError(t, out.Err)
		assert.Equal(t, stops, out.Stop, name)
	}
}

// Some servers send calls without an ID. What such a call makes is no less a nested
// call.
func TestCallTool_ParentWithoutAnID(t *testing.T) {
	var got []string
	turn, exec := callingTurn(t, nil, func(ctx context.Context, call tools.ToolCall) {
		for _, name := range []string{"approved", "later", "lookup"} {
			got = append(got, call.CallTool(ctx, name, nil).Error)
		}
	})
	turn.RunRound(t.Context(), []types.MessageToolCall{programCall("")}, RoundRef{Round: 1})
	assert.Equal(t, []string{errOnlyModel("approved", "it needs approval").Error(), errOnlyModel("later", "its result comes later").Error(), ""}, got)
	assert.False(t, exec.nested)
}

// A gate records what it holds. A nested call cannot be held, so the checker, which
// records nothing, is asked instead.
func TestCallTool_AsksTheApprovalChecker(t *testing.T) {
	var asked []string
	turn, _ := callingTurn(t, nil, func(ctx context.Context, call tools.ToolCall) {
		assert.Equal(t, errOnlyModel("approved", "it needs approval").Error(), call.CallTool(ctx, "approved", nil).Error)
	})
	turn.r.Config.ApprovalGate = func(_ context.Context, _, name string, _ map[string]any) (*tools.PendingToolInfo, error) {
		asked = append(asked, name)
		return nil, nil
	}
	turn.RunRound(t.Context(), []types.MessageToolCall{programCall("p")}, RoundRef{Round: 1})
	assert.Equal(t, []string{"program"}, asked)
}

// A program does not end before the calls it started. They are told to stop, those
// waiting for their turn do not run, and what ran is recorded and counted.
func TestCallTool_ProgramReturnsBeforeItsCalls(t *testing.T) {
	started := make(chan struct{})
	turn, exec := callingTurn(t, &pipeline.ToolPolicy{MaxParallelToolCalls: 1}, func(ctx context.Context, call tools.ToolCall) {
		go call.CallTool(context.Background(), "wait", nil)
		<-started
		for range 3 {
			go call.CallTool(context.Background(), "lookup", nil)
		}
		time.Sleep(5 * time.Millisecond)
	})
	exec.started = started
	limited, machine := limitedRunner(t, 3, ToolRunnerConfig{})
	turn.r.StateResolver = limited.StateResolver
	out := turn.RunRound(t.Context(), []types.MessageToolCall{programCall("p")}, RoundRef{Round: 1})
	require.Len(t, out.Results, 1)

	var ran []string
	for _, call := range out.Results[0].NestedToolCalls() {
		if call.Ran {
			ran = append(ran, call.Name)
		}
	}
	assert.Equal(t, []string{"wait"}, ran)
	assert.Empty(t, exec.ran)
	assert.Equal(t, 2, machine.Context().TotalToolCalls)
}

// A call that was canceled before it ran gives its place under the limit back.
func TestCallTool_CanceledCallIsNotCounted(t *testing.T) {
	turn, exec := callingTurn(t, nil, func(ctx context.Context, call tools.ToolCall) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		for range 5 {
			call.CallTool(canceled, "lookup", nil)
		}
		call.CallTool(ctx, "lookup", nil)
	})
	limited, _ := limitedRunner(t, 3, ToolRunnerConfig{})
	turn.r.StateResolver = limited.StateResolver
	out := turn.RunRound(t.Context(), []types.MessageToolCall{programCall("p")}, RoundRef{Round: 1})
	require.NoError(t, out.Err)
	assert.Len(t, exec.ran, 1)
}

// A tool that has called others cannot leave its own result for later: nothing would
// hold the record of those calls.
func TestCallTool_ThenDefers(t *testing.T) {
	for calls, held := range map[int]int{0: 1, 1: 0} {
		turn, exec := callingTurn(t, nil, func(ctx context.Context, call tools.ToolCall) {
			for range calls {
				call.CallTool(ctx, "lookup", nil)
			}
		})
		exec.defers = true
		out := turn.RunRound(t.Context(), []types.MessageToolCall{programCall("p")}, RoundRef{Round: 1})
		require.NoError(t, out.Err)
		assert.Len(t, out.Pending, held)
		if held == 0 {
			assert.Equal(t, errDeferredAfterCalls.Error(), out.Results[0].ToolResult.Error)
			assert.Len(t, out.Results[0].NestedToolCalls(), 1)
		}
	}
}

// Text is told from a JSON value by what the tool returned: "90210" as a string is
// text, and so is a JSON file's content.
func TestCallTool_TextOrValue(t *testing.T) {
	got := map[string]bool{}
	turn, _ := callingTurn(t, nil, func(ctx context.Context, call tools.ToolCall) {
		for _, raw := range []string{`"90210"`, `"{}"`, `{"a":1}`, `[1]`, `false`, `null`, `7`, ``, `not JSON`} {
			got[raw] = call.CallTool(ctx, "raw", json.RawMessage(fmt.Sprintf(`{"raw":%q}`, raw))).JSON
		}
		got["error"] = call.CallTool(ctx, "broken", nil).JSON
		got["refused"] = call.CallTool(ctx, "hidden", nil).JSON
	})
	turn.RunRound(t.Context(), []types.MessageToolCall{programCall("p")}, RoundRef{Round: 1})
	assert.Equal(t, map[string]bool{
		`"90210"`: false, `"{}"`: false, `{"a":1}`: true, `[1]`: true, `false`: true, `null`: true, `7`: true,
		``: false, `not JSON`: false, "error": false, "refused": false,
	}, got)
}

// The size limit is for what goes into the conversation. The tool is given the whole
// result, and the record is cut.
func TestCallTool_LargeResult(t *testing.T) {
	var got string
	turn, exec := callingTurn(t, nil, func(ctx context.Context, call tools.ToolCall) {
		result := call.CallTool(ctx, "lookup", json.RawMessage(`{"text":"`+strings.Repeat("x", 500)+`"}`))
		got = result.GetTextContent()
	})
	limited := tools.NewRegistry(tools.WithMaxToolResultSize(100))
	for _, name := range turn.r.Registry.List() {
		require.NoError(t, limited.Register(turn.r.Registry.Get(name)))
	}
	limited.RegisterExecutor(exec)
	turn.r.Registry = limited
	out := turn.RunRound(t.Context(), []types.MessageToolCall{programCall("p")}, RoundRef{Round: 1})
	require.Len(t, out.Results, 1)
	assert.Contains(t, got, strings.Repeat("x", 500))
	recorded := out.Results[0].NestedToolCalls()[0].Result
	assert.Contains(t, recorded, "[truncated,")
	assert.Less(t, len(recorded), 200)
}

// Each call publishes its own events, which name the call that made it.
func TestCallTool_Events(t *testing.T) {
	bus := events.NewEventBus()
	defer bus.Close()
	var got []string
	bus.SubscribeAll(func(e *events.Event) {
		if d, ok := e.Data.(*events.ToolOutputPresentedData); ok {
			got = append(got, fmt.Sprintf("%s %s parent=%q round=%d", e.Type, d.CallID, d.ParentCallID, d.Round))
		}
		if d, ok := e.Data.(*events.ToolCallEventData); ok {
			got = append(got, fmt.Sprintf("%s %s parent=%q round=%d", e.Type, d.CallID, d.ParentCallID, d.Round))
		}
	})
	turn, _ := callingTurn(t, nil, func(ctx context.Context, call tools.ToolCall) {
		call.CallTool(ctx, "chart", nil)
		call.CallTool(ctx, "later", nil)
	})
	turn.r.Emitter = events.NewEmitter(bus, "run", "session", "conv")
	turn.RunRound(t.Context(), []types.MessageToolCall{programCall("p")}, RoundRef{Round: 2})
	bus.Close()
	assert.ElementsMatch(t, []string{
		`tool.call.started p parent="" round=2`,
		`tool.call.started p.1 parent="p" round=2`, `tool.call.completed p.1 parent="p" round=2`,
		`tool.output.presented p.1 parent="p" round=2`,
		`tool.call.started p.2 parent="p" round=2`, `tool.call.failed p.2 parent="p" round=2`,
		`tool.call.completed p parent="" round=2`,
	}, got)
}
