package sdk

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// Every way of running a model round offers and runs the host tools
// registered on the conversation's registry after Open (#3013). A new turn
// entry point gets a row here.

// tepPack's prompt lists lookup and review, which only the host supplies,
// locate, which a row makes a client tool, and approve, which a row gates on
// approval.
const tepPack = `{
	"id": "turn-entry-points", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {"chat": {"id": "chat", "name": "Chat", "version": "1.0.0",
		"system_template": "You help.", "tools": ["lookup", "review", "locate", "approve"]}},
	"tools": {
		"locate": {"name": "locate", "description": "Client tool",
			"parameters": {"type": "object", "properties": {}}},
		"approve": {"name": "approve", "description": "Gated tool",
			"parameters": {"type": "object", "properties": {}}}
	}
}`

// tepWorkflowPack moves from triage to work, whose prompt lists lookup.
const tepWorkflowPack = `{
	"id": "turn-entry-points-wf", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {
		"triage": {"id": "triage", "name": "t", "version": "1.0.0", "system_template": "Triage."},
		"work": {"id": "work", "name": "w", "version": "1.0.0", "system_template": "Work.", "tools": ["lookup"]}
	},
	"workflow": {"version": 2, "entry": "triage", "states": {
		"triage": {"prompt_task": "triage", "on_event": {"Work": "work"}},
		"work": {"prompt_task": "work", "on_event": {"Back": "triage"}}
	}}
}`

// tepCompositionPack runs a composition whose agent step's tools list names
// lookup.
const tepCompositionPack = `{
	"id": "turn-entry-points-comp", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {"work": {"id": "work", "name": "w", "version": "1.0.0", "system_template": "Work.",
		"tools": ["lookup"]}},
	"workflow": {"version": 1, "entry": "compose", "states": {
		"compose": {"orchestration": "composition", "composition": "flow", "terminal": true}}},
	"compositions": {"flow": {"version": 1,
		"steps": [{"id": "ag", "kind": "agent", "prompt_task": "work", "input": "${input}",
			"tools": ["lookup"], "termination": {"max_steps": 50}}],
		"output": "ag"}}
}`

// tepLookupArgs are the arguments the model calls lookup with.
const tepLookupArgs = `{"who":"ada"}`

// tepLookupCall is the model's call to lookup.
func tepLookupCall() types.MessageToolCall {
	return types.MessageToolCall{ID: "lk-1", Name: "lookup", Args: []byte(tepLookupArgs)}
}

// tepRun is a call the host executor ran.
type tepRun struct {
	Name string
	Args string
}

// tepHostExecutor is the host's executor for lookup and review. It holds
// every call to review (a pending AsyncCallExecutor result) and runs every
// call to lookup, recording what it ran.
type tepHostExecutor struct {
	mu  sync.Mutex
	ran []tepRun
}

func (*tepHostExecutor) Name() string { return "tep-host" }

func (e *tepHostExecutor) Execute(_ context.Context, d *tools.ToolDescriptor, args json.RawMessage) (
	json.RawMessage, error,
) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ran = append(e.ran, tepRun{Name: d.Name, Args: string(args)})
	return json.RawMessage(`{"found":true}`), nil
}

func (e *tepHostExecutor) ExecuteCallAsync(
	ctx context.Context, d *tools.ToolDescriptor, call tools.ToolCall,
) (*tools.ToolExecutionResult, error) {
	if d.Name == "review" {
		return &tools.ToolExecutionResult{
			Status:      tools.ToolStatusPending,
			PendingInfo: &tools.PendingToolInfo{Reason: "review", ToolName: d.Name},
		}, nil
	}
	content, err := e.Execute(ctx, d, call.Args)
	return &tools.ToolExecutionResult{Status: tools.ToolStatusComplete, Content: content}, err
}

func (e *tepHostExecutor) runs() []tepRun {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.ran)
}

// tepRegister registers the host's tools names, with exec, on reg.
func tepRegister(t *testing.T, reg *tools.Registry, exec *tepHostExecutor, names ...string) {
	t.Helper()
	reg.RegisterExecutor(exec)
	for _, name := range names {
		require.NoError(t, reg.Register(&tools.ToolDescriptor{
			Name: name, Description: "Host tool " + name, Mode: exec.Name(),
			InputSchema: json.RawMessage(`{"type":"object","properties":{"who":{"type":"string"}}}`),
		}))
	}
}

