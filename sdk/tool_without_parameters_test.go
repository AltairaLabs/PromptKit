package sdk

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
)

// A pack tool need not declare parameters. A model can call it all the same.
func TestToolWithoutParametersRuns(t *testing.T) {
	path := writeWorkflowTestPack(t, `{"id": "np", "name": "np", "version": "v1.0.0",
		"template_engine": {"version": "v1", "syntax": "{{variable}}"},
		"prompts": {"p": {"id": "p", "name": "p", "version": "v1.0.0", "system_template": "Work.", "tools": ["ping"]}},
		"tools": {"ping": {"name": "ping", "description": "Answers."}}}`)
	p := &callingProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil), call: "ping"}
	conv, err := Open(path, "p", WithProvider(p))
	require.NoError(t, err)
	defer func() { _ = conv.Close() }()
	conv.OnTool("ping", func(args map[string]any) (any, error) { return "pong", nil })
	resp, err := conv.Send(boundedContext(t), "go")
	require.NoError(t, err)
	assert.Equal(t, "pong", resp.Text())
	desc, err := conv.toolDescriptorFor("ping")
	require.NoError(t, err)
	assert.JSONEq(t, `{"type": "object", "properties": {}}`, string(json.RawMessage(desc.InputSchema)))
}
