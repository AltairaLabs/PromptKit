package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// rsReader reads pages, then searches for the word that was on the third, then answers.
type rsReader struct{ ksReader }

func (r *rsReader) GetTurn(context.Context, mock.ResponseParams) (*mock.Turn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.n++
	switch {
	case r.n <= ksPages:
		return &mock.Turn{Type: "tool_calls", ToolCalls: []mock.ToolCall{{Name: "read", Arguments: map[string]any{"page": r.n}}}}, nil
	case r.n%2 == 1:
		return &mock.Turn{Type: "tool_calls", ToolCalls: []mock.ToolCall{{Name: "result__search", Arguments: map[string]any{"find": "Zebra"}}}}, nil
	}
	return &mock.Turn{Type: "text", Content: "found"}, nil
}

// rsProvider keeps the names of the tools each request offers.
type rsProvider struct {
	ksProvider
	offered [][]string
	systems []string
}

func (p *rsProvider) BuildTooling(ds []*providers.ToolDescriptor) (providers.ProviderTools, error) {
	names := []string{}
	for _, d := range ds {
		names = append(names, d.Name)
	}
	return names, nil
}

func (p *rsProvider) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, tools providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	names, _ := tools.([]string)
	p.offered, p.systems = append(p.offered, names), append(p.systems, req.System)
	return p.ksProvider.PredictWithTools(ctx, req, nil, choice)
}

func (p *rsProvider) PredictStreamWithTools(
	ctx context.Context, req providers.PredictionRequest, tools providers.ProviderTools, choice string,
) (<-chan providers.StreamChunk, error) {
	names, _ := tools.([]string)
	p.offered, p.systems = append(p.offered, names), append(p.systems, req.System)
	return p.ksProvider.PredictStreamWithTools(ctx, req, nil, choice)
}

func rsPage(n int) string {
	text := fmt.Sprintf("Page %d. ", n) + strings.Repeat("some words to read ", 100)
	if n == 3 {
		text += "The zebra is in the garden."
	}
	return text
}

// Once compaction has shortened a result, the model can search the whole of it, in that
// turn and in later ones. Until then it is not offered the tool.
func TestResultSearch(t *testing.T) {
	path := ksPack(t)
	for _, tt := range []struct{ streamed, log bool }{{}, {streamed: true}, {log: true}} {
		t.Run(fmt.Sprintf("%+v", tt), func(t *testing.T) {
			store := statestore.NewMemoryStore()
			p := &rsProvider{ksProvider: ksProvider{ToolProvider: mock.NewToolProviderWithRepository("m", "m", false, &rsReader{})}}
			send := func(text string) {
				opts := []Option{WithProvider(p), WithSkipSchemaValidation(), WithStateStore(store), WithConversationID("c"),
					WithCompactionStrategy(&stage.ContextCompactor{BudgetTokens: 5000})}
				if tt.log {
					opts = append(opts, WithMessageLog(store))
				}
				conv, err := Open(path, "a", opts...)
				require.NoError(t, err)
				defer conv.Close()
				conv.OnTool("read", func(args map[string]any) (any, error) { return rsPage(int(args["page"].(float64))), nil })
				if !tt.streamed {
					resp, err := conv.Send(t.Context(), text)
					require.NoError(t, err)
					require.Equal(t, "found", resp.Text())
					return
				}
				for chunk := range conv.Stream(t.Context(), text) {
					require.NoError(t, chunk.Error)
				}
			}
			send("Read it all. Where is the zebra?")
			send("Where was it again?")

			first := slices.IndexFunc(p.requests, func(r []string) bool { return ksCount(r, "tool: ", "compacted]") > 0 })
			require.Positive(t, first)
			for i, names := range p.offered {
				want, system := []string{"read"}, "Read."
				if i >= first {
					want, system = append(want, "result__search"), "Read.\n\n"+stage.DefaultResultSearchLine
				}
				assert.Equal(t, want, names, "request %d", i+1)
				assert.Equal(t, system, p.systems[i], "request %d", i+1)
			}

			require.Len(t, p.requests, ksPages+4)
			for _, i := range []int{ksPages + 1, ksPages + 3} { // the ones after a search
				answer, ok := strings.CutPrefix(p.requests[i][len(p.requests[i])-1], "tool: ")
				require.True(t, ok)
				var found struct {
					Matches []struct {
						Tool string
						Args map[string]int
						Text string
					}
					Total int
				}
				require.NoError(t, json.Unmarshal([]byte(answer), &found), answer)
				assert.Equal(t, 1, found.Total)
				require.Len(t, found.Matches, 1)
				assert.Equal(t, "read", found.Matches[0].Tool)
				assert.Equal(t, map[string]int{"page": 3}, found.Matches[0].Args)
				assert.True(t, strings.HasSuffix(found.Matches[0].Text, "The zebra is in the garden."), found.Matches[0].Text)
			}
		})
	}
}

