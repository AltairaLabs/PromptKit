package sdk

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// lateVADProvider calls late_tool when it is offered and no tool result is
// in the request yet, and records each call's tool names.
type lateVADProvider struct {
	*mock.ToolProvider
	mu      sync.Mutex
	offered [][]string
}

func (p *lateVADProvider) SupportsStreaming() bool { return false }

func (p *lateVADProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, offered providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	var names []string
	if descs, ok := offered.([]*providers.ToolDescriptor); ok {
		for _, d := range descs {
			names = append(names, d.Name)
		}
	}
	p.mu.Lock()
	p.offered = append(p.offered, names)
	p.mu.Unlock()
	if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == "tool" || len(names) == 0 {
		return providers.PredictionResponse{Content: "done"}, nil, nil
	}
	calls := []types.MessageToolCall{{ID: "v1", Name: "late_tool", Args: []byte(`{}`)}}
	return providers.PredictionResponse{ToolCalls: calls}, calls, nil
}

// PredictStream records a call sent without tools, as Predict does.
func (p *lateVADProvider) PredictStream(
	ctx context.Context, req providers.PredictionRequest,
) (<-chan providers.StreamChunk, error) {
	resp, err := p.Predict(ctx, req)
	ch := make(chan providers.StreamChunk, 1)
	ch <- providers.StreamChunk{Content: resp.Content, Delta: resp.Content, FinishReason: strPtr("stop")}
	close(ch)
	return ch, err
}

func (p *lateVADProvider) Predict(ctx context.Context, req providers.PredictionRequest) (providers.PredictionResponse, error) {
	resp, _, err := p.PredictWithTools(ctx, req, nil, "")
	return resp, err
}

func (p *lateVADProvider) seen() [][]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]string(nil), p.offered...)
}

// syncLateExecutor runs every tool routed to "late", safely across goroutines.
type syncLateExecutor struct {
	mu  sync.Mutex
	ran []string
}

func (e *syncLateExecutor) Name() string { return "late" }

func (e *syncLateExecutor) Execute(_ context.Context, d *tools.ToolDescriptor, _ json.RawMessage) (json.RawMessage, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ran = append(e.ran, d.Name)
	return json.RawMessage(`"late ran"`), nil
}

func (e *syncLateExecutor) runs() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.ran...)
}

// A VAD voice session has no Send to start its turns: a tool and executor
// the host registers after OpenDuplex are offered and run from the next
// voice turn, as they are on text (#2955).
func TestSessionToolset_VADTurnOffersAHostToolRegisteredAfterOpen(t *testing.T) {
	if testing.Short() {
		t.Skip("drives a real VAD turn")
	}
	prov := &lateVADProvider{ToolProvider: mock.NewToolProvider("vad", "vad-model", false, nil)}
	conv, err := OpenDuplex(createTestPackFile(t, `{"id": "late-vad", "name": "late-vad", "version": "1.0.0",
		"template_engine": {"version": "v1", "syntax": "{{variable}}"},
		"prompts": {"chat": {"id": "chat", "name": "Chat", "version": "1.0.0",
			"system_template": "You look things up.", "tools": ["late_tool"]}}}`),
		"chat", WithProvider(prov), WithSkipSchemaValidation(),
		WithVADMode(newScriptedSTT("ada"), newConvMockTTSService(), vadTestConfig()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	exec := &syncLateExecutor{}
	conv.ToolRegistry().RegisterExecutor(exec)
	require.NoError(t, conv.ToolRegistry().Register(&tools.ToolDescriptor{Name: "late_tool", Description: "Late",
		Mode: "late", InputSchema: json.RawMessage(`{"type":"object"}`)}))

	convDrain(t, conv)
	speakOneUtterance(t, conv)

	if !assert.Eventually(t, func() bool { return len(exec.runs()) > 0 }, 8*time.Second, 5*time.Millisecond) {
		t.Fatalf("late_tool never ran; offered per call: %v", prov.seen())
	}
	assert.Equal(t, []string{"late_tool"}, exec.runs())
	prov.mu.Lock()
	defer prov.mu.Unlock()
	assert.Equal(t, []string{"late_tool"}, prov.offered[0], "offered on the voice turn")
}
