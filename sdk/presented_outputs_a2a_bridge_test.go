package sdk

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	a2aserver "github.com/AltairaLabs/PromptKit/server/a2a/v2"
)

// servePlotter serves, over A2A as the agent "Plotter" with the skill "plot",
// a conversation whose tools present a chart and a report (presentingRounds),
// and returns its URL.
func servePlotter(t *testing.T, opts ...A2AServerOption) string {
	t.Helper()
	opener := func(string) (a2aserver.Conversation, error) {
		conv := presentingRounds(t)
		conv.OnTool("lookup", func(args map[string]any) (any, error) { return presenting(args["id"]), nil })
		return &streamConvAdapter{convAdapter: convAdapter{c: conv}}, nil
	}
	card := &a2a.AgentCard{
		Name:   "Plotter",
		Skills: []a2a.AgentSkill{{ID: "plot", Name: "plot", Description: "Plots orders"}},
	}
	ts := httptest.NewServer(NewA2AServer(opener, append([]A2AServerOption{WithA2ACard(card)}, opts...)...).Handler())
	t.Cleanup(ts.Close)
	return ts.URL
}

// A PromptKit agent that calls another over A2A keeps the files the other
// presented: each output artifact the remote agent sends becomes an output of
// the call, so the caller's Response lists them and its tool result keeps them as
// metadata, out of the result's text.
//
// With a URI (the remote server resolves outputs) the output's ID is the URI,
// the only reference to the file the caller can use; without one, the ID is
// the reference the remote host issued, from the artifact's data part.
func TestA2ATool_RemoteAgentOutputsReachTheCallerResponse(t *testing.T) {
	cases := map[string]struct {
		opts []A2AServerOption
		want []types.PresentedOutput
	}{
		"file parts": {
			opts: []A2AServerOption{WithA2AOutputURIResolver(func(_ context.Context, o types.PresentedOutput) (string, error) {
				return "https://files.test/" + o.ID, nil
			})},
			want: []types.PresentedOutput{
				{ID: "https://files.test/out-1", Filename: "chart.png", MIMEType: "image/png"},
				{ID: "https://files.test/out-2", Filename: "summary.pdf", MIMEType: "application/pdf"},
			},
		},
		"data parts": {
			want: []types.PresentedOutput{chartOutput, reportOutput},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			url := servePlotter(t, tc.opts...)
			provider := mock.NewToolProviderWithRepository("mock", "mock-model", false, &sequenceRepo{turns: []mock.Turn{
				{Type: "tool_calls", ToolCalls: []mock.ToolCall{
					{Name: "a2a__plotter__plot", Arguments: map[string]any{"query": "plot 1 and 2"}},
				}},
				{Type: "text", Content: "Here they are."},
			}})
			conv, err := Open(writeTestPack(t), "chat",
				WithSkipSchemaValidation(), WithProvider(provider), WithA2AAgent(NewA2AAgent(url)))
			require.NoError(t, err)
			t.Cleanup(func() { _ = conv.Close() })

			resp, err := conv.Send(context.Background(), "plot orders 1 and 2")
			require.NoError(t, err)

			assert.Equal(t, tc.want, resp.Outputs())
			results := toolResultsOf(resp.TurnMessages())
			require.Len(t, results, 1)
			assert.Equal(t, tc.want, results[0].Outputs)
			assert.NotContains(t, results[0].GetTextContent(), "Presented",
				"the outputs are metadata, never the result's text")
		})
	}
}
