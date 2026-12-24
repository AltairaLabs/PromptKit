package claude

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// For a call without arguments Claude streams one empty piece of them.
func TestStreamedToolCall_WithoutArguments(t *testing.T) {
	stream := ""
	for _, event := range []string{
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"list_files","input":{}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":""}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"t2","name":"read_file","input":{}}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"a\"}"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
		`{"type":"message_stop"}`,
	} {
		stream += "data: " + event + "\n\n"
	}
	p, _ := scripted(t, stream)

	chunks, err := p.PredictStreamWithTools(t.Context(), providers.PredictionRequest{Messages: []types.Message{{Role: "user", Content: "Hi"}}}, nil, "auto")
	require.NoError(t, err)
	var last providers.StreamChunk
	for last = range chunks {
	}
	assert.Equal(t, []types.MessageToolCall{
		{ID: "t1", Name: "list_files", Args: json.RawMessage(`{}`)},
		{ID: "t2", Name: "read_file", Args: json.RawMessage(`{"path":"a"}`)},
	}, last.ToolCalls)
}
