package sdk

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// lookupThenAnswer is a model that looks up order 1, then answers.
func lookupThenAnswer(t *testing.T) *Conversation {
	t.Helper()
	return openRoundsConv(t,
		mock.Turn{Type: "tool_calls", ToolCalls: []mock.ToolCall{{Name: "lookup", Arguments: map[string]any{"id": "1"}}}},
		mock.Turn{Type: "text", Content: "Ready."},
	)
}

// A client tool handler presents files by returning a PresentedResult, as a
// server-side handler does: the Response lists them, the result keeps them,
// and the model is given the result with a note naming them.
func TestOnClientTool_HandlerPresentsOutputs(t *testing.T) {
	conv := lookupThenAnswer(t)
	conv.OnClientTool("lookup", func(_ context.Context, req ClientToolRequest) (any, error) {
		return presenting(req.Args["id"]), nil
	})

	resp, err := conv.Send(context.Background(), "plot order 1")
	require.NoError(t, err)

	assert.Equal(t, []types.PresentedOutput{chartOutput}, resp.Outputs())
	results := toolResultsOf(resp.TurnMessages())
	require.Len(t, results, 1)
	assert.Equal(t, []types.PresentedOutput{chartOutput}, results[0].Outputs)
	assert.Equal(t, "plotted 1\n\nPresented chart.png (image/png)", results[0].GetTextContent())
}

// A client handler that returns content parts in a PresentedResult gives the
// model those parts, followed by the note.
func TestOnClientTool_HandlerPresentsOutputsWithParts(t *testing.T) {
	conv := lookupThenAnswer(t)
	conv.OnClientTool("lookup", func(context.Context, ClientToolRequest) (any, error) {
		return PresentedResult{
			Result: []types.ContentPart{types.NewTextPart("plotted")}, Outputs: []types.PresentedOutput{chartOutput},
		}, nil
	})

	resp, err := conv.Send(context.Background(), "plot order 1")
	require.NoError(t, err)

	results := toolResultsOf(resp.TurnMessages())
	require.Len(t, results, 1)
	assert.Equal(t, []types.ContentPart{
		types.NewTextPart("plotted"), types.NewTextPart("\n\nPresented chart.png (image/png)"),
	}, results[0].Parts)
	assert.Equal(t, []types.PresentedOutput{chartOutput}, resp.Outputs())
}

// deferredLookup sends a turn whose lookup call is deferred to the caller and
// returns the call's ID.
func deferredLookup(t *testing.T, conv *Conversation) string {
	t.Helper()
	conv.DeferClientTool("lookup")
	resp, err := conv.Send(context.Background(), "plot order 1")
	require.NoError(t, err)
	require.Len(t, resp.ClientTools(), 1)
	return resp.ClientTools()[0].CallID
}

// A caller that answers a deferred client tool with a PresentedResult
// presents its files: the resumed turn's Response lists them, and the model
// is given the result with a note naming them.
func TestSendToolResult_PresentedResultPresentsOutputs(t *testing.T) {
	cases := map[string]struct {
		answer    any
		wantText  string
		wantParts []types.ContentPart
	}{
		"value": {
			answer:   PresentedResult{Result: map[string]any{"plotted": true}, Outputs: []types.PresentedOutput{chartOutput}},
			wantText: "{\"plotted\":true}\n\nPresented chart.png (image/png)",
		},
		"pointer": {
			answer:   &PresentedResult{Result: "plotted", Outputs: []types.PresentedOutput{chartOutput}},
			wantText: "\"plotted\"\n\nPresented chart.png (image/png)",
		},
		"parts": {
			answer: PresentedResult{
				Result: []types.ContentPart{types.NewTextPart("plotted")}, Outputs: []types.PresentedOutput{chartOutput},
			},
			wantText: "plotted\n\nPresented chart.png (image/png)",
			wantParts: []types.ContentPart{
				types.NewTextPart("plotted"), types.NewTextPart("\n\nPresented chart.png (image/png)"),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			conv := lookupThenAnswer(t)
			callID := deferredLookup(t, conv)

			require.NoError(t, conv.SendToolResult(context.Background(), callID, tc.answer))
			resp, err := conv.Resume(context.Background())
			require.NoError(t, err)

			assert.Equal(t, "Ready.", resp.Text())
			assert.Equal(t, []types.PresentedOutput{chartOutput}, resp.Outputs())
			results := toolResultsOf(resp.TurnMessages())
			require.Len(t, results, 1)
			assert.Equal(t, []types.PresentedOutput{chartOutput}, results[0].Outputs)
			assert.Equal(t, tc.wantText, results[0].GetTextContent())
			if tc.wantParts != nil {
				assert.Equal(t, tc.wantParts, results[0].Parts)
			}
		})
	}
}

// A client tool that failed after presenting files keeps them: the caller
// passes a PresentedResult as the partial output to FailClientTool.
func TestFailClientTool_PresentedResultKeepsOutputs(t *testing.T) {
	conv := lookupThenAnswer(t)
	callID := deferredLookup(t, conv)

	partial := PresentedResult{Result: "half plotted", Outputs: []types.PresentedOutput{chartOutput}}
	require.NoError(t, conv.FailClientTool(context.Background(), callID, partial, errors.New("device lost")))
	resp, err := conv.Resume(context.Background())
	require.NoError(t, err)

	assert.Equal(t, []types.PresentedOutput{chartOutput}, resp.Outputs())
	results := toolResultsOf(resp.TurnMessages())
	require.Len(t, results, 1)
	assert.Equal(t, "device lost", results[0].Error)
	assert.Equal(t,
		"\"half plotted\"\n\nTool error: device lost\n\nPresented chart.png (image/png)", results[0].GetTextContent())
}
