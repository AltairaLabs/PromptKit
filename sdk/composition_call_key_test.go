package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// sameIDsProvider makes the calls of one round after another, then ends. It numbers
// each round's calls from call_0, as a provider without call IDs has it.
type sameIDsProvider struct {
	*mock.ToolProvider
	rounds [][]types.MessageToolCall // a nil one fails
}

func (*sameIDsProvider) SupportsStreaming() bool { return false }

func (p *sameIDsProvider) PredictWithTools(
	context.Context, providers.PredictionRequest, providers.ProviderTools, string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	if len(p.rounds) == 0 {
		return providers.PredictionResponse{Content: "done"}, nil, nil
	}
	calls := p.rounds[0]
	p.rounds = p.rounds[1:]
	if calls == nil {
		return providers.PredictionResponse{}, nil, errors.New("overloaded")
	}
	return providers.PredictionResponse{ToolCalls: calls}, calls, nil
}

// callOf is the call a key names, without the digest of its tool and arguments.
func callOf(t *testing.T, key string) string {
	t.Helper()
	require.Regexp(t, `-[0-9a-f]{16}$`, key)
	return key[:len(key)-17]
}

func payCalls(who ...string) []types.MessageToolCall {
	var calls []types.MessageToolCall
	for i, to := range who {
		args, _ := json.Marshal(map[string]string{"to": to})
		calls = append(calls, types.MessageToolCall{ID: []string{"call_0", "call_1"}[i], Name: "pay", Args: args})
	}
	return calls
}

// Every call of a run has a key of its own, though the provider gives calls the same
// ID and arguments. A call that was held has the key it was held under.
func TestToolCall_CallKey(t *testing.T) {
	ctx := boundedContext(t)
	p := &sameIDsProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil),
		rounds: [][]types.MessageToolCall{payCalls("ann", "ann"), payCalls("boss"), payCalls("ann")}}
	pending := sdktools.NewMemoryPendingStore()
	conv := openTimeouts(t, "agent", p, WithPendingStore(pending))
	var mu sync.Mutex
	var keys []string
	note := func(_ context.Context, call ToolCall) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		keys = append(keys, callOf(t, call.CallKey))
		return "ok", nil
	}
	conv.OnToolAsyncCall("pay", func(_ context.Context, call ToolCall) sdktools.PendingResult {
		if call.Args["to"] == "boss" {
			return sdktools.PendingResult{Reason: "boss"}
		}
		return sdktools.PendingResult{}
	}, note)
	conv.OnToolCall("look", note)

	resp, err := conv.Send(ctx, "go", WithCompositionRunID("r"))
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 1)
	held, err := conv.PendingTools(ctx)
	require.NoError(t, err)
	assert.Equal(t, "r/pay#1/call-1.2.1", callOf(t, held[0].CallKey))
	_, err = conv.ResolveTool(ctx, held[0].ID)
	require.NoError(t, err)
	_, err = conv.Continue(ctx)
	require.NoError(t, err)

	slices.Sort(keys)
	// The attempt, the times it had paused plus one, the round since, and the place in it.
	assert.Equal(t, []string{"r/pay#1/call-1.1.1", "r/pay#1/call-1.1.2", "r/pay#1/call-1.2.1", "r/pay#1/call-2.1.1"}, keys)
}

// A tool step's one call has a key too, the same for the call once it is approved.
func TestToolCall_CallKeyOfAToolStep(t *testing.T) {
	ctx := boundedContext(t)
	for name, hold := range map[string]string{"run at once": "", "held": "check"} {
		t.Run(name, func(t *testing.T) {
			conv := openTimeouts(t, "tool", mock.NewProvider("m", "m", false),
				WithPendingStore(sdktools.NewMemoryPendingStore()))
			var keys []string
			conv.OnToolAsyncCall("pay", func(context.Context, ToolCall) sdktools.PendingResult {
				return sdktools.PendingResult{Reason: hold}
			}, func(_ context.Context, call ToolCall) (any, error) {
				keys = append(keys, callOf(t, call.CallKey))
				return "ok", nil
			})
			resp, err := conv.Send(ctx, "go", WithCompositionRunID("r"))
			require.NoError(t, err)
			for _, held := range resp.PendingTools() {
				_, err := conv.ResolveTool(ctx, held.ID)
				require.NoError(t, err)
			}
			assert.Equal(t, []string{"r/pay#1/call"}, keys)
		})
	}
}

// nestingTool calls another tool twice for each call of its own.
type nestingTool struct{ keys []string }

func (*nestingTool) Name() string { return "nesting" }

