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
)

// A host tool registered on a reopened conversation's registry is offered,
// and run by the host's executor, in the round Resume, ResumeStream or
// Continue carries on (#3013): a resumed round brings the conversation's
// tools up to date as Send and Stream do.

// refundPackJSON's prompt lists issue_refund, which the pack does not
// define: the host registers it.
const refundPackJSON = `{"id": "refund-desk", "version": "1.0.0",
	"prompts": {"chat": {"id": "chat", "name": "Chat", "system_template": "You refund.",
		"tools": ["issue_refund"]}}}`

// refundDesk is the host's AsyncCallExecutor for issue_refund: it holds the
// call named hold and completes every other one, recording the calls it ran.
type refundDesk struct {
	hold string
	mu   sync.Mutex
	ran  []tools.ToolCall
}

func (*refundDesk) Name() string { return "refund-desk" }

func (*refundDesk) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"refunded":"sync"}`), nil
}

func (d *refundDesk) ExecuteCallAsync(
	_ context.Context, desc *tools.ToolDescriptor, call tools.ToolCall,
) (*tools.ToolExecutionResult, error) {
	if call.ID == d.hold {
		return &tools.ToolExecutionResult{
			Status:      tools.ToolStatusPending,
			PendingInfo: &tools.PendingToolInfo{Reason: "review", ToolName: desc.Name},
		}, nil
	}
	d.mu.Lock()
	d.ran = append(d.ran, call)
	d.mu.Unlock()
	return &tools.ToolExecutionResult{Status: tools.ToolStatusComplete, Content: json.RawMessage(`{"refunded":true}`)}, nil
}

func (d *refundDesk) calls() []tools.ToolCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]tools.ToolCall(nil), d.ran...)
}

// registerRefundDesk registers issue_refund and its executor on conv's
// registry, after Open.
func registerRefundDesk(t *testing.T, conv *Conversation, desk *refundDesk) {
	t.Helper()
	conv.ToolRegistry().RegisterExecutor(desk)
	require.NoError(t, conv.ToolRegistry().Register(&tools.ToolDescriptor{
		Name: "issue_refund", Description: "Refund an order", Mode: desk.Name(),
		InputSchema: json.RawMessage(`{"type":"object","properties":{"order":{"type":"string"}}}`),
	}))
}

// resumeModes carries on a held round each way a caller can: Resume,
// ResumeStream and Continue. Each returns the reply's text.
func resumeModes(t *testing.T) map[string]func(context.Context, *Conversation) (string, error) {
	return map[string]func(context.Context, *Conversation) (string, error){
		"Resume": func(ctx context.Context, c *Conversation) (string, error) {
			resp, err := c.Resume(ctx)
			if err != nil {
				return "", err
			}
			return resp.Text(), nil
		},
		"ResumeStream": func(ctx context.Context, c *Conversation) (string, error) {
			var final *Response
			for chunk := range c.ResumeStream(ctx) {
				if chunk.Error != nil {
					return "", chunk.Error
				}
				if chunk.Type == ChunkDone {
					final = chunk.Message
				}
			}
			require.NotNil(t, final, "the stream ends with its response")
			return final.Text(), nil
		},
		"Continue": func(ctx context.Context, c *Conversation) (string, error) {
			resp, err := c.Continue(ctx)
			if err != nil {
				return "", err
			}
			return resp.Text(), nil
		},
	}
}

func TestResumedRound_RunsAHostToolRegisteredOnTheReopenedConversation(t *testing.T) {
	for name, resume := range resumeModes(t) {
		t.Run(name, func(t *testing.T) {
			provider := &roundsProvider{ToolProvider: mock.NewToolProvider("mock", "mock-model", false, nil),
				rounds: []providers.PredictionResponse{
					{ToolCalls: []types.MessageToolCall{{ID: "r1", Name: "issue_refund", Args: []byte(`{"order":"A-1"}`)}}},
					{ToolCalls: []types.MessageToolCall{{ID: "r2", Name: "issue_refund", Args: []byte(`{"order":"B-2"}`)}}},
					{Content: "Both refunded."},
				}}
			state := statestore.NewMemoryStore()
			pack := writeWorkflowTestPack(t, refundPackJSON)
			opts := []Option{WithProvider(provider), WithSkipSchemaValidation(), WithStateStore(state)}
			ctx := context.Background()

			held, err := Open(pack, "chat", append(opts, WithConversationID("refund-"+name))...)
			require.NoError(t, err)
			registerRefundDesk(t, held, &refundDesk{hold: "r1"})
			resp, err := held.Send(ctx, "refund my two orders")
			require.NoError(t, err)
			require.Len(t, resp.ClientTools(), 1, "the host holds the first refund")
			require.NoError(t, held.Close())

			resumed, err := Resume("refund-"+name, pack, "chat", opts...)
			require.NoError(t, err)
			t.Cleanup(func() { _ = resumed.Close() })
			desk := &refundDesk{hold: "r1"}
			registerRefundDesk(t, resumed, desk)
			require.NoError(t, resumed.SendToolResult(ctx, "r1", map[string]any{"refunded": true}))
			text, err := resume(ctx, resumed)
			require.NoError(t, err)

			assert.Equal(t, "Both refunded.", text)
			ran := desk.calls()
			require.Len(t, ran, 1, "the host's executor runs the resumed round's call")
			assert.Equal(t, "r2", ran[0].ID)
			assert.Equal(t, "issue_refund", ran[0].Name)
			assert.JSONEq(t, `{"order":"B-2"}`, string(ran[0].Args))
			assert.JSONEq(t, `{"refunded":true}`, toolResultFor(t, resumed, "r2").GetTextContent())
		})
	}
}

// An MCP server that could not be listed at Open, and that the background
// retry lists while a round is held, is offered in the resumed round, and the
// model's call to its tool reaches it.
func TestResumedRound_OffersAnMCPServerListedOnRetry(t *testing.T) {
	for name, resume := range resumeModes(t) {
		t.Run(name, func(t *testing.T) {
			servers := newFakeMCPServers()
			servers.set("up", "a")
			servers.set("late", "b")
			servers.setFailing("late", true)
			prov := newMCPScriptProvider(map[int][]types.MessageToolCall{
				0: snapCall("r1", "issue_refund", `{"order":"A-1"}`),
				1: snapCall("b1", "mcp__late__b", `{}`),
			})
			conv, err := Open(mcpPack(t, `["mcp__*", "issue_refund"]`), "chat", WithProvider(prov),
				WithSkipSchemaValidation(), WithMCP("up", "fake-up"), WithMCP("late", "fake-late"), servers.option())
			require.NoError(t, err)
			t.Cleanup(func() { _ = conv.Close() })
			registerRefundDesk(t, conv, &refundDesk{hold: "r1"})
			ctx := context.Background()

			resp, err := conv.Send(ctx, "refund, then look it up")
			require.NoError(t, err)
			require.Len(t, resp.ClientTools(), 1, "the host holds the refund")
			servers.setFailing("late", false)
			require.Eventually(t, func() bool {
				return slices.Equal(conv.MCPTools(), []string{"mcp__late__b", "mcp__up__a"})
			}, 5*time.Second, time.Millisecond, "the retry lists the late server")
			require.NoError(t, conv.SendToolResult(ctx, "r1", map[string]any{"refunded": true}))
			text, err := resume(ctx, conv)
			require.NoError(t, err)

			assert.Equal(t, "done", text)
			offered := prov.offered()
			require.Len(t, offered, 3)
			assert.Equal(t, []string{"issue_refund", "mcp__up__a"}, offered[0], "late is not listed when the turn starts")
			assert.Equal(t, []string{"issue_refund", "mcp__late__b", "mcp__up__a"}, offered[1],
				"the resumed round is offered the late server's tool")
			assert.Equal(t, []string{"late:b"}, servers.callsSeen(), "the call reaches the late server")
			assert.Equal(t, "late:b", prov.result("mcp__late__b"))
		})
	}
}
