package integration

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/sdk/v2"
)

// ---------------------------------------------------------------------------
// Test capability that registers a custom tool
// ---------------------------------------------------------------------------

// testCapability is a minimal Capability that registers a single tool and
// tracks whether its handler was invoked.
type testCapability struct {
	toolCalled atomic.Bool
}

func (c *testCapability) Name() string { return "test-cap" }

func (c *testCapability) Init(_ sdk.CapabilityContext) error { return nil }

func (c *testCapability) RegisterTools(registry *tools.Registry) {
	_ = registry.Register(&tools.ToolDescriptor{
		Name:        "test-cap__ping",
		Description: "Returns pong",
		Mode:        "local",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {},
			"additionalProperties": false
		}`),
		OutputSchema: json.RawMessage(`{
			"type": "object",
			"properties": { "result": { "type": "string" } },
			"required": ["result"]
		}`),
	})

	registry.RegisterExecutor(&pingExecutor{cap: c})
}

func (c *testCapability) Close() error { return nil }

// pingExecutor is a local executor for the test-cap__ping tool.
type pingExecutor struct {
	cap *testCapability
}

func (e *pingExecutor) Name() string { return "local" }

func (e *pingExecutor) Execute(_ context.Context, _ *tools.ToolDescriptor, _ json.RawMessage) (json.RawMessage, error) {
	e.cap.toolCalled.Store(true)
	return json.RawMessage(`{"result":"pong"}`), nil
}

// pingPack's chat prompt selects test-cap__ping.
const pingPack = `{
  "id": "ping", "name": "ping", "version": "1.0.0",
  "template_engine": {"version": "v1", "syntax": "{{variable}}"},
  "prompts": {"chat": {"id": "chat", "name": "Chat", "version": "1.0.0",
    "system_template": "Ping.", "tools": ["test-cap__ping"]}}
}`

// ---------------------------------------------------------------------------
// 8.1 — Explicit capability registers and exposes tools
// ---------------------------------------------------------------------------

func TestCapability_ExplicitCapabilityRegistersTools(t *testing.T) {
	cap := &testCapability{}
	conv := openTestConvWithPack(t, pingPack, "chat",
		sdk.WithSkipSchemaValidation(),
		sdk.WithCapability(cap),
	)

	// A host capability's RegisterTools runs against a scratch registry: its
	// tools are host tools, offered when the prompt selects them, and the
	// conversation's registry holds none of them (#2956).
	tool := offeredDefinition(conv, "test-cap__ping")
	require.NotNil(t, tool, "capability tool test-cap__ping should be offered")
	assert.Equal(t, "Returns pong", tool.Description)
	assert.Nil(t, conv.ToolRegistry().Get("test-cap__ping"))
}

// ---------------------------------------------------------------------------
// 8.2 — Workflow auto-infers WorkflowCapability
// ---------------------------------------------------------------------------

func TestCapability_WorkflowAutoInference(t *testing.T) {
	wc := openTestWorkflow(t)

	// A workflow pack should auto-infer WorkflowCapability, which registers
	// the workflow__transition tool. AvailableEvents being non-empty proves
	// the capability was initialized and the state machine is active.
	avail := wc.AvailableEvents()
	assert.NotEmpty(t, avail, "workflow should have available events in entry state")
	assert.Contains(t, avail, "Escalate")
	assert.Contains(t, avail, "Resolve")
}
