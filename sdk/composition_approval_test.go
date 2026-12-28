package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

const approvalPack = `{
	"id": "approve", "name": "approve", "version": "v1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {"payer": {"id": "payer", "name": "payer", "version": "v1.0.0",
		"system_template": "Pay.", "tools": ["pay", "look"]}},
	"tools": {
		"pay": {"name": "pay", "description": "p", "parameters": {"type": "object", "properties": {"to": {"type": "string"}}}},
		"look": {"name": "look", "description": "l", "parameters": {"type": "object", "properties": {"at": {"type": "string"}}}}},
	"workflow": {"version": 1, "entry": "s", "states": {
		"s": {"orchestration": "composition", "composition": "agents", "terminal": true}}},
	"compositions": {
		"agents": {"version": 1, "steps": [
			{"id": "first", "kind": "tool", "tool": "look", "args": {"at": "books"}},
			{"id": "each", "kind": "foreach", "items": "${input.who}", "as": "w", "key": "${w}",
			 "step": {"kind": "agent", "prompt_task": "payer", "input": "${w}", "tools": ["pay", "look"]},
			 "reduce": {"strategy": "barrier", "into": "paid"}}]},
		"tool": {"version": 1, "steps": [
			{"id": "pay", "kind": "tool", "tool": "pay", "args": {"to": "${input.who}"}},
			{"id": "after", "kind": "tool", "tool": "look", "args": {"at": "${pay.output}"}}]}}
}`

// payingProvider makes two calls for each step it runs, pay and look, under the
// same IDs in every step, and then answers with what pay came to.
type payingProvider struct {
	*mock.ToolProvider
	mu   sync.Mutex
	asks []string
}

func (*payingProvider) SupportsStreaming() bool { return false }

func (p *payingProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	who := req.Messages[0].GetContent()
	p.mu.Lock()
	p.asks = append(p.asks, fmt.Sprintf("%s/%d", who, len(req.Messages)))
	p.mu.Unlock()
	cost := &types.CostInfo{OutputTokens: 1, OutputCostUSD: 1, TotalCost: 1}
	var results []string
	for i := range req.Messages {
		if r := req.Messages[i].ToolResult; r != nil {
			results = append(results, r.ID+"="+r.GetTextContent())
		}
	}
	if len(results) > 0 {
		slices.Sort(results)
		return providers.PredictionResponse{Content: strings.Join(results, "; "), CostInfo: cost}, nil, nil
	}
	calls := []types.MessageToolCall{
		{ID: "c1", Name: "pay", Args: json.RawMessage(`{"to":"` + who + `"}`)},
		{ID: "c2", Name: "look", Args: json.RawMessage(`{"at":"` + who + `"}`)},
	}
	return providers.PredictionResponse{ToolCalls: calls, CostInfo: cost}, calls, nil
}

// approvalRun opens a conversation on the pack whose pay tool needs approval,
// and records the tools that ran.
type approvalRun struct {
	mu  sync.Mutex
	ran []string
}