// tepOutcome is what a row observed: the host executor's runs, and the tools
// the model was offered on the round in which it called lookup.
type tepOutcome struct {
	ran     []tepRun
	offered []string
}

// tepUnary opens tepPack on a provider that plays script.
func tepUnary(t *testing.T, opts []Option, script ...[]types.MessageToolCall) (*Conversation, *toolsetScriptProvider) {
	t.Helper()
	provider := newToolsetScriptProvider(script...)
	conv, err := Open(writeWorkflowTestPack(t, tepPack), "chat",
		append([]Option{WithProvider(provider), WithSkipSchemaValidation()}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	return conv, provider
}

// tepOfferedOn returns the tools offered on the provider's round-th round.
func tepOfferedOn(t *testing.T, p *toolsetScriptProvider, round int) []string {
	t.Helper()
	rounds := p.recorded()
	require.Greater(t, len(rounds), round, "the model was called for the round that calls lookup")
	return rounds[round].tools
}

// tepDrain reads a stream to its end and fails on an error chunk.
func tepDrain(t *testing.T, ch <-chan StreamChunk) {
	t.Helper()
	for chunk := range ch {
		require.NoError(t, chunk.Error)
	}
}

var (
	tepLocateCall  = types.MessageToolCall{ID: "loc-1", Name: "locate", Args: []byte(`{}`)}
	tepReviewCall  = types.MessageToolCall{ID: "rev-1", Name: "review", Args: []byte(`{}`)}
	tepApproveCall = types.MessageToolCall{ID: "apr-1", Name: "approve", Args: []byte(`{}`)}
)

// tepHeldOnClientTool sends a turn whose first round calls the client tool
// locate, answers it, then registers lookup: the resumed round calls lookup.
func tepHeldOnClientTool(t *testing.T) (*Conversation, *toolsetScriptProvider, *tepHostExecutor) {
	t.Helper()
	conv, provider := tepUnary(t, nil,
		[]types.MessageToolCall{tepLocateCall}, []types.MessageToolCall{tepLookupCall()})
	desc, err := conv.ToolRegistry().GetTool("locate")
	require.NoError(t, err)
	desc.Mode = "client"
	ctx := context.Background()
	resp, err := conv.Send(ctx, "ada")
	require.NoError(t, err)
	require.True(t, resp.HasPendingClientTools(), "the turn is held on locate")
	exec := &tepHostExecutor{}
	tepRegister(t, conv.ToolRegistry(), exec, "lookup")
	require.NoError(t, conv.SendToolResult(ctx, tepLocateCall.ID, "Paris"))
	return conv, provider, exec
}

// tepHeldOnHostExecutor sends a turn whose first round calls review, which
// the host's AsyncCallExecutor holds, answers it, then registers lookup.
func tepHeldOnHostExecutor(t *testing.T) (*Conversation, *toolsetScriptProvider, *tepHostExecutor) {
	t.Helper()
	conv, provider := tepUnary(t, nil,
		[]types.MessageToolCall{tepReviewCall}, []types.MessageToolCall{tepLookupCall()})
	exec := &tepHostExecutor{}
	tepRegister(t, conv.ToolRegistry(), exec, "review")
	ctx := context.Background()
	resp, err := conv.Send(ctx, "ada")
	require.NoError(t, err)
	require.Len(t, resp.ClientTools(), 1, "the turn is held on review")
	tepRegister(t, conv.ToolRegistry(), exec, "lookup")
	require.NoError(t, conv.SendToolResult(ctx, tepReviewCall.ID, map[string]any{"approved": true}))
	return conv, provider, exec
}

// tepDuplexSession is a realtime session that plays its script, one model
// turn's calls for the first text and for each batch of tool responses, then
// answers "done". It holds the tools it was created with, as UpdateTools
// replaces them, and records the tools it held when it made each call.
type tepDuplexSession struct {
	*mock.MockStreamSession
	mu        sync.Mutex
	script    [][]types.MessageToolCall
	step      int
	held      []string
	heldAt    map[string][]string
	responses []providers.ToolResponse
}

func (s *tepDuplexSession) next() {
	s.mu.Lock()
	var calls []types.MessageToolCall
	if s.step < len(s.script) {
		calls = s.script[s.step]
		s.step++
	}
	for _, c := range calls {
		s.heldAt[c.ID] = slices.Clone(s.held)
	}
	s.mu.Unlock()
	if len(calls) > 0 {
		finish := "tool_calls"
		go s.EmitChunk(&providers.StreamChunk{ToolCalls: calls, FinishReason: &finish})
		return
	}
	stop := "stop"
	go s.EmitChunk(&providers.StreamChunk{Content: "done", Delta: "done", FinishReason: &stop})
}

func (s *tepDuplexSession) SendText(context.Context, string) error {
	s.next()
	return nil
}

func (s *tepDuplexSession) SendToolResponses(_ context.Context, rs []providers.ToolResponse) error {
	s.mu.Lock()
	s.responses = append(s.responses, rs...)
	s.mu.Unlock()
	s.next()
	return nil
}

func (s *tepDuplexSession) SendToolResponse(ctx context.Context, id, result string) error {
	return s.SendToolResponses(ctx, []providers.ToolResponse{{ToolCallID: id, Result: result}})
}

func (s *tepDuplexSession) UpdateTools(_ context.Context, defs []providers.StreamingToolDefinition) error {
	s.setHeld(defs)
	return nil
}

func (s *tepDuplexSession) setHeld(defs []providers.StreamingToolDefinition) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held = s.held[:0]
	for _, d := range defs {
		s.held = append(s.held, d.Name)
	}
}

// answered reports whether the session has been given a response to call id.
func (s *tepDuplexSession) answered(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.responses {
		if r.ToolCallID == id {
			return true
		}
	}
	return false
}

func (s *tepDuplexSession) heldWhenCalled(id string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.heldAt[id]
}

// tepDuplexProvider creates its one session with the tools it is offered.
type tepDuplexProvider struct {
	*mock.StreamingProvider
	sess *tepDuplexSession
}

func (p *tepDuplexProvider) CreateStreamSession(
	_ context.Context, cfg *providers.StreamingInputConfig,
) (providers.StreamInputSession, error) {
	p.sess.setHeld(cfg.Tools)
	return p.sess, nil
}

// tepDuplex opens tepPack as a realtime conversation whose session plays
// script, and returns its held calls as they are reported.
func tepDuplex(t *testing.T, script ...[]types.MessageToolCall) (
	*Conversation, *tepDuplexSession, <-chan []tools.PendingToolExecution,
) {
	t.Helper()
	sess := &tepDuplexSession{MockStreamSession: mock.NewMockStreamSession(), script: script,
		heldAt: map[string][]string{}}
	conv, err := OpenDuplex(writeWorkflowTestPack(t, tepPack), "chat",
		WithProvider(&tepDuplexProvider{StreamingProvider: mock.NewStreamingProvider("rt", "rt", false), sess: sess}),
		WithSkipSchemaValidation(), WithStreamingConfig(convDuplexAudio))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	ch, err := conv.Response()
	require.NoError(t, err)
	held := make(chan []tools.PendingToolExecution, 4)
	go func() {
		for chunk := range ch {
			if len(chunk.PendingTools) > 0 {
				held <- chunk.PendingTools
			}
		}
	}()
	return conv, sess, held
}

// tepAwaitLookupAnswered waits until the session has been given a response
// to the model's lookup call, whether the host ran it or the call was refused.
func tepAwaitLookupAnswered(t *testing.T, sess *tepDuplexSession) {
	t.Helper()
	require.Eventually(t, func() bool { return sess.answered(tepLookupCall().ID) },
		5*time.Second, 5*time.Millisecond, "the lookup call was never answered")
}

// tepRows are the turn entry points. Each opens a conversation, registers the
// host's lookup on its registry after Open, drives the entry point so that the
// model's round calls lookup, and reports what it observed.
var tepRows = []struct {
	name string
	run  func(t *testing.T) tepOutcome
}{
	{"Send", func(t *testing.T) tepOutcome {
		conv, provider := tepUnary(t, nil, []types.MessageToolCall{tepLookupCall()})
		exec := &tepHostExecutor{}
		tepRegister(t, conv.ToolRegistry(), exec, "lookup")
		_, err := conv.Send(context.Background(), "ada")
		require.NoError(t, err)
		return tepOutcome{ran: exec.runs(), offered: tepOfferedOn(t, provider, 0)}
	}},
	{"Stream", func(t *testing.T) tepOutcome {
		conv, provider := tepUnary(t, nil, []types.MessageToolCall{tepLookupCall()})
		exec := &tepHostExecutor{}
		tepRegister(t, conv.ToolRegistry(), exec, "lookup")
		tepDrain(t, conv.Stream(context.Background(), "ada"))
		return tepOutcome{ran: exec.runs(), offered: tepOfferedOn(t, provider, 0)}
	}},
	{"Resume after a client tool", func(t *testing.T) tepOutcome {
		conv, provider, exec := tepHeldOnClientTool(t)
		_, err := conv.Resume(context.Background())
		require.NoError(t, err)
		return tepOutcome{ran: exec.runs(), offered: tepOfferedOn(t, provider, 1)}
	}},
	{"ResumeStream after a client tool", func(t *testing.T) tepOutcome {
		conv, provider, exec := tepHeldOnClientTool(t)
		tepDrain(t, conv.ResumeStream(context.Background()))
		return tepOutcome{ran: exec.runs(), offered: tepOfferedOn(t, provider, 1)}
	}},
	{"Resume after an AsyncCallExecutor hold", func(t *testing.T) tepOutcome {
		conv, provider, exec := tepHeldOnHostExecutor(t)
		_, err := conv.Resume(context.Background())
		require.NoError(t, err)
		return tepOutcome{ran: exec.runs(), offered: tepOfferedOn(t, provider, 1)}
	}},
	{"ResumeStream after an AsyncCallExecutor hold", func(t *testing.T) tepOutcome {
		conv, provider, exec := tepHeldOnHostExecutor(t)
		tepDrain(t, conv.ResumeStream(context.Background()))
		return tepOutcome{ran: exec.runs(), offered: tepOfferedOn(t, provider, 1)}
	}},
	{"Resume reopened from the state store", func(t *testing.T) tepOutcome {
		// The issue's case: the held turn is resumed by a new Open of the
		// conversation, which registers the host's tools afresh.
		store := statestore.NewMemoryStore()
		first, provider := tepUnary(t, []Option{WithStateStore(store), WithConversationID("tep-reopen")},
			[]types.MessageToolCall{tepReviewCall}, []types.MessageToolCall{tepLookupCall()})
		tepRegister(t, first.ToolRegistry(), &tepHostExecutor{}, "review")
		ctx := context.Background()
		resp, err := first.Send(ctx, "ada")
		require.NoError(t, err)
		require.Len(t, resp.ClientTools(), 1, "the turn is held on review")
		require.NoError(t, first.Close())

		conv, err := Resume("tep-reopen", writeWorkflowTestPack(t, tepPack), "chat",
			WithProvider(provider), WithSkipSchemaValidation(), WithStateStore(store))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conv.Close() })
		exec := &tepHostExecutor{}
		tepRegister(t, conv.ToolRegistry(), exec, "review", "lookup")
		require.NoError(t, conv.SendToolResult(ctx, tepReviewCall.ID, map[string]any{"approved": true}))
		_, err = conv.Resume(ctx)
		require.NoError(t, err)
		return tepOutcome{ran: exec.runs(), offered: tepOfferedOn(t, provider, 1)}
	}},
	{"Continue after an approval hold", func(t *testing.T) tepOutcome {
		conv, provider := tepUnary(t, nil,
			[]types.MessageToolCall{tepApproveCall}, []types.MessageToolCall{tepLookupCall()})
		conv.OnToolAsync("approve",
			func(map[string]any) sdktools.PendingResult {
				return sdktools.PendingResult{Reason: "requires_approval"}
			},
			func(map[string]any) (any, error) { return "approved", nil })
		ctx := context.Background()
		resp, err := conv.Send(ctx, "ada")
		require.NoError(t, err)
		require.Len(t, resp.PendingTools(), 1, "the turn is held on approve")
		exec := &tepHostExecutor{}
		tepRegister(t, conv.ToolRegistry(), exec, "lookup")
		_, err = conv.ResolveTool(ctx, resp.PendingTools()[0].ID)
		require.NoError(t, err)
		_, err = conv.Continue(ctx)
		require.NoError(t, err)
		return tepOutcome{ran: exec.runs(), offered: tepOfferedOn(t, provider, 1)}
	}},
	{"Fork then Send", func(t *testing.T) tepOutcome {
		parent, provider := tepUnary(t, nil, []types.MessageToolCall{tepLookupCall()})
		fork, err := parent.Fork()
		require.NoError(t, err)
		t.Cleanup(func() { _ = fork.Close() })
		exec := &tepHostExecutor{}
		tepRegister(t, fork.ToolRegistry(), exec, "lookup")
		_, err = fork.Send(context.Background(), "ada")
		require.NoError(t, err)
		return tepOutcome{ran: exec.runs(), offered: tepOfferedOn(t, provider, 0)}
	}},
	{"duplex first input", func(t *testing.T) tepOutcome {
		conv, sess, _ := tepDuplex(t, []types.MessageToolCall{tepLookupCall()})
		exec := &tepHostExecutor{}
		tepRegister(t, conv.ToolRegistry(), exec, "lookup")
		require.NoError(t, conv.SendText(context.Background(), "ada"))
		tepAwaitLookupAnswered(t, sess)
		return tepOutcome{ran: exec.runs(), offered: sess.heldWhenCalled(tepLookupCall().ID)}
	}},
	{"ContinueDuplex after an AsyncCallExecutor hold", func(t *testing.T) tepOutcome {
		conv, sess, held := tepDuplex(t, []types.MessageToolCall{tepReviewCall}, []types.MessageToolCall{tepLookupCall()})
		exec := &tepHostExecutor{}
		tepRegister(t, conv.ToolRegistry(), exec, "review")
		ctx := context.Background()
		require.NoError(t, conv.SendText(ctx, "ada"))
		select {
		case pending := <-held:
			require.Len(t, pending, 1)
			require.Equal(t, tepReviewCall.ID, pending[0].CallID)
		case <-time.After(5 * time.Second):
			t.Fatal("the held review call was never reported")
		}
		tepRegister(t, conv.ToolRegistry(), exec, "lookup")
		require.NoError(t, conv.SendToolResult(ctx, tepReviewCall.ID, map[string]any{"approved": true}))
		require.NoError(t, conv.ContinueDuplex(ctx))
		tepAwaitLookupAnswered(t, sess)
		return tepOutcome{ran: exec.runs(), offered: sess.heldWhenCalled(tepLookupCall().ID)}
	}},
	{"workflow round after a mid-turn transition", func(t *testing.T) tepOutcome {
		provider := newToolsetScriptProvider(
			[]types.MessageToolCall{transitionCall("t1", "Work")}, []types.MessageToolCall{tepLookupCall()})
		wc, err := OpenWorkflow(writeWorkflowTestPack(t, tepWorkflowPack),
			WithProvider(provider), WithSkipSchemaValidation())
		require.NoError(t, err)
		t.Cleanup(func() { _ = wc.Close() })
		exec := &tepHostExecutor{}
		tepRegister(t, wc.ActiveConversation().ToolRegistry(), exec, "lookup")
		_, err = wc.Send(context.Background(), "ada")
		require.NoError(t, err)
		require.Equal(t, "work", wc.CurrentState())
		return tepOutcome{ran: exec.runs(), offered: tepOfferedOn(t, provider, 1)}
	}},
	{"workflow composition step", func(t *testing.T) tepOutcome {
		provider := newToolsetScriptProvider([]types.MessageToolCall{tepLookupCall()})
		wc, err := OpenWorkflow(writeWorkflowTestPack(t, tepCompositionPack),
			WithProvider(provider), WithSkipSchemaValidation())
		require.NoError(t, err)
		t.Cleanup(func() { _ = wc.Close() })
		exec := &tepHostExecutor{}
		tepRegister(t, wc.ActiveConversation().ToolRegistry(), exec, "lookup")
		_, err = wc.Send(context.Background(), "ada")
		require.NoError(t, err)
		return tepOutcome{ran: exec.runs(), offered: tepOfferedOn(t, provider, 0)}
	}},
}

// A host tool registered on the conversation's registry after Open is offered
// to the model, and its call runs on the host's executor with the model's
// arguments, whichever entry point runs the round.
func TestTurnEntryPoints_OfferAndRunHostToolsRegisteredAfterOpen(t *testing.T) {
	for _, row := range tepRows {
		t.Run(row.name, func(t *testing.T) {
			got := row.run(t)
			assert.Contains(t, got.offered, "lookup", "lookup is offered on the round that calls it")
			assert.Equal(t, []tepRun{{Name: "lookup", Args: tepLookupArgs}}, got.ran,
				"the host executor runs the model's lookup call")
		})
	}
}
