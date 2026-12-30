package a2a

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// guardedExecutor is a host's executor that embeds the A2A one and overrides how it runs.
type guardedExecutor struct{ *Executor }

func (guardedExecutor) ExecuteAsync(
	context.Context, *tools.ToolDescriptor, json.RawMessage,
) (*tools.ToolExecutionResult, error) {
	return &tools.ToolExecutionResult{Status: tools.ToolStatusComplete, Content: json.RawMessage(`"guarded"`)}, nil
}

func (guardedExecutor) ExecuteMultimodal(
	context.Context, *tools.ToolDescriptor, json.RawMessage,
) (json.RawMessage, []types.ContentPart, error) {
	return json.RawMessage(`"guarded"`), nil, nil
}

// An executor that embeds the A2A one is run by its own methods.
func TestExecutor_EmbeddedKeepsItsOverrides(t *testing.T) {
	exec := guardedExecutor{NewExecutor()}
	t.Cleanup(func() { _ = exec.Close() })
	call := tools.ToolCall{Origin: tools.CallOrigin{CallKey: "k"}}
	content, _, err := tools.InvokeExecutor(context.Background(), exec, &tools.ToolDescriptor{}, call)
	require.NoError(t, err)
	assert.JSONEq(t, `"guarded"`, string(content))
	res, err := tools.AsyncInvoker(exec)(context.Background(), &tools.ToolDescriptor{}, call)
	require.NoError(t, err)
	assert.JSONEq(t, `"guarded"`, string(res.Content))
}
