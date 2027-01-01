package sdk

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// slowPack is a prompt a with a tool that needs an approval, one that is slow and one that the host
// has.
func slowPack(t *testing.T) string {
	t.Helper()
	return writeWorkflowTestPack(t, strings.NewReplacer(
		`"tools": ["a", "b", "c"]`, `"tools": ["refund", "slow", "where"], "tool_policy": {"max_calls_per_minute": 1}`,
		`"prompts": {`, `"tools": {
			"slow": {"name": "slow", "description": "s", "parameters": {"type": "object"}},
			"refund": {"name": "refund", "description": "r", "parameters": {"type": "object", "properties": {"id": {"type": "string"}}}}
		}, "prompts": {`).Replace(chainPack))
}

// failsOnce is a model whose nth call fails: with err, or as its context ends.
func failsOnce(rounds [][]types.MessageToolCall, n int, err error) *hangsOn {
	model := &hangsOn{agentModel: scripted(map[string][][]types.MessageToolCall{"a": rounds}), n: map[string]int{},
		on: func(_ string, call int) bool { return err == nil && call == n }}
	say, calls := model.say, 0
	model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		if calls++; err != nil && calls == n {
			return "", nil, err
		}
		return say(system, texts)
	}
	return model
}

// An attempt to go on with a turn that failed can be made again, with the same answers.
func TestContinueAgain(t *testing.T) {
	down := errors.New("the provider is down")
	where := types.MessageToolCall{ID: "w", Name: "where", Args: []byte(`{}`)}
	stream := func(conv *Conversation, ctx context.Context) (*Response, error) {
		var last *Response
		for chunk := range conv.ResumeStream(ctx) {
			if chunk.Error != nil {
				return nil, chunk.Error
			}
			if chunk.Type == ChunkDone {
				last = chunk.Message
			}
		}
		return last, nil
	}
	goOn := map[string]func(*Conversation, context.Context) (*Response, error){
		"Continue": (*Conversation).Continue, "Resume": (*Conversation).Resume, "ResumeStream": stream,
	}
	for name, run := range goOn {
		for why, err := range map[string]error{"canceled": nil, "failed": down} {
			t.Run(name+" "+why, func(t *testing.T) {
				mustEnd(t)
				bus := events.NewEventBus()
				defer bus.Close()
				var mu sync.Mutex
				resolved, ran := 0, 0
				bus.Subscribe(events.EventClientToolResolved, func(*events.Event) {
					mu.Lock()
					defer mu.Unlock()
					resolved++
				})
				calls := refunds("7")
				if name != "Continue" {
					calls = []types.MessageToolCall{where}
				}
				model := failsOnce([][]types.MessageToolCall{calls}, 2, err)
				registry := tools.NewRegistry()
				require.NoError(t, registry.Register(&tools.ToolDescriptor{
					Name: "where", Description: "w", Mode: "client", InputSchema: []byte(`{"type":"object"}`),
				}))
				conv, openErr := Open(slowPack(t), "a", WithProvider(model), WithSkipSchemaValidation(),
					WithEventBus(bus), WithToolRegistry(registry))
				require.NoError(t, openErr)
				defer conv.Close()
				conv.OnToolAsync("refund", func(map[string]any) sdktools.PendingResult {
					return sdktools.PendingResult{Reason: "money"}
				}, func(map[string]any) (any, error) { ran++; return "paid", nil })
				resp, sendErr := conv.Send(t.Context(), "go")
				require.NoError(t, sendErr)
				if name == "Continue" {
					_, resolveErr := conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
					require.NoError(t, resolveErr)
				} else {
					require.NoError(t, conv.SendToolResult(t.Context(), "w", "paid"))
				}

				ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
				defer cancel()
				_, firstErr := run(conv, ctx)
				if err == nil {
					err = context.DeadlineExceeded
				}
				require.ErrorIs(t, firstErr, err)
				done, againErr := run(conv, t.Context())
				require.NoError(t, againErr)
				want := "a(paid)"
				if name != "Continue" {
					want = `a("paid")` // as the client's JSON
				}
				assert.Equal(t, want, done.Text(), "the call rate of 1 has counted the answer once")
				require.Len(t, conv.Messages(t.Context()), 4, "the question, the call, its result and the reply")
				if name == "Continue" {
					assert.Equal(t, 1, ran)
					return
				}
				bus.Close() // delivers what was published
				mu.Lock()
				defer mu.Unlock()
				assert.Equal(t, 1, resolved, "it was answered once")
			})
		}
	}
}