func (r *approvalRun) open(t *testing.T, name string, p providers.Provider, opts ...Option) *Conversation {
	t.Helper()
	path := filepath.Join(t.TempDir(), "approve.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(approvalPack), 0o600))
	conv, err := OpenComposition(path, name, append([]Option{WithProvider(p)}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	record := func(tool, arg string) func(map[string]any) (any, error) {
		return func(args map[string]any) (any, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.ran = append(r.ran, fmt.Sprintf("%s %v", tool, args[arg]))
			return fmt.Sprintf("%s:%v", tool, args[arg]), nil
		}
	}
	conv.OnToolAsync("pay", func(args map[string]any) sdktools.PendingResult {
		return sdktools.PendingResult{Reason: "money", Message: fmt.Sprintf("pay %v?", args["to"])}
	}, record("paid", "to"))
	conv.OnTool("look", record("looked", "at"))
	return conv
}

func (r *approvalRun) tools() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	ran := slices.Clone(r.ran)
	slices.Sort(ran)
	return ran
}

func pendingFor(t *testing.T, pending []PendingTool, message string) PendingTool {
	t.Helper()
	for _, p := range pending {
		if p.Message == message {
			return p
		}
	}
	require.Fail(t, "no held call", "%q in %+v", message, pending)
	return PendingTool{}
}

// Calls held for approval inside steps end the turn as a held round does. Once
// they are answered, Continue goes on with the steps that made them: no step
// that finished runs again, and nothing is reported twice.
func TestComposition_HeldCallsWaitForApproval(t *testing.T) {
	ctx := context.Background()
	bus := events.NewEventBus()
	t.Cleanup(bus.Close)
	var mu sync.Mutex
	reported := map[string]int{}
	count := func(name string) {
		mu.Lock()
		defer mu.Unlock()
		reported[name]++
	}
	bus.Subscribe(events.EventCompositionStarted, func(*events.Event) { count("run started") })
	bus.Subscribe(events.EventCompositionCompleted, func(*events.Event) { count("run completed") })
	bus.Subscribe(events.EventCompositionStepStarted, func(e *events.Event) {
		count("+" + e.Data.(*events.CompositionStepStartedData).StepID)
	})
	bus.Subscribe(events.EventCompositionStepCompleted, func(e *events.Event) {
		count("-" + e.Data.(*events.CompositionStepCompletedData).StepID)
	})

	run, provider := &approvalRun{}, &payingProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil)}
	conv := run.open(t, "agents", provider, WithEventBus(bus))
	held, err := conv.Send(ctx, `{"who": ["ann", "bob"]}`)
	require.NoError(t, err)
	require.Len(t, held.PendingTools(), 2)
	assert.Empty(t, held.Text())
	assert.InDelta(t, 2, held.Cost(), 1e-9)
	assert.Equal(t, []string{"looked ann", "looked bob", "looked books"}, run.tools(), "pay waits, its siblings do not")

	ann := pendingFor(t, held.PendingTools(), "pay ann?")
	assert.Equal(t, map[string]any{"to": "ann"}, ann.Arguments)
	_, err = conv.ResolveTool(ctx, ann.ID)
	require.NoError(t, err)
	_, err = conv.RejectTool(ctx, pendingFor(t, held.PendingTools(), "pay bob?").ID, "too much")
	require.NoError(t, err)

	resp, err := conv.Continue(ctx)
	require.NoError(t, err)
	assert.Empty(t, resp.PendingTools())
	assert.JSONEq(t, `{"paid": {
		"ann": "c1=paid:ann; c2=looked:ann",
		"bob": "c1=Tool call rejected: too much; c2=looked:bob"}}`, string(resp.CompositionOutput()))
	assert.InDelta(t, 2, resp.Cost(), 1e-9, "what this call spent, as for any held turn")
	assert.Equal(t, []string{"looked ann", "looked bob", "looked books", "paid ann"}, run.tools())
	slices.Sort(provider.asks)
	assert.Equal(t, []string{"ann/1", "ann/4", "bob/1", "bob/4"}, provider.asks)

	want := map[string]int{"run started": 1, "run completed": 1}
	for _, id := range []string{"first", "each", "each[ann]", "each[bob]"} {
		want["+"+id], want["-"+id] = 1, 1
	}
	assert.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(reported) == len(want)
	}, 2*time.Second, 5*time.Millisecond)
	mu.Lock()
	assert.Equal(t, want, reported)
	mu.Unlock()

	// The tool checks see each call once.
	calls := map[string]int{}
	for _, c := range evals.ExtractToolCalls(conv.Messages(ctx)) {
		calls[c.ToolName]++
	}
	assert.Equal(t, map[string]int{"pay": 2, "look": 3}, calls)
}