func (*nestingTool) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, errors.New("the call is needed")
}

func (n *nestingTool) ExecuteCall(
	ctx context.Context, _ *tools.ToolDescriptor, call tools.ToolCall,
) (json.RawMessage, []types.ContentPart, error) {
	n.keys = append(n.keys, call.Origin.CallKey[:len(call.Origin.CallKey)-17])
	for range 2 {
		if res := call.CallTool(ctx, "look", json.RawMessage(`{"at": "x"}`)); res.Error != "" {
			return nil, nil, errors.New(res.Error)
		}
	}
	return json.RawMessage(`"ok"`), nil, nil
}

// A call one tool makes to another has its own key, which starts with that of the
// call it is made for.
func TestToolCall_CallKeyOfNestedCalls(t *testing.T) {
	ctx := boundedContext(t)
	p := &sameIDsProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil),
		rounds: [][]types.MessageToolCall{payCalls("ann"), payCalls("ann")}}
	conv := openTimeouts(t, "agent", p)
	nesting := &nestingTool{}
	conv.OnToolExecutor("pay", nesting)
	var looked []string
	conv.OnToolCall("look", func(_ context.Context, call ToolCall) (any, error) {
		looked = append(looked, callOf(t, call.CallKey))
		return "ok", nil
	})
	_, err := conv.Send(ctx, "go", WithCompositionRunID("r"))
	require.NoError(t, err)
	assert.Equal(t, []string{"r/pay#1/call-1.1.1", "r/pay#1/call-1.2.1"}, nesting.keys)
	assert.Equal(t, []string{"r/pay#1/call-1.1.1.1", "r/pay#1/call-1.1.1.2", "r/pay#1/call-1.2.1.1",
		"r/pay#1/call-1.2.1.2"}, looked)
}

// A step that goes on again after its provider failed asks the model anew. A call it
// had made is known by its key, and another in the same place is not taken for it.
func TestToolCall_CallKeyWhenTheStepGoesOnAgain(t *testing.T) {
	for name, tt := range map[string]struct {
		again string
		same  bool
	}{"the same call": {"ann", true}, "another call": {"bob", false}} {
		t.Run(name, func(t *testing.T) {
			ctx := boundedContext(t)
			p := &sameIDsProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil),
				rounds: [][]types.MessageToolCall{payCalls("boss"), payCalls("ann"), nil, payCalls(tt.again)}}
			conv := openTimeouts(t, "agent", p, WithPendingStore(sdktools.NewMemoryPendingStore()))
			keys := map[string][]string{}
			conv.OnToolAsyncCall("pay", func(_ context.Context, call ToolCall) sdktools.PendingResult {
				if call.Args["to"] == "boss" {
					return sdktools.PendingResult{Reason: "boss"}
				}
				return sdktools.PendingResult{}
			}, func(_ context.Context, call ToolCall) (any, error) {
				to := call.Args["to"].(string)
				keys[to] = append(keys[to], call.CallKey)
				return "ok", nil
			})
			resp, err := conv.Send(ctx, "go", WithCompositionRunID("r"))
			require.NoError(t, err)
			_, err = conv.ResolveTool(ctx, resp.PendingTools()[0].ID)
			require.NoError(t, err)
			_, err = conv.Continue(ctx)
			require.ErrorContains(t, err, "overloaded")
			_, err = conv.Resume(ctx)
			require.NoError(t, err)

			if tt.same {
				require.Len(t, keys["ann"], 2)
				assert.Equal(t, keys["ann"][0], keys["ann"][1])
				return
			}
			require.Len(t, keys["ann"], 1)
			require.Len(t, keys["bob"], 1)
			assert.NotEqual(t, keys["ann"][0], keys["bob"][0])
		})
	}
}

// A host that runs a tool step on a worker of its own is given the key the call has
// when PromptKit runs it.
func TestStepRequest_CallKey(t *testing.T) {
	ctx := boundedContext(t)
	j := newJournal()
	conv := openTimeouts(t, "tool", mock.NewProvider("m", "m", false), WithStepExecutor(j.executor(inProcess)))
	var ran string
	conv.OnToolCall("pay", func(_ context.Context, call ToolCall) (any, error) {
		ran = call.CallKey
		return "ok", nil
	})
	_, err := conv.Send(ctx, "go", WithCompositionRunID("r"))
	require.NoError(t, err)
	assert.Equal(t, "r/pay#1/call", callOf(t, ran))
	assert.Equal(t, ran, j.started["r/pay#1"].Origin.CallKey)
}
