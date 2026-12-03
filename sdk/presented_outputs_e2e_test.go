package sdk

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// requestRecorder is the mock tool provider, recording the history of every
// request it is sent.
type requestRecorder struct {
	*mock.ToolProvider
	mu   sync.Mutex
	sent [][]types.Message
}

func (p *requestRecorder) record(req providers.PredictionRequest) {
	p.mu.Lock()
	defer p.mu.Unlock()
	msgs := make([]types.Message, len(req.Messages))
	for i := range req.Messages {
		msgs[i] = types.CloneMessage(req.Messages[i])
	}
	p.sent = append(p.sent, msgs)
}

func (p *requestRecorder) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, t providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.record(req)
	return p.ToolProvider.PredictWithTools(ctx, req, t, choice)
}

func (p *requestRecorder) PredictStreamWithTools(
	ctx context.Context, req providers.PredictionRequest, t interface{}, choice string,
) (<-chan providers.StreamChunk, error) {
	p.record(req)
	return p.ToolProvider.PredictStreamWithTools(ctx, req, t, choice)
}

// lastToolResults are the tool results in the last request the provider was
// sent.
func (p *requestRecorder) lastToolResults() []types.MessageToolResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.sent) == 0 {
		return nil
	}
	return toolResultsOf(p.sent[len(p.sent)-1])
}

// A tool's presented outputs are metadata, end to end: the provider is sent
// the tool's own result, and the history, the Response, the recording and an
// eval context all hold that same bare result with the outputs beside it.
func TestSend_PresentedOutputsAreMetadataEndToEnd(t *testing.T) {
	provider := &requestRecorder{ToolProvider: mock.NewToolProviderWithRepository("mock", "mock-model", false,
		&sequenceRepo{turns: []mock.Turn{
			{Type: "tool_calls", ToolCalls: []mock.ToolCall{{Name: "lookup", Arguments: map[string]any{"id": "1"}}}},
			{Type: "text", Content: "Your chart is ready."},
		}})}
	store, err := events.NewFileEventStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	conv, err := Open(writeWorkflowTestPack(t, roundsPackJSON), "chat",
		WithProvider(provider), WithSkipSchemaValidation(), WithEventStore(store))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	conv.OnTool("lookup", func(args map[string]any) (any, error) { return presenting(args["id"]), nil })
	ctx := context.Background()

	resp, err := conv.Send(ctx, "plot order 1")
	require.NoError(t, err)

	bare := []types.ContentPart{types.NewTextPart("plotted 1")}
	outputs := []types.PresentedOutput{chartOutput}

	sent := provider.lastToolResults()
	require.Len(t, sent, 1, "the provider is sent the tool's result")
	assert.Equal(t, bare, sent[0].Parts, "the provider is sent the tool's own result")

	assert.Equal(t, outputs, resp.Outputs())
	inResponse := toolResultsOf(resp.TurnMessages())
	require.Len(t, inResponse, 1)
	assert.Equal(t, bare, inResponse[0].Parts)
	assert.Equal(t, outputs, inResponse[0].Outputs)

	history := conv.Messages(ctx)
	inHistory := toolResultsOf(history)
	require.Len(t, inHistory, 1)
	assert.Equal(t, bare, inHistory[0].Parts)
	assert.Equal(t, outputs, inHistory[0].Outputs)

	evalCtx := evals.BuildEvalContext(history, 0, conv.ID(), "chat", nil)
	require.Len(t, evalCtx.ToolCalls, 1)
	assert.Equal(t, bare, evalCtx.ToolCalls[0].Result)
	assert.Equal(t, outputs, evalCtx.ToolCalls[0].Outputs)

	id := conv.ID()
	require.NoError(t, conv.Close())
	require.NoError(t, store.Sync())
	stored, err := store.Query(ctx, &events.EventFilter{SessionID: id})
	require.NoError(t, err)
	var recorded []*events.MessageToolResult
	for _, e := range stored {
		if d, ok := e.Data.(*events.MessageCreatedData); ok && d.ToolResult != nil {
			recorded = append(recorded, d.ToolResult)
		}
	}
	require.Len(t, recorded, 1, "the recording holds the tool result")
	assert.Equal(t, bare, recorded[0].Parts)
	assert.Equal(t, outputs, recorded[0].Outputs)
}
