package provider

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// presentingExecutor runs "plot" calls as a sandbox would: it answers with a
// result and the files it presented.
type presentingExecutor struct {
	result tools.ToolExecutionResult
}

func (e *presentingExecutor) Name() string { return "sandbox" }

func (e *presentingExecutor) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}

func (e *presentingExecutor) ExecuteCallAsync(
	context.Context, *tools.ToolDescriptor, tools.ToolCall,
) (*tools.ToolExecutionResult, error) {
	res := e.result
	return &res, nil
}

// requestRecorder is a tool-calling provider that records the messages each
// call is sent.
type requestRecorder struct {
	*mock.ToolProvider
	mu       sync.Mutex
	script   [][]types.MessageToolCall
	requests [][]types.Message
}

func (p *requestRecorder) SupportsStreaming() bool { return false }

func (p *requestRecorder) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req.Messages)
	if len(p.script) == 0 {
		return providers.PredictionResponse{Content: "Here is your chart."}, nil, nil
	}
	calls := p.script[0]
	p.script = p.script[1:]
	return providers.PredictionResponse{ToolCalls: calls}, calls, nil
}

var plotOutputs = []types.PresentedOutput{
	{ID: "out-1", Filename: "chart.png", MIMEType: "image/png", SizeBytes: 2048},
	{ID: "out-2", Filename: "summary.pdf", MIMEType: "application/pdf", SizeBytes: 9000},
}

// runPlotTurn runs one turn in which the model calls "plot" once, executed by
// exec, and returns the turn's transcript, the messages the model was sent on
// its second call, and the tool.output.presented events in publish order.
func runPlotTurn(t *testing.T, exec *presentingExecutor) (
	transcript []types.Message, secondRequest []types.Message, presented []*events.ToolOutputPresentedData,
) {
	t.Helper()
	reg := tools.NewRegistry()
	reg.RegisterExecutor(exec)
	require.NoError(t, reg.Register(&tools.ToolDescriptor{
		Name: "plot", Description: "plot", Mode: "sandbox", InputSchema: json.RawMessage(`{"type":"object"}`),
	}))
	provider := &requestRecorder{
		ToolProvider: mock.NewToolProvider("mock", "mock-model", false, nil),
		script:       [][]types.MessageToolCall{{{ID: "call-1", Name: "plot", Args: json.RawMessage(`{}`)}}},
	}
	bus := events.NewEventBus()
	snapshot := collectEvents(bus, events.EventToolOutputPresented, events.EventToolCallCompleted,
		events.EventToolCallFailed)
	turnState := core.NewTurnState()
	turnState.AllowedTools = []string{"plot"}
	stg := NewProviderStageWithTurnState(provider, reg, &pipeline.ToolPolicy{}, &ProviderConfig{},
		events.NewEmitter(bus, "run", "sess", "conv"), nil, turnState)

	elems, err := runProviderStage(t, stg, "plot the load")
	require.NoError(t, err)
	for i := range elems {
		if elems[i].Message != nil {
			transcript = append(transcript, *elems[i].Message)
		}
	}
	provider.mu.Lock()
	require.Len(t, provider.requests, 2)
	secondRequest = provider.requests[1]
	provider.mu.Unlock()

	got := drainEvents(t, bus, snapshot)
	sort.Slice(got, func(i, j int) bool { return got[i].Sequence < got[j].Sequence })
	var providerCallID string
	for _, e := range got {
		switch d := e.Data.(type) {
		case *events.ToolCallEventData:
			require.Empty(t, presented, "an output is reported after its call's completion")
			providerCallID = d.ProviderCallID
		case *events.ToolOutputPresentedData:
			// The output points at the provider call that requested its tool
			// call, as the tool call's own event does.
			require.NotEmpty(t, d.ProviderCallID)
			require.Equal(t, providerCallID, d.ProviderCallID)
			d.ProviderCallID = ""
			presented = append(presented, d)
		default:
			t.Fatalf("payload %T", e.Data)
		}
	}
	return transcript, secondRequest, presented
}

