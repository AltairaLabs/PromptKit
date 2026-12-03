package sdk

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

var (
	chartOutput  = types.PresentedOutput{ID: "out-1", Filename: "chart.png", MIMEType: "image/png", SizeBytes: 2048}
	reportOutput = types.PresentedOutput{ID: "out-2", Filename: "summary.pdf", MIMEType: "application/pdf"}
)

// outputsByID are the outputs a lookup of an order id presents.
var outputsByID = map[string][]types.PresentedOutput{
	"1": {chartOutput},
	"2": {reportOutput},
}

// presentingRounds is a model that looks up order 1, then order 2, then
// answers: two tool rounds, each presenting what its lookup presents.
func presentingRounds(t *testing.T) *Conversation {
	t.Helper()
	return openRoundsConv(t,
		mock.Turn{Type: "tool_calls", ToolCalls: []mock.ToolCall{{Name: "lookup", Arguments: map[string]any{"id": "1"}}}},
		mock.Turn{Type: "tool_calls", ToolCalls: []mock.ToolCall{{Name: "lookup", Arguments: map[string]any{"id": "2"}}}},
		mock.Turn{Type: "text", StreamChunks: []string{"Both ", "ready."}, Content: "Both ready."},
	)
}

// presenting is the lookup result for id that presents its outputs.
func presenting(id any) PresentedResult {
	s := fmt.Sprint(id)
	return PresentedResult{Result: "plotted " + s, Outputs: outputsByID[s]}
}

// toolResultsOf returns the tool results among msgs.
func toolResultsOf(msgs []types.Message) []types.MessageToolResult {
	var out []types.MessageToolResult
	for i := range msgs {
		if msgs[i].ToolResult != nil {
			out = append(out, *msgs[i].ToolResult)
		}
	}
	return out
}

// Every handler form that returns a value can present outputs by returning a
// PresentedResult: the turn's Response lists them in order across rounds,
// each tool result keeps its own, and the model is given the result with a
// note naming them.
func TestSend_HandlerPresentsOutputs(t *testing.T) {
	forms := map[string]func(c *Conversation){
		"OnTool": func(c *Conversation) {
			c.OnTool("lookup", func(args map[string]any) (any, error) { return presenting(args["id"]), nil })
		},
		"OnTool pointer": func(c *Conversation) {
			c.OnTool("lookup", func(args map[string]any) (any, error) {
				r := presenting(args["id"])
				return &r, nil
			})
		},
		"OnToolCtx": func(c *Conversation) {
			c.OnToolCtx("lookup", func(_ context.Context, args map[string]any) (any, error) {
				return presenting(args["id"]), nil
			})
		},
		"OnToolCall": func(c *Conversation) {
			c.OnToolCall("lookup", func(_ context.Context, call ToolCall) (any, error) {
				return presenting(call.Args["id"]), nil
			})
		},
		"OnToolAsync": func(c *Conversation) {
			c.OnToolAsync("lookup",
				func(map[string]any) sdktools.PendingResult { return sdktools.PendingResult{} },
				func(args map[string]any) (any, error) { return presenting(args["id"]), nil })
		},
		"OnToolAsyncCall": func(c *Conversation) {
			c.OnToolAsyncCall("lookup",
				func(context.Context, ToolCall) sdktools.PendingResult { return sdktools.PendingResult{} },
				func(_ context.Context, call ToolCall) (any, error) { return presenting(call.Args["id"]), nil })
		},
	}
	for name, register := range forms {
		t.Run(name, func(t *testing.T) {
			conv := presentingRounds(t)
			register(conv)

			resp, err := conv.Send(context.Background(), "plot orders 1 and 2")
			require.NoError(t, err)

			assert.Equal(t, []types.PresentedOutput{chartOutput, reportOutput}, resp.Outputs())
			results := toolResultsOf(resp.TurnMessages())
			require.Len(t, results, 2)
			assert.Equal(t, []types.PresentedOutput{chartOutput}, results[0].Outputs)
			assert.Equal(t, "plotted 1\n\nPresented chart.png (image/png)", results[0].GetTextContent())
			assert.Equal(t, []types.PresentedOutput{reportOutput}, results[1].Outputs)
			assert.Equal(t, "plotted 2\n\nPresented summary.pdf (application/pdf)", results[1].GetTextContent())
		})
	}
}

// A handler that returns a plain value presents nothing, and its result is
// given to the model as it was.
func TestSend_PlainHandlerPresentsNothing(t *testing.T) {
	conv := presentingRounds(t)
	conv.OnTool("lookup", func(args map[string]any) (any, error) { return "plotted", nil })

	resp, err := conv.Send(context.Background(), "plot orders 1 and 2")
	require.NoError(t, err)

	assert.Nil(t, resp.Outputs())
	results := toolResultsOf(resp.TurnMessages())
	require.Len(t, results, 2)
	assert.Equal(t, "plotted", results[0].GetTextContent())
	assert.Nil(t, results[0].Outputs)
}

