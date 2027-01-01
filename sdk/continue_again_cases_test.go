package sdk

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	rtpipeline "github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// streamsModel streams: the nth call says "part" and then waits for its context, or fails.
type streamsModel struct {
	*agentModel
	n, at int
	err   error
	reqs  [][]types.Message
}

func (*streamsModel) SupportsStreaming() bool { return true }
func (m *streamsModel) PredictStreamWithTools(ctx context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string) (<-chan providers.StreamChunk, error) {
	m.n++
	m.reqs = append(m.reqs, append([]types.Message(nil), req.Messages...))
	ch := make(chan providers.StreamChunk, 4)
	if m.n == m.at {
		ch <- providers.StreamChunk{Content: "part", Delta: "part"}
		go func() {
			defer close(ch)
			err := m.err
			if err == nil {
				<-ctx.Done()
				err = ctx.Err()
			} else {
				time.Sleep(20 * time.Millisecond)
			}
			stop := "error"
			ch <- providers.StreamChunk{Content: "part", Error: err, FinishReason: &stop}
		}()
		return ch, nil
	}
	resp, err := m.answer(&req)
	if err != nil {
		return nil, err
	}
	stop := "stop"
	ch <- providers.StreamChunk{Content: resp.Content, Delta: resp.Content, ToolCalls: resp.ToolCalls, FinishReason: &stop, CostInfo: resp.CostInfo}
	close(ch)
	return ch, nil
}