// Answers that were given back go with the turn when another begins.
func TestContinueAgain_AnotherTurn(t *testing.T) {
	mustEnd(t)
	model := failsOnce([][]types.MessageToolCall{refunds("7")}, 2, errors.New("down"))
	conv, err := Open(slowPack(t), "a", WithProvider(model), WithSkipSchemaValidation())
	require.NoError(t, err)
	defer conv.Close()
	conv.OnToolAsync("refund", func(map[string]any) sdktools.PendingResult {
		return sdktools.PendingResult{Reason: "money"}
	}, func(map[string]any) (any, error) { return "paid", nil })
	resp, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
	require.NoError(t, err)
	_, err = conv.Continue(t.Context())
	require.ErrorContains(t, err, "down")
	require.Equal(t, 1, conv.resolvedStore.Len())
	_, err = conv.Send(t.Context(), "never mind")
	require.NoError(t, err)
	assert.Zero(t, conv.resolvedStore.Len())
	assert.Empty(t, conv.prepared)
	_, err = conv.Continue(t.Context())
	require.ErrorContains(t, err, "no resolved tools to continue with")
}

// A round in which a call is canceled and another waits for an approval is stored whole, and the
// turn waits for that approval.
func TestContinue_CanceledRoundThatWaits(t *testing.T) {
	for range 20 { // it was a matter of timing
		mustEnd(t)
		model := scripted(map[string][][]types.MessageToolCall{"a": {
			refunds("7"), append([]types.MessageToolCall{{ID: "s", Name: "slow", Args: []byte(`{}`)}}, refunds("8")...),
		}})
		pack := strings.NewReplacer(`"max_calls_per_minute": 1`, `"max_calls_per_minute": 9`)
		path := slowPack(t)
		rewriteFile(t, path, pack)
		conv, err := Open(path, "a", WithProvider(model), WithSkipSchemaValidation())
		require.NoError(t, err)
		defer conv.Close()
		conv.OnToolAsync("refund", func(map[string]any) sdktools.PendingResult {
			return sdktools.PendingResult{Reason: "money"}
		}, func(args map[string]any) (any, error) { return "paid " + args["id"].(string), nil })
		ctx, cancel := context.WithCancel(t.Context())
		conv.OnToolCtx("slow", func(ctx context.Context, _ map[string]any) (any, error) {
			cancel()
			<-ctx.Done()
			return nil, ctx.Err()
		})
		resp, err := conv.Send(t.Context(), "go")
		require.NoError(t, err)
		_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
		require.NoError(t, err)
		resp, err = conv.Continue(ctx)
		require.NoError(t, err)
		require.Len(t, resp.PendingTools(), 1)
		require.Len(t, conv.Messages(t.Context()), 5, "the question, two rounds of calls, and two results")
		_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
		require.NoError(t, err)
		done, err := conv.Continue(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "a(paid 7,Error: context canceled,paid 8)", done.Text())
	}
}

func rewriteFile(t *testing.T, path string, with *strings.Replacer) {
	t.Helper()
	text, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(with.Replace(string(text))), 0o600))
}

// With a message log the answers are stored before the model is asked. The turn goes on from there.
func TestContinueAgain_MessageLog(t *testing.T) {
	mustEnd(t)
	store := statestore.NewMemoryStore()
	model := failsOnce([][]types.MessageToolCall{refunds("7")}, 2, errors.New("down"))
	open := func() *Conversation {
		conv, err := Open(slowPack(t), "a", WithProvider(model), WithSkipSchemaValidation(),
			WithStateStore(store), WithMessageLog(store), WithConversationID("n"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conv.Close() })
		conv.OnToolAsync("refund", func(map[string]any) sdktools.PendingResult {
			return sdktools.PendingResult{Reason: "money"}
		}, func(map[string]any) (any, error) { return "paid", nil })
		return conv
	}
	conv := open()
	resp, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
	require.NoError(t, err)
	_, err = conv.Continue(t.Context())
	require.ErrorContains(t, err, "down")
	stored := conv.Messages(t.Context())
	require.NoError(t, conv.Close())
	require.Len(t, stored, 3, "the question, the call and its result")

	again := open()
	done, err := again.Continue(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "a(paid)", done.Text())
	assert.Len(t, again.Messages(t.Context()), 4)
}
