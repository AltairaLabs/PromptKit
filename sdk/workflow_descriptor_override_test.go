package sdk

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const descriptorOverrideWorkflowPack = `{
	"id": "wf-override", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {
		"gather_info": {"id": "gather_info", "name": "g", "version": "1.0.0", "system_template": "You gather."},
		"process": {"id": "process", "name": "p", "version": "1.0.0", "system_template": "You process."},
		"wrap": {"id": "wrap", "name": "w", "version": "1.0.0", "system_template": "You wrap up."}
	},
	"workflow": {"version": 2, "entry": "intake", "states": {
		"intake": {"prompt_task": "gather_info", "on_event": {"InfoComplete": "processing"},
			"artifacts": {"summary": {"type": "text/plain"}}},
		"processing": {"prompt_task": "process", "on_event": {"Done": "finished"}},
		"finished": {"prompt_task": "wrap"}
	}}
}`

// propertyRecorder transitions on its first round, then answers in text, and
// records the property names of workflow__transition and workflow__set_artifact
// as offered on every model call.
type propertyRecorder struct {
	*mock.ToolProvider
	mu     sync.Mutex
	rounds int
	offers []map[string][]string // per call: tool name -> sorted property names
}

func (p *propertyRecorder) SupportsStreaming() bool { return false }

func (p *propertyRecorder) PredictWithTools(
	_ context.Context, _ providers.PredictionRequest, offered providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rounds++
	seen := map[string][]string{}
	if descs, ok := offered.([]*providers.ToolDescriptor); ok {
		for _, d := range descs {
			var schema struct {
				Properties map[string]json.RawMessage `json:"properties"`
			}
			_ = json.Unmarshal(d.InputSchema, &schema)
			props := []string{}
			for name := range schema.Properties {
				props = append(props, name)
			}
			sort.Strings(props)
			seen[d.Name] = props
		}
	}
	p.offers = append(p.offers, seen)
	if p.rounds == 1 {
		calls := []types.MessageToolCall{{
			ID: "t1", Name: "workflow__transition", Args: []byte(`{"event":"InfoComplete","context":"gathered"}`),
		}}
		return providers.PredictionResponse{ToolCalls: calls}, calls, nil
	}
	return providers.PredictionResponse{Content: "done"}, nil, nil
}

func (p *propertyRecorder) Predict(
	ctx context.Context, req providers.PredictionRequest,
) (providers.PredictionResponse, error) {
	resp, _, err := p.PredictWithTools(ctx, req, nil, "")
	return resp, err
}

// extendSchema adds a string property to a descriptor's input schema.
func extendSchema(prop string) ToolDescriptorPatchFn {
	return func(d *tools.ToolDescriptor) {
		var schema map[string]any
		if err := json.Unmarshal(d.InputSchema, &schema); err != nil {
			return
		}
		props, _ := schema["properties"].(map[string]any)
		props[prop] = map[string]any{"type": "string"}
		d.InputSchema, _ = json.Marshal(schema)
	}
}

// A descriptor override on a workflow tool reaches the provider at the entry
// state, in the rounds that follow a mid-turn transition, and in the
// conversation opened for the next state. Each registration is built fresh, so
// the patch is applied once and the property appears exactly once.
func TestWorkflowToolDescriptorOverride_ReachesProviderAcrossStates(t *testing.T) {
	provider := &propertyRecorder{ToolProvider: mock.NewToolProvider("rec", "rec-model", false, nil)}
	wc, err := OpenWorkflow(writeWorkflowTestPack(t, descriptorOverrideWorkflowPack),
		WithProvider(provider), WithSkipSchemaValidation(),
		WithToolDescriptorOverride("workflow__transition", extendSchema("escalation_reason")),
		WithToolDescriptorOverride("workflow__set_artifact", extendSchema("note")),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })

	_, err = wc.Send(context.Background(), "hello")
	require.NoError(t, err)
	require.Equal(t, "processing", wc.CurrentState())
	_, err = wc.Send(context.Background(), "next")
	require.NoError(t, err)

	provider.mu.Lock()
	defer provider.mu.Unlock()
	require.Len(t, provider.offers, 3)
	transition := []string{"context", "escalation_reason", "event"}
	artifact := []string{"name", "note", "value"}
	assert.Equal(t, transition, provider.offers[0]["workflow__transition"], "entry state")
	assert.Equal(t, artifact, provider.offers[0]["workflow__set_artifact"], "entry state")
	assert.Equal(t, transition, provider.offers[1]["workflow__transition"], "round after the mid-turn transition")
	assert.Equal(t, transition, provider.offers[2]["workflow__transition"], "the next state's conversation")
}
