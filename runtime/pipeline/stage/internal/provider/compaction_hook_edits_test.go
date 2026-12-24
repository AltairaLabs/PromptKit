package provider

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/compaction"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const editRounds = 12

// editProvider calls read editRounds times, then answers. It keeps the text of each
// request.
type editProvider struct {
	*callRecordingProvider
	streams  bool
	requests []string
}

func (p *editProvider) SupportsStreaming() bool { return p.streams }

func (p *editProvider) next(req *providers.PredictionRequest) (string, []types.MessageToolCall) {
	var b strings.Builder
	for i := range req.Messages {
		b.WriteString(req.Messages[i].GetContent() + "\n")
	}
	p.requests = append(p.requests, b.String())
	if n := len(p.requests); n <= editRounds {
		args, _ := json.Marshal(map[string]int{"n": n})
		return "", []types.MessageToolCall{{ID: string(rune('a' + n)), Name: "read", Args: args}}
	}
	return "done", nil
}

func (p *editProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	text, calls := p.next(&req)
	return providers.PredictionResponse{Content: text, ToolCalls: calls}, calls, nil
}

func (p *editProvider) PredictStreamWithTools(
	_ context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (<-chan providers.StreamChunk, error) {
	text, calls := p.next(&req)
	reason := "stop"
	ch := make(chan providers.StreamChunk, 1)
	ch <- providers.StreamChunk{Content: text, Delta: text, ToolCalls: calls, FinishReason: &reason}
	close(ch)
	return ch, nil
}

// secretHook takes the secret out of the request's last message.
type secretHook struct{ redactingProviderHook }

func (*secretHook) BeforeCall(_ context.Context, req *hooks.ProviderRequest) hooks.Decision {
	last := &req.Messages[len(req.Messages)-1]
	if last.ToolResult != nil {
		result := *last.ToolResult
		result.Parts = []types.ContentPart{types.NewTextPart(strings.ReplaceAll(last.GetContent(), "hunter2", "****"))}
		last.ToolResult, last.Content = &result, result.GetTextContent()
	}
	return hooks.Allow
}

type secretReader struct{}

func (secretReader) Name() string { return "secret" }
func (secretReader) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return json.Marshal(strings.Repeat("some words to read ", 100) + "the password is hunter2")
}

// What a hook changed in a request stays changed, for the requests after it and for the
// turn's messages, also once the turn was compacted.
func TestCompaction_HookEditsStay(t *testing.T) {
	for _, tt := range []struct{ streams, interrupted, compacts bool }{
		{compacts: true}, {streams: true, compacts: true},
		{interrupted: true, compacts: true}, {streams: true, interrupted: true, compacts: true},
		{interrupted: true}, {streams: true, interrupted: true},
	} {
		registry := tools.NewRegistry()
		registry.RegisterExecutor(secretReader{})
		require.NoError(t, registry.Register(&tools.ToolDescriptor{Name: "read", Description: "Read.", Mode: "secret",
			InputSchema: json.RawMessage(`{"type":"object"}`)}))
		p := &editProvider{callRecordingProvider: newCallRecordingProvider("p", true), streams: tt.streams}
		config := &ProviderConfig{MaxTokens: 100}
		if tt.compacts {
			config.Compactor = &compaction.ContextCompactor{BudgetTokens: 5000}
		}
		stage := NewProviderStageWithHooks(p, registry, nil, config, nil, hooks.NewRegistry(hooks.WithProviderHook(&secretHook{})))
		stage.turnState = &core.TurnState{AllowedTools: []string{"read"}}
		input := make(chan core.StreamElement, 3)
		if tt.interrupted { // which the hook is not given, nor the model
			input <- core.NewMessageElement(&types.Message{Role: "user", Content: "hello"})
			input <- core.NewMessageElement(&types.Message{Role: "assistant", Content: "Hi, I", FinishReason: types.FinishReasonInterrupted})
		}
		input <- core.NewMessageElement(&types.Message{Role: "user", Content: "go"})
		close(input)
		output := make(chan core.StreamElement, 200)
		require.NoError(t, stage.Process(t.Context(), input, output))

		require.Len(t, p.requests, editRounds+1)
		assert.Equal(t, tt.compacts, strings.Contains(p.requests[editRounds], "compacted]"))
		assert.NotContains(t, p.requests[editRounds], "Hi, I")
		assert.NotContains(t, strings.Join(p.requests, ""), "hunter2")
		redacted := 0
		for e := range output {
			if e.Message != nil && e.Message.Role == "tool" {
				assert.NotContains(t, e.Message.GetContent(), "hunter2")
				redacted += strings.Count(e.Message.GetContent(), "****")
			}
		}
		assert.Equal(t, editRounds, redacted, "every result is whole but for the secret")
	}
}

// A hook that would take a secret out of a result does not see the whole of one that is
// folded before its first request, so the turn does not keep the whole of that.
func TestCompaction_ResultNoHookSaw(t *testing.T) {
	result := func(id string) types.Message {
		return types.NewToolResultMessage(types.NewTextToolResult(id, "read", strings.Repeat("some words to read ", 100)+"hunter2"))
	}
	for name, tt := range map[string]struct {
		registry *hooks.Registry
		whole    []bool
	}{
		"provider hook": {hooks.NewRegistry(hooks.WithProviderHook(&secretHook{})), []bool{true, false}},
		"other hooks":   {hooks.NewRegistry(), []bool{true, true}},
		"no hooks":      {nil, []bool{true, true}},
	} {
		stage := newCallHandoffStage(t, newCallRecordingProvider("p", false), nil)
		stage.hookRegistry = tt.registry
		stage.config.Compactor = &compaction.ContextCompactor{BudgetTokens: 2500}
		loop := &toolLoop{stage: stage, messages: []types.Message{result("1")}}
		loop.compactBeforeRound(1) // and result 1 is sent
		loop.messages = append(loop.messages, result("2"), result("3"), result("4"), result("5"), result("6"))
		loop.compactBeforeRound(2)

		var whole []bool
		for i := range 2 {
			assert.Contains(t, loop.modelMessages()[i].GetContent(), "compacted]", name)
			whole = append(whole, strings.Contains(loop.messages[i].GetContent(), "hunter2"))
		}
		assert.Equal(t, tt.whole, whole, name)
	}
}