// Answering some of the held calls and continuing goes on with their steps. The
// others stay held.
func TestComposition_HeldCallsAnsweredOneByOne(t *testing.T) {
	ctx := context.Background()
	run := &approvalRun{}
	conv := run.open(t, "agents", &payingProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil)})
	resp, err := conv.Send(ctx, `{"who": ["ann", "bob"]}`)
	require.NoError(t, err)
	_, err = conv.ResolveTool(ctx, pendingFor(t, resp.PendingTools(), "pay bob?").ID)
	require.NoError(t, err)
	resp, err = conv.Continue(ctx)
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 1)
	_, err = conv.ResolveTool(ctx, pendingFor(t, resp.PendingTools(), "pay ann?").ID)
	require.NoError(t, err)
	resp, err = conv.Continue(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `{"paid": {"ann": "c1=paid:ann; c2=looked:ann", "bob": "c1=paid:bob; c2=looked:bob"}}`,
		string(resp.CompositionOutput()))
	assert.Equal(t, []string{"looked ann", "looked bob", "looked books", "paid ann", "paid bob"}, run.tools())
	calls := map[string]int{}
	for _, c := range evals.ExtractToolCalls(conv.Messages(ctx)) {
		calls[c.ToolName]++
	}
	assert.Equal(t, map[string]int{"pay": 2, "look": 3}, calls)

	// Every call in the history has a result, so it can go to a model.
	unanswered := map[string]int{}
	for _, m := range conv.Messages(ctx) {
		for _, tc := range m.ToolCalls {
			unanswered[tc.ID]++
		}
		if m.ToolResult != nil {
			unanswered[m.ToolResult.ID]--
		}
	}
	for id, n := range unanswered {
		assert.Zero(t, n, id)
	}
}

// A client that declines a tool step's call fails the step: what follows it does
// not run.
func TestComposition_DeclinedClientToolStep(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "client.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(strings.Replace(approvalPack,
		`"pay": {"name": "pay",`, `"pay": {"name": "pay", "mode": "client",`, 1)), 0o600))
	conv, err := OpenComposition(path, "tool", WithSkipSchemaValidation(), WithProvider(mock.NewProvider("m", "m", false)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	looked := false
	conv.DeferClientTool("pay")
	conv.OnTool("look", func(map[string]any) (any, error) { looked = true; return nil, nil })
	resp, err := conv.Send(ctx, `{"who": "ann"}`)
	require.NoError(t, err)
	require.Len(t, resp.ClientTools(), 1)
	conv.RejectClientTool(ctx, resp.ClientTools()[0].CallID, "no thanks")
	_, err = conv.Resume(ctx)
	require.ErrorContains(t, err, `step "pay": tool "pay": tool reported failure: Tool rejected: no thanks`)
	assert.False(t, looked)
}

// A tool step's call waits for its approval too, in another process if need be:
// the conversation's stores are all that is carried over.
func TestComposition_HeldToolStepResumesInAnotherProcess(t *testing.T) {
	for name, settle := range map[string]func(*Conversation, string) error{
		"approved": func(c *Conversation, id string) error {
			_, err := c.ResolveTool(context.Background(), id)
			return err
		},
		"rejected": func(c *Conversation, id string) error {
			_, err := c.RejectTool(context.Background(), id, "no")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store, pending := statestore.NewMemoryStore(), sdktools.NewMemoryPendingStore()
			opts := []Option{WithStateStore(store), WithPendingStore(pending), WithConversationID("c")}
			before, after := &approvalRun{}, &approvalRun{}
			resp, err := before.open(t, "tool", mock.NewProvider("m", "m", false), opts...).Send(ctx, `{"who": "ann"}`)
			require.NoError(t, err)
			require.Len(t, resp.PendingTools(), 1)
			assert.Empty(t, before.tools(), "nothing runs before the approval")

			conv := after.open(t, "tool", mock.NewProvider("m", "m", false), opts...)
			held, err := conv.PendingTools(ctx)
			require.NoError(t, err)
			require.Len(t, held, 1)
			require.NoError(t, settle(conv, held[0].ID))
			resp, err = conv.Continue(ctx)
			if name == "rejected" {
				require.ErrorContains(t, err, `step "pay": tool "pay": tool reported failure: rejected by user`)
				assert.Empty(t, after.tools())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, `"looked:paid:ann"`, string(resp.CompositionOutput()))
			assert.Equal(t, []string{"looked paid:ann", "paid ann"}, after.tools())
		})
	}
}

