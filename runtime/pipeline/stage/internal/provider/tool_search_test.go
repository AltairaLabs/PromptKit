package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// searchProvider records the tools and system prompt it is sent. It has a tool
// search when searches is set.
type searchProvider struct {
	*toolOfferRecorder
	searches   bool
	sent       []*providers.ToolDescriptor
	lastSystem string
}

func (p *searchProvider) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, tools providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.lastSystem = req.System
	return p.toolOfferRecorder.PredictWithTools(ctx, req, tools, choice)
}

func (p *searchProvider) SupportsToolSearch() bool { return p.searches }

func (p *searchProvider) BuildTooling(d []*providers.ToolDescriptor) (providers.ProviderTools, error) {
	p.sent = d
	return p.toolOfferRecorder.BuildTooling(d)
}

func TestToolSearch(t *testing.T) {
	const def = "\n\nMore tools can be found with tool search, from: github, stripe."
	all := []string{"get_time", "mcp__github__get_issue", "mcp__github__list_issues", "mcp__stripe__refund", "memory__recall"}
	for name, tc := range map[string]struct {
		search   *ToolSearch
		searches bool
		allowed  []string
		deferred []string
		line     string
		warns    bool
	}{
		"off":               {nil, true, all, nil, "", false},
		"no search to use":  {&ToolSearch{}, false, all, nil, "", true},
		"on":                {&ToolSearch{}, true, all, []string{"get_time", "github/mcp__github__get_issue", "github/mcp__github__list_issues", "stripe/mcp__stripe__refund"}, def, false},
		"some always sent":  {&ToolSearch{AlwaysLoad: []string{"get_time", "mcp__github__*"}}, true, all, []string{"stripe/mcp__stripe__refund"}, "\n\nMore tools can be found with tool search, from: stripe.", false},
		"all always sent":   {&ToolSearch{AlwaysLoad: []string{"*"}}, true, all, nil, "", false},
		"no server to name": {&ToolSearch{}, true, all[:1], []string{"get_time"}, "\n\nMore tools can be found with tool search.", false},
		"a line of its own": {&ToolSearch{Line: func(g []ToolGroup) string {
			b, _ := json.Marshal(g)
			return string(b)
		}}, true, all[:4], []string{"get_time", "github/mcp__github__get_issue", "github/mcp__github__list_issues", "stripe/mcp__stripe__refund"},
			"\n\n" + `[{"Name":"","Tools":["get_time"]},{"Name":"github","Tools":["mcp__github__get_issue","mcp__github__list_issues"]},{"Name":"stripe","Tools":["mcp__stripe__refund"]}]`, false},
		"no line": {&ToolSearch{Line: func([]ToolGroup) string { return "" }}, true, all[:1], []string{"get_time"}, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			logger.SetLogger(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
			t.Cleanup(func() { logger.SetLogger(nil) })
			reg := tools.NewRegistry()
			for _, tool := range tc.allowed {
				require.NoError(t, reg.Register(&tools.ToolDescriptor{Name: tool, Description: tool, Mode: "mock",
					InputSchema: json.RawMessage(`{"type":"object"}`), MockResult: json.RawMessage(`{}`)}))
			}
			prov := &searchProvider{toolOfferRecorder: &toolOfferRecorder{}, searches: tc.searches}
			st := NewProviderStageWithTurnState(prov, reg, nil, &ProviderConfig{ToolSearch: tc.search}, nil, nil,
				&core.TurnState{SystemPrompt: "Help.", AllowedTools: tc.allowed})

			for range 2 { // a second turn is sent the same, and does not warn again
				runTestStage(t, st, []core.StreamElement{newTestMsgElement("user", "hi")})
				var deferred []string
				require.Len(t, prov.sent, len(tc.allowed), "every tool is sent, deferred or not")
				for _, d := range prov.sent {
					if d.Deferred {
						deferred = append(deferred, strings.TrimPrefix(d.Group+"/"+d.Name, "/"))
					}
				}
				assert.Equal(t, tc.deferred, deferred)
				assert.Equal(t, "Help."+tc.line, prov.lastSystem)
			}
			want := 0
			if tc.warns {
				want = 1
			}
			assert.Equal(t, want, strings.Count(logs.String(), "tool search is on"))
		})
	}
}
