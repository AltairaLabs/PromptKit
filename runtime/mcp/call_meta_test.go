package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hostClient is a host's client, which says how it was called. metaClient can take
// metadata too, and wrapped is one of this package's with an override.
type hostClient struct{ Client }

func (hostClient) CallTool(context.Context, string, json.RawMessage) (*ToolCallResponse, error) {
	return &ToolCallResponse{Content: []Content{{Text: "own"}}}, nil
}

type metaClient struct{ hostClient }

func (metaClient) CallToolWithMeta(
	_ context.Context, name string, args json.RawMessage, meta map[string]any,
) (*ToolCallResponse, error) {
	return &ToolCallResponse{Content: []Content{{Text: name + string(args) + meta["k"].(string)}}}, nil
}

type wrappedClient struct{ *StreamableClient }

func (wrappedClient) CallTool(context.Context, string, json.RawMessage) (*ToolCallResponse, error) {
	return &ToolCallResponse{Content: []Content{{Text: "own"}}}, nil
}

func TestCallToolWithMeta_HostClients(t *testing.T) {
	for name, tc := range map[string]struct {
		client Client
		want   string
	}{
		"takes metadata":   {metaClient{}, "t{}v"},
		"takes none":       {hostClient{}, "own"},
		"overrides a call": {wrappedClient{NewStreamableClient(ServerConfig{})}, "own"},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := CallToolWithMeta(context.Background(), tc.client, "t", json.RawMessage(`{}`), map[string]any{"k": "v"})
			require.NoError(t, err)
			assert.Equal(t, tc.want, res.Content[0].Text)
		})
	}
}
