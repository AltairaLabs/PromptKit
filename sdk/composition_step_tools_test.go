package sdk

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// callingProvider calls one tool, whatever it is offered, and answers with its result.
type callingProvider struct {
	*mock.ToolProvider
	call    string
	offered []string
}

func (*callingProvider) SupportsStreaming() bool { return false }

func (p *callingProvider) BuildTooling(ds []*providers.ToolDescriptor) (providers.ProviderTools, error) {
	p.offered = nil
	for _, d := range ds {
		p.offered = append(p.offered, d.Name)
	}
	return ds, nil
}

func (p *callingProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	last := req.Messages[len(req.Messages)-1]
	if last.ToolResult == nil {
		calls := []types.MessageToolCall{{ID: "c", Name: p.call, Args: json.RawMessage(`{}`)}}
		return providers.PredictionResponse{ToolCalls: calls}, calls, nil
	}
	return providers.PredictionResponse{Content: last.ToolResult.GetTextContent()}, nil, nil
}

const stepToolsPack = `{
	"id": "st", "name": "st", "version": "v1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {"p": {"id": "p", "name": "p", "version": "v1.0.0", "system_template": "Work.", "tools": ["search"]POLICY}},
	"tools": {
		"search": {"name": "search", "description": "s", "parameters": {"type": "object", "properties": {}}},
		"open_pr": {"name": "open_pr", "description": "o", "parameters": {"type": "object", "properties": {}}}},
	"compositions": {"flow": {"version": 1, "steps": [
		{"id": "merge", "kind": "agent", "prompt_task": "p", "input": "${input.pr}", "tools": ["open_pr"]}]}}
}`

// An agent step gets the tools its own list names, and no others: not needing its
// prompt to list them, and not getting those only the prompt lists. What the prompt
// blocks stays blocked.
func TestComposition_AgentStepToolsAreItsOwn(t *testing.T) {
	const blocked = `, "tool_policy": {"blocklist": ["open_pr"]}`
	for name, tt := range map[string]struct {
		policy, call string
		ran          []string
		reply        string
	}{
		"listed by the step alone":   {"", "open_pr", []string{"open_pr"}, "opened"},
		"listed by the prompt alone": {"", "search", nil, "not available"},
		"blocked by the prompt":      {blocked, "open_pr", nil, "blocked"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "st.pack.json")
			require.NoError(t, os.WriteFile(path, []byte(strings.Replace(stepToolsPack, "POLICY", tt.policy, 1)), 0o600))
			p := &callingProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil), call: tt.call}
			conv, err := OpenComposition(path, "flow", WithProvider(p))
			require.NoError(t, err)
			t.Cleanup(func() { _ = conv.Close() })
			var ran []string
			for _, tool := range []string{"search", "open_pr"} {
				conv.OnTool(tool, func(map[string]any) (any, error) { ran = append(ran, tool); return "opened", nil })
			}
			resp, err := conv.Send(boundedContext(t), `{"pr": "7"}`)
			require.NoError(t, err)
			assert.Equal(t, []string{"open_pr"}, p.offered)
			assert.Equal(t, tt.ran, ran)
			assert.Contains(t, string(resp.CompositionOutput()), tt.reply)
		})
	}
}

