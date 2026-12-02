package sdk

import (
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/pack"
)

// WorkflowCapability provides the workflow__transition tool for LLM-initiated
// state transitions.
type WorkflowCapability struct {
	workflowSpec *pack.WorkflowSpec
}

// NewWorkflowCapability creates a new WorkflowCapability.
func NewWorkflowCapability() *WorkflowCapability {
	return &WorkflowCapability{}
}

// Name returns the capability identifier.
func (w *WorkflowCapability) Name() string { return "workflow" }

// Init stores the workflow spec from the pack for later tool registration.
func (w *WorkflowCapability) Init(ctx CapabilityContext) error {
	w.workflowSpec = ctx.Pack.Workflow
	return nil
}

// RegisterTools is a no-op at conversation level.
// WorkflowConversation calls RegisterToolsForState per-state.
func (w *WorkflowCapability) RegisterTools(_ *tools.Registry) {
	/* no-op: tools are registered per-state via RegisterToolsForState */
}

// RegisterToolsForState registers workflow__transition for a specific state.
//
// Deprecated: a WorkflowConversation's state conversations offer the
// state's workflow tools from their toolset, and nothing calls this; use
// OpenWorkflow.
func (w *WorkflowCapability) RegisterToolsForState(
	registry *tools.Registry, state *workflow.State,
) {
	workflow.RegisterTransitionTool(registry, state)
}

// Close is a no-op for WorkflowCapability.
func (w *WorkflowCapability) Close() error { return nil }