func toolResultOf(t *testing.T, msgs []types.Message) *types.MessageToolResult {
	t.Helper()
	for i := range msgs {
		if msgs[i].Role == "tool" && msgs[i].ToolResult != nil {
			return msgs[i].ToolResult
		}
	}
	t.Fatal("no tool result message")
	return nil
}

// A tool that presents files keeps them on its result message, in order; the
// model is given a note naming them after the result's text; and each one is
// reported as tool.output.presented.
func TestToolLoop_PresentedOutputsReachTheTranscriptAndANoteReachesTheModel(t *testing.T) {
	transcript, sent, presented := runPlotTurn(t, &presentingExecutor{result: tools.ToolExecutionResult{
		Status: tools.ToolStatusComplete, Content: json.RawMessage(`"Plotted 3 regions."`), Outputs: plotOutputs,
	}})

	const wantText = "Plotted 3 regions.\n\nPresented chart.png (image/png)\nPresented summary.pdf (application/pdf)"
	recorded := toolResultOf(t, transcript)
	assert.Equal(t, plotOutputs, recorded.Outputs)
	assert.Equal(t, wantText, recorded.GetTextContent())

	given := toolResultOf(t, sent)
	assert.Equal(t, wantText, given.GetTextContent(), "the model reads the note")

	assert.Equal(t, []*events.ToolOutputPresentedData{
		{ToolName: "plot", CallID: "call-1", Output: plotOutputs[0], Round: 1},
		{ToolName: "plot", CallID: "call-1", Output: plotOutputs[1], Round: 1},
	}, presented)
}

// A call that fails after presenting a file still presented it.
func TestToolLoop_FailedCallKeepsWhatItPresented(t *testing.T) {
	transcript, _, presented := runPlotTurn(t, &presentingExecutor{result: tools.ToolExecutionResult{
		Status: tools.ToolStatusFailed, Error: "kernel died", Outputs: plotOutputs[:1],
	}})

	recorded := toolResultOf(t, transcript)
	assert.Equal(t, plotOutputs[:1], recorded.Outputs)
	assert.Equal(t, "kernel died", recorded.Error)
	assert.Equal(t, "Tool execution failed: kernel died\n\nPresented chart.png (image/png)", recorded.GetTextContent())
	assert.Equal(t, []*events.ToolOutputPresentedData{
		{ToolName: "plot", CallID: "call-1", Output: plotOutputs[0], Round: 1},
	}, presented)
}

// A tool that presents nothing reports nothing and its result has no note.
func TestToolLoop_NoOutputsNoNoteNoEvent(t *testing.T) {
	transcript, _, presented := runPlotTurn(t, &presentingExecutor{result: tools.ToolExecutionResult{
		Status: tools.ToolStatusComplete, Content: json.RawMessage(`"Plotted."`),
	}})

	recorded := toolResultOf(t, transcript)
	assert.Nil(t, recorded.Outputs)
	assert.Equal(t, "Plotted.", recorded.GetTextContent())
	assert.Empty(t, presented)
}

// A multimodal result keeps its media parts for the model, then the note, and
// its outputs stay on the message.
func TestToolLoop_MultimodalResultKeepsItsPartsThenTheNote(t *testing.T) {
	img := types.ContentPart{Type: types.ContentTypeImage, Media: &types.MediaContent{
		Data: func() *string { s := "aGk="; return &s }(), MIMEType: "image/png",
	}}
	transcript, sent, _ := runPlotTurn(t, &presentingExecutor{result: tools.ToolExecutionResult{
		Status: tools.ToolStatusComplete, Content: json.RawMessage(`{}`),
		Parts:   []types.ContentPart{types.NewTextPart("Preview:"), img},
		Outputs: plotOutputs[:1],
	}})

	recorded := toolResultOf(t, transcript)
	assert.Equal(t, plotOutputs[:1], recorded.Outputs)
	assert.Equal(t, []types.ContentPart{
		types.NewTextPart("Preview:"), img, types.NewTextPart("\n\nPresented chart.png (image/png)"),
	}, recorded.Parts)
	assert.Equal(t, recorded.Parts, toolResultOf(t, sent).Parts, "the model is given the parts and the note")
}
