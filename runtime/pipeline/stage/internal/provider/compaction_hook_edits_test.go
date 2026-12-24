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
	for _, streams := range []bool{false, true} {
		registry := tools.NewRegistry()
		registry.RegisterExecutor(secretReader{})
		require.NoError(t, registry.Register(&tools.ToolDescriptor{Name: "read", Description: "Read.", Mode: "secret",
			InputSchema: json.RawMessage(`{"type":"object"}`)}))
		p := &editProvider{callRecordingProvider: newCallRecordingProvider("p", true), streams: streams}
		stage := NewProviderStageWithHooks(p, registry, nil, &ProviderConfig{
			MaxTokens: 100, Compactor: &compaction.ContextCompactor{BudgetTokens: 5000},
		}, nil, hooks.NewRegistry(hooks.WithProviderHook(&secretHook{})))
		stage.turnState = &core.TurnState{AllowedTools: []string{"read"}}
		input := make(chan core.StreamElement, 1)
		input <- core.NewMessageElement(&types.Message{Role: "user", Content: "go"})
		close(input)
		output := make(chan core.StreamElement, 200)
		require.NoError(t, stage.Process(t.Context(), input, output))

		require.Len(t, p.requests, editRounds+1)
		assert.Contains(t, p.requests[editRounds], "compacted]")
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