// A client tool called inside a step reaches the client as any other does, and
// the step goes on with its result.
func TestComposition_ClientToolInAStep(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "client.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(strings.Replace(approvalPack,
		`"pay": {"name": "pay",`, `"pay": {"name": "pay", "mode": "client",`, 1)), 0o600))
	conv, err := OpenComposition(path, "agents", WithSkipSchemaValidation(),
		WithProvider(&payingProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil)}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	conv.DeferClientTool("pay")
	conv.OnTool("look", func(args map[string]any) (any, error) { return args["at"], nil })

	resp, err := conv.Send(ctx, `{"who": ["ann"]}`)
	require.NoError(t, err)
	require.Len(t, resp.ClientTools(), 1)
	call := resp.ClientTools()[0]
	assert.Equal(t, "pay", call.ToolName)
	assert.Equal(t, map[string]any{"to": "ann"}, call.Args)
	require.NoError(t, conv.SendToolResult(ctx, call.CallID, "by card"))
	resp, err = conv.Resume(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `{"paid": {"ann": "c1=\"by card\"; c2=ann"}}`, string(resp.CompositionOutput()))
}

// A streamed turn hands over the held call and is continued the same way.
func TestComposition_HeldCallOnAStream(t *testing.T) {
	ctx := context.Background()
	run := &approvalRun{}
	conv := run.open(t, "tool", mock.NewProvider("m", "m", false))
	var done *Response
	for chunk := range conv.Stream(ctx, `{"who": "ann"}`) {
		require.NoError(t, chunk.Error)
		if chunk.Type == ChunkDone {
			done = chunk.Message
		}
	}
	require.NotNil(t, done)
	require.Len(t, done.PendingTools(), 1)
	_, err := conv.ResolveToolWithArgs(ctx, done.PendingTools()[0].ID, map[string]any{"to": "bob"})
	require.NoError(t, err)
	resp, err := conv.Continue(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"looked:paid:bob"`, string(resp.CompositionOutput()), "the approver's edit applies")
}

// Two steps' models give their client calls the same ID. The request events name
// each call as it is answered, a tool step's too.
func TestComposition_ClientRequestEventsNameTheCallToAnswer(t *testing.T) {
	for _, name := range []string{"agents", "tool"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "client.pack.json")
			require.NoError(t, os.WriteFile(path, []byte(strings.Replace(approvalPack,
				`"pay": {"name": "pay",`, `"pay": {"name": "pay", "mode": "client",`, 1)), 0o600))
			bus := events.NewEventBus()
			t.Cleanup(bus.Close)
			var mu sync.Mutex
			requested := map[string]string{}
			bus.Subscribe(events.EventClientToolRequest, func(e *events.Event) {
				data := e.Data.(*events.ClientToolRequestData)
				mu.Lock()
				defer mu.Unlock()
				requested[data.CallID] = fmt.Sprint(data.Args["to"])
			})
			conv, err := OpenComposition(path, name, WithSkipSchemaValidation(), WithEventBus(bus),
				WithProvider(&payingProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil)}))
			require.NoError(t, err)
			t.Cleanup(func() { _ = conv.Close() })
			conv.DeferClientTool("pay")
			conv.OnTool("look", func(map[string]any) (any, error) { return "seen", nil })
			input := map[string]string{"agents": `{"who": ["ann", "bob"]}`, "tool": `{"who": "ann"}`}[name]
			resp, err := conv.Send(ctx, input)
			require.NoError(t, err)
			want := map[string]string{}
			for _, call := range resp.ClientTools() {
				want[call.CallID] = fmt.Sprint(call.Args["to"])
			}
			require.Len(t, want, map[string]int{"agents": 2, "tool": 1}[name])
			assert.Eventually(t, func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(requested) == len(want)
			}, 2*time.Second, 5*time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, want, requested)
		})
	}
}

// Only the answer to a paused composition carries the result as it was given. A
// later turn's does not, whatever its history holds: no rewriter has been over it.
func TestAnswerMessage_RawResultOnlyForAPausedComposition(t *testing.T) {
	paused := types.Message{Role: "assistant", Meta: map[string]any{types.MetaCompositionRun: "{}"}}
	later := types.Message{Role: "assistant", ToolCalls: []types.MessageToolCall{{ID: "c"}}}
	res := &sdktools.ToolResolution{ID: "c", ResultJSON: json.RawMessage(`"secret"`)}
	told := types.NewTextToolResult("c", "pay", "redacted")

	msg := answerMessage([]types.Message{paused}, res, told)
	require.NotNil(t, msg.TakeCallAnswer())
	assert.NotContains(t, fmt.Sprint(msg.Meta), "secret", "nor is it stored")

	msg = answerMessage([]types.Message{paused, later}, res, told)
	assert.Empty(t, msg.Meta)
}
