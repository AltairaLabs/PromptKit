package sdk

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Some servers send a call without arguments as empty text rather than {}. The
// tool runs all the same.
func TestToolCall_WithoutArguments(t *testing.T) {
	const pack = `{"id": "p", "version": "1.0.0",
		"tools": {"list_files": {"name": "list_files", "description": "List the files", "parameters": {"type": "object", "properties": {}}}},
		"prompts": {"chat": {"id": "chat", "name": "Chat", "version": "1.0.0", "system_template": "Help.", "tools": ["list_files"]}}}`
	w := newConvWire(t, convWireReply{ToolName: "list_files", ToolArgs: ""}, convWireReply{Text: "Two files."})
	conv := openConvPack(t, w, pack)
	var got []map[string]any
	conv.OnTool("list_files", func(args map[string]any) (any, error) {
		got = append(got, args)
		return []string{"a", "b"}, nil
	})

	resp, err := conv.Send(t.Context(), "Which files are there?")

	require.NoError(t, err)
	assert.Equal(t, []map[string]any{{}}, got)
	assert.Equal(t, "Two files.", resp.Text())
}