// The line in the system prompt can be the application's own, or none.
func TestResultSearch_Line(t *testing.T) {
	for line, want := range map[string]string{"Look it up.": "Read.\n\nLook it up.", "": "Read."} {
		p := &rsProvider{ksProvider: ksProvider{ToolProvider: mock.NewToolProviderWithRepository("m", "m", false, &rsReader{})}}
		conv, err := Open(ksPack(t), "a", WithProvider(p), WithSkipSchemaValidation(),
			WithCompactionStrategy(&stage.ContextCompactor{BudgetTokens: 5000}), WithResultSearch(true, ResultSearchLine(line)))
		require.NoError(t, err)
		defer conv.Close()
		conv.OnTool("read", func(map[string]any) (any, error) { return rsPage(3), nil })
		_, err = conv.Send(t.Context(), "Read it all.")
		require.NoError(t, err)
		assert.Equal(t, "Read.", p.systems[0])
		assert.Equal(t, want, p.systems[len(p.systems)-1])
	}
}

// It is left out with WithResultSearch(false), and without compaction.
func TestResultSearch_Off(t *testing.T) {
	for name, off := range map[string]Option{"option": WithResultSearch(false), "no compaction": WithCompaction(false)} {
		t.Run(name, func(t *testing.T) {
			p := &rsProvider{ksProvider: ksProvider{ToolProvider: mock.NewToolProviderWithRepository("m", "m", false, &ksReader{})}}
			conv, err := Open(ksPack(t), "a", WithProvider(p), WithSkipSchemaValidation(),
				WithCompactionStrategy(&stage.ContextCompactor{BudgetTokens: 5000}), off)
			require.NoError(t, err)
			defer conv.Close()
			conv.OnTool("read", func(map[string]any) (any, error) { return rsPage(1), nil })
			_, err = conv.Send(t.Context(), "Read it all.")
			require.NoError(t, err)
			for i, names := range p.offered {
				assert.Equal(t, []string{"read"}, names, "request %d", i+1)
			}
		})
	}
}

// Without the system's search the name is free for a frontend's tool.
func TestResultSearch_ClientToolOfTheName(t *testing.T) {
	mine := &tools.ToolDescriptor{Name: "result__search", Description: "Mine.", InputSchema: json.RawMessage(`{"type":"object"}`)}
	for _, off := range []bool{false, true} {
		p := &rsProvider{ksProvider: ksProvider{ToolProvider: mock.NewToolProviderWithRepository("m", "m", false, &ksReader{n: ksPages})}}
		conv, err := Open(ksPack(t), "a", WithProvider(p), WithSkipSchemaValidation(), WithResultSearch(!off))
		require.NoError(t, err)
		_, err = conv.Send(t.Context(), "hi", WithClientTools(mine))
		if off {
			require.NoError(t, err)
			assert.Contains(t, p.offered[0], "result__search")
		} else {
			require.ErrorIs(t, err, ErrToolNameConflict)
		}
		require.NoError(t, conv.Close())
	}
}