func openSlow(t *testing.T, p providers.Provider, opts ...Option) *Conversation {
	conv, err := Open(slowPack(t), "a", append([]Option{WithProvider(p), WithSkipSchemaValidation()}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	conv.OnToolAsync("refund", func(map[string]any) sdktools.PendingResult { return sdktools.PendingResult{Reason: "money"} },
		func(a map[string]any) (any, error) { return fmt.Sprint("paid ", a["id"]), nil })
	return conv
}

func historyOf(t *testing.T, conv *Conversation) (out []string) {
	for _, m := range conv.Messages(t.Context()) {
		id := ""
		if m.ToolResult != nil {
			id = m.ToolResult.ID
		}
		for _, c := range m.ToolCalls {
			id += c.ID
		}
		out = append(out, fmt.Sprintf("%s:%s:%s:%s", m.Role, id, m.GetContent(), m.FinishReason))
	}
	return out
}

// The reply is cut short while it streams, and the turn is gone on with.
func TestContinueAgain_PartialReply(t *testing.T) {
	for name, down := range map[string]error{"canceled": nil, "down": errors.New("down")} {
		t.Run(name, func(t *testing.T) {
			mustEnd(t)
			m := &streamsModel{agentModel: scripted(map[string][][]types.MessageToolCall{"a": {refunds("7")}}), at: 2, err: down}
			conv := openSlow(t, m)
			resp, err := conv.Send(t.Context(), "go")
			require.NoError(t, err)
			_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
			defer cancel()
			_, err = conv.Continue(ctx)
			require.Error(t, err)
			done, err := conv.Continue(t.Context())
			require.NoError(t, err)
			assert.Equal(t, "a(paid 7)", done.Text())
			n := 0
			for _, x := range conv.Messages(t.Context()) {
				if x.ToolResult != nil {
					n++
				}
			}
			assert.Equal(t, 1, n, "the call has one result")
		})
	}
}

// The provider numbers the calls of each reply from 0, and a log stores each round.
func TestContinueAgain_ReusedID(t *testing.T) {
	for _, log := range []bool{false, true} {
		mustEnd(t)
		store := statestore.NewMemoryStore()
		opts := []Option{WithStateStore(store), WithConversationID("n")}
		if log {
			opts = append(opts, WithMessageLog(store))
		}
		r := refunds("7")
		r[0].ID = "call_0"
		m := scripted(map[string][][]types.MessageToolCall{"a": {r, {{ID: "call_0", Name: "slow", Args: []byte(`{}`)}}}})
		conv := openSlow(t, m, opts...)
		first := true
		conv.OnToolCtx("slow", func(ctx context.Context, _ map[string]any) (any, error) {
			if first {
				first = false
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return "slow done", nil
		})
		resp, err := conv.Send(t.Context(), "go")
		require.NoError(t, err)
		_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
		defer cancel()
		_, err = conv.Continue(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		done, err := conv.Continue(t.Context())
		require.NoError(t, err)
		want := "a(paid 7,slow done)" // the round was not stored, and is made again
		if log {
			want = "a(paid 7,Error: context deadline exceeded)"
		}
		assert.Equal(t, want, done.Text())
	}
}

// ResumeStream goes on with a turn that a log has the answers of.
func TestContinueAgain_LogStream(t *testing.T) {
	mustEnd(t)
	store := statestore.NewMemoryStore()
	m := failsOnce([][]types.MessageToolCall{refunds("7")}, 2, errors.New("down"))
	conv := openSlow(t, m, WithStateStore(store), WithConversationID("n"), WithMessageLog(store))
	resp, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
	require.NoError(t, err)
	_, err = conv.Continue(t.Context())
	require.Error(t, err)
	for ch := range conv.ResumeStream(t.Context()) {
		require.NoError(t, ch.Error)
	}
}

func openWhere(t *testing.T, m *hangsOn, opts ...Option) *Conversation {
	registry := tools.NewRegistry()
	require.NoError(t, registry.Register(&tools.ToolDescriptor{Name: "where", Description: "w", Mode: "client", InputSchema: []byte(`{"type":"object"}`)}))
	return openSlow(t, m, append(opts, WithToolRegistry(registry))...)
}

// The host answers once more while the first attempt is under way.
func TestContinueAgain_AnsweredDuringAttempt(t *testing.T) {
	for _, limit := range []int{0, 1} {
		mustEnd(t)
		m := failsOnce([][]types.MessageToolCall{{{ID: "w", Name: "where", Args: []byte(`{}`)}}}, 2, nil)
		conv := openWhere(t, m, WithToolPolicy(&rtpipeline.ToolPolicy{MaxCallsPerMinute: limit}))
		_, err := conv.Send(t.Context(), "go")
		require.NoError(t, err)
		require.NoError(t, conv.SendToolResult(t.Context(), "w", "first"))
		ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
		defer cancel()
		time.AfterFunc(30*time.Millisecond, func() { _ = conv.SendToolResult(context.Background(), "w", "second") })
		_, err = conv.Resume(ctx)
		require.Error(t, err)
		done, err := conv.Resume(t.Context())
		require.NoError(t, err)
		assert.Equal(t, `a("first")`, done.Text())
	}
}

func TestContinueAgain_BetweenAttempts(t *testing.T) {
	for name, between := range map[string]func(*Conversation) error{
		"again":  func(c *Conversation) error { return c.SendToolResult(t.Context(), "w", "second") },
		"fail":   func(c *Conversation) error { return c.FailClientTool(t.Context(), "w", nil, errors.New("no")) },
		"reject": func(c *Conversation) error { c.RejectClientTool(t.Context(), "w", "no"); return nil },
		"clear":  func(c *Conversation) error { return c.Clear() },
		"fork": func(c *Conversation) error {
			f, err := c.Fork()
			if err == nil {
				_, e := f.Resume(t.Context())
				assert.Error(t, e, "a fork has no answers")
				_ = f.Close()
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			mustEnd(t)
			m := failsOnce([][]types.MessageToolCall{{{ID: "w", Name: "where", Args: []byte(`{}`)}}}, 2, errors.New("down"))
			conv := openWhere(t, m)
			_, err := conv.Send(t.Context(), "go")
			require.NoError(t, err)
			require.NoError(t, conv.SendToolResult(t.Context(), "w", "first"))
			_, err = conv.Resume(t.Context())
			require.Error(t, err)
			require.NoError(t, between(conv))
			done, err := conv.Resume(t.Context())
			if name == "clear" {
				require.ErrorContains(t, err, "no resolved tool results to resume with")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, `a("first")`, done.Text())
		})
	}
}

// The context ends as the reply is complete: it is stored, and the stream ends in an error.
func TestContinueAgain_CanceledAtTheEnd(t *testing.T) {
	again := 0
	for range 100 {
		ctx, cancel := context.WithCancel(t.Context())
		m := &streamsModel{agentModel: scripted(map[string][][]types.MessageToolCall{"a": {refunds("7")}})}
		conv := openSlow(t, m)
		resp, err := conv.Send(t.Context(), "go")
		require.NoError(t, err)
		_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
		require.NoError(t, err)
		var failed error
		for chunk := range conv.ResumeStream(ctx) {
			if chunk.Error != nil {
				failed = chunk.Error
			}
			if chunk.Type == ChunkText {
				cancel()
			}
		}
		cancel()
		if failed == nil || len(conv.Messages(t.Context())) != 4 {
			continue
		}
		_, err = conv.Continue(t.Context())
		if err == nil {
			again++
		}
	}
	assert.Zero(t, again, "turns that were done and went on again, of 100")
}

// b streams, and is canceled in its reply after c has answered.
func TestContinueAgain_NestedPartial(t *testing.T) {
	mustEnd(t)
	var ran refunded
	m := &streamsModel{agentModel: scripted(aAsksBAsksC)}
	conv, err := Open(refundPack(t), "a", WithProvider(m), WithSkipSchemaValidation(), WithLocalAgents())
	require.NoError(t, err)
	defer conv.Close()
	holdRefunds(conv, &ran)
	resp, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
	require.NoError(t, err)
	m.at = m.n + 2 // c, and then b
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	_, err = conv.Continue(ctx)
	require.Error(t, err)
	done, err := conv.Continue(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "a(b(c(paid 7)))", done.Text())
}