// A handler that fails presents nothing: what it returned with its error is
// discarded, as its result is.
func TestSend_FailedHandlerPresentsNothing(t *testing.T) {
	conv := presentingRounds(t)
	conv.OnTool("lookup", func(args map[string]any) (any, error) {
		return presenting(args["id"]), fmt.Errorf("sandbox crashed")
	})

	resp, err := conv.Send(context.Background(), "plot orders 1 and 2")
	require.NoError(t, err)

	assert.Nil(t, resp.Outputs())
	results := toolResultsOf(resp.TurnMessages())
	require.Len(t, results, 2)
	assert.Equal(t, "Tool execution failed: sandbox crashed", results[0].GetTextContent())
	assert.Nil(t, results[0].Outputs)
}

// Stream sends a ChunkOutputPresented for each output, after the result of
// the call that presented it and with its round, and its ChunkDone Response
// lists every output of the turn as Send's does.
func TestStream_ReportsEachPresentedOutput(t *testing.T) {
	conv := presentingRounds(t)
	conv.OnTool("lookup", func(args map[string]any) (any, error) { return presenting(args["id"]), nil })

	var got []string
	var resp *Response
	for chunk := range conv.Stream(context.Background(), "plot orders 1 and 2") {
		require.NoError(t, chunk.Error)
		switch chunk.Type {
		case ChunkToolResult:
			got = append(got, fmt.Sprintf("result %d %s", chunk.Round, chunk.ToolResult.ID))
		case ChunkOutputPresented:
			got = append(got, fmt.Sprintf("output %d %s %s", chunk.Round, chunk.ToolResult.ID, chunk.Output.Filename))
		case ChunkDone:
			got = append(got, "done")
			resp = chunk.Message
		}
	}

	assert.Equal(t, []string{
		"result 0 call_0_lookup", "output 0 call_0_lookup chart.png",
		"result 1 call_0_lookup", "output 1 call_0_lookup summary.pdf",
		"done",
	}, got)
	require.NotNil(t, resp)
	assert.Equal(t, []types.PresentedOutput{chartOutput, reportOutput}, resp.Outputs())
}

// The chunk types' names include the output chunk's.
func TestChunkOutputPresented_String(t *testing.T) {
	assert.Equal(t, "output_presented", ChunkOutputPresented.String())
}

// An approved call presents its handler's outputs as a call the turn runs
// does: the model is given the same result, the resolution carries them, and
// the Response Continue returns lists them.
func TestResolveTool_ApprovedCallPresentsOutputs(t *testing.T) {
	handler := func(map[string]any) (any, error) {
		return PresentedResult{Result: map[string]any{"sent": 1}, Outputs: []types.PresentedOutput{chartOutput}}, nil
	}
	inTurn, _ := sendMessageRun(t, handler, false)
	approved, resolution := sendMessageRun(t, handler, true)

	assert.Equal(t, []types.PresentedOutput{chartOutput}, inTurn.Outputs)
	assert.Equal(t, inTurn.Outputs, approved.Outputs)
	assert.Equal(t, "{\n  \"sent\": 1\n}\n\nPresented chart.png (image/png)", approved.GetTextContent())
	assert.Equal(t, inTurn.GetTextContent(), approved.GetTextContent())
	assert.Equal(t, []types.PresentedOutput{chartOutput}, resolution.Outputs)
	assert.Equal(t, map[string]any{"sent": 1}, resolution.Result, "the result is the handler's value")

	conv, _ := openSettlementConv(t, 1, []string{"Done."})
	conv.OnToolAsync("send_message",
		func(map[string]any) sdktools.PendingResult {
			return sdktools.PendingResult{Reason: "requires_approval"}
		},
		handler)
	ctx := context.Background()
	resp, err := conv.Send(ctx, "message the customer")
	require.NoError(t, err)
	assert.Nil(t, resp.Outputs(), "nothing is presented while the call is held")
	_, err = conv.ResolveTool(ctx, resp.PendingTools()[0].ID)
	require.NoError(t, err)
	cont, err := conv.Continue(ctx)
	require.NoError(t, err)
	assert.Equal(t, []types.PresentedOutput{chartOutput}, cont.Outputs())
}

// An approved call whose result fails the tool's output schema keeps what it
// presented, as a call the turn runs does: the model is told of the failure
// and of the outputs.
func TestResolveTool_ApprovedCallFailingTheSchemaKeepsItsOutputs(t *testing.T) {
	handler := func(map[string]any) (any, error) {
		return PresentedResult{Result: map[string]any{"sent": "yes"}, Outputs: []types.PresentedOutput{chartOutput}}, nil
	}
	inTurn, _ := sendMessageRun(t, handler, false)
	approved, _ := sendMessageRun(t, handler, true)

	require.Contains(t, inTurn.Error, "result validation failed: ")
	assert.Equal(t, []types.PresentedOutput{chartOutput}, inTurn.Outputs)
	assert.Equal(t, inTurn.Outputs, approved.Outputs)
	assert.Equal(t, "Tool execution failed: "+inTurn.Error+"\n\nPresented chart.png (image/png)",
		approved.GetTextContent())
	assert.Equal(t, inTurn.GetTextContent(), approved.GetTextContent())
}

// A realtime conversation's tool call that presents outputs reports them on
// a Response chunk under "presented_outputs", and the transcript keeps them on
// the tool result.
func TestDuplexRealtime_ReportsPresentedOutputs(t *testing.T) {
	store := statestore.NewMemoryStore()
	conv, err := OpenDuplex(createTestPackFile(t, realtimeToolPack), "chat",
		WithProvider(realtimeToolScript()), WithSkipSchemaValidation(), WithStreamingConfig(convDuplexAudio),
		WithStateStore(store), WithConversationID("rt-outputs"))
	require.NoError(t, err)
	conv.OnTool("lookup", func(map[string]any) (any, error) {
		return PresentedResult{Result: "found", Outputs: []types.PresentedOutput{chartOutput, reportOutput}}, nil
	})
	ch, err := conv.Response()
	require.NoError(t, err)

	require.NoError(t, conv.SendText(context.Background(), "first"))
	var reported [][]types.PresentedOutput
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	// Read until the turn that answers the tool result completes.
	for answered, done := false, false; !done; {
		select {
		case c, ok := <-ch:
			require.True(t, ok)
			require.NoError(t, c.Error)
			if outs, has := c.Metadata["presented_outputs"]; has {
				reported = append(reported, outs.([]types.PresentedOutput))
			}
			answered = answered || c.Content == "the answer"
			complete, _ := c.Metadata["assistant_turn_complete"].(bool)
			done = answered && complete
		case <-timer.C:
			t.Fatal("no completed assistant turn")
		}
	}
	require.NoError(t, conv.Close())

	assert.Equal(t, [][]types.PresentedOutput{{chartOutput, reportOutput}}, reported)
	state, err := store.Load(context.Background(), "rt-outputs")
	require.NoError(t, err)
	results := toolResultsOf(state.Messages)
	require.Len(t, results, 1)
	assert.Equal(t, []types.PresentedOutput{chartOutput, reportOutput}, results[0].Outputs)
	assert.Equal(t, "found\n\nPresented chart.png (image/png)\nPresented summary.pdf (application/pdf)",
		results[0].GetTextContent())
}

// A realtime conversation's held call, once approved, reports what its
// handler presented as a call that runs at once does.
func TestDuplexRealtime_ApprovedCallReportsPresentedOutputs(t *testing.T) {
	store := statestore.NewMemoryStore()
	conv, err := OpenDuplex(createTestPackFile(t, realtimeToolPack), "chat",
		WithProvider(realtimeToolScript()), WithSkipSchemaValidation(), WithStreamingConfig(convDuplexAudio),
		WithStateStore(store), WithConversationID("rt-approved-outputs"))
	require.NoError(t, err)
	conv.OnToolAsync("lookup",
		func(map[string]any) sdktools.PendingResult {
			return sdktools.PendingResult{Reason: "requires_approval"}
		},
		func(map[string]any) (any, error) {
			return PresentedResult{Result: "found", Outputs: []types.PresentedOutput{chartOutput}}, nil
		})
	ch, err := conv.Response()
	require.NoError(t, err)
	reported := make(chan []types.PresentedOutput, 4)
	go func() {
		for c := range ch {
			if outs, has := c.Metadata["presented_outputs"]; has {
				reported <- outs.([]types.PresentedOutput)
			}
		}
	}()
	ctx := context.Background()

	require.NoError(t, conv.SendText(ctx, "first"))
	var pending []*sdktools.PendingToolCall
	require.Eventually(t, func() bool {
		pending, err = conv.PendingTools(ctx)
		return err == nil && len(pending) == 1
	}, 5*time.Second, 5*time.Millisecond)
	resolution, err := conv.ResolveTool(ctx, pending[0].ID)
	require.NoError(t, err)
	assert.Equal(t, []types.PresentedOutput{chartOutput}, resolution.Outputs)
	require.NoError(t, conv.ContinueDuplex(ctx))

	select {
	case outs := <-reported:
		assert.Equal(t, []types.PresentedOutput{chartOutput}, outs)
	case <-time.After(5 * time.Second):
		t.Fatal("the approved call's outputs were not reported")
	}
	require.NoError(t, conv.Close())
	state, err := store.Load(ctx, "rt-approved-outputs")
	require.NoError(t, err)
	results := toolResultsOf(state.Messages)
	require.Len(t, results, 1)
	assert.Equal(t, []types.PresentedOutput{chartOutput}, results[0].Outputs)
	assert.Empty(t, reported, "the outputs are reported once")
}
