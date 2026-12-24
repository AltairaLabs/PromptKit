package sdk

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tokenizer"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const ksPages = 12

// ksReader asks for ksPages pages on its first turn, with the last the same as the
// first, and answers in text after that.
type ksReader struct {
	mu sync.Mutex
	n  int
}

func (r *ksReader) GetResponse(ctx context.Context, p mock.ResponseParams) (string, error) {
	turn, err := r.GetTurn(ctx, p)
	return turn.Content, err
}

func (r *ksReader) GetTurn(context.Context, mock.ResponseParams) (*mock.Turn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.n++
	if r.n <= ksPages {
		return &mock.Turn{Type: "tool_calls", ToolCalls: []mock.ToolCall{
			{Name: "read", Arguments: map[string]any{"page": r.n % (ksPages - 1)}}}}, nil
	}
	return &mock.Turn{Type: "text", Content: fmt.Sprintf("answer %d", r.n)}, nil
}

// ksProvider keeps the text of each request's messages.
type ksProvider struct {
	*mock.ToolProvider
	requests [][]string
}

func (p *ksProvider) keep(req *providers.PredictionRequest) {
	var texts []string
	for i := range req.Messages {
		texts = append(texts, req.Messages[i].Role+": "+req.Messages[i].GetContent())
	}
	p.requests = append(p.requests, texts)
}

func (p *ksProvider) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, tools providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.keep(&req)
	return p.ToolProvider.PredictWithTools(ctx, req, tools, choice)
}

func (p *ksProvider) PredictStreamWithTools(
	ctx context.Context, req providers.PredictionRequest, tools providers.ProviderTools, choice string,
) (<-chan providers.StreamChunk, error) {
	p.keep(&req)
	return p.ToolProvider.PredictStreamWithTools(ctx, req, tools, choice)
}

func ksCount(texts []string, prefix, part string) int {
	n := 0
	for _, text := range texts {
		if strings.HasPrefix(text, prefix) && strings.Contains(text, part) {
			n++
		}
	}
	return n
}

// ksPack writes the pack the tests read and returns its path.
func ksPack(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "p.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"id":"p","version":"1.0.0",
		"tools":{"read":{"name":"read","description":"Read a page.","parameters":{"type":"object","properties":{"page":{"type":"integer"}}}}},
		"prompts":{"a":{"id":"a","name":"a","version":"1.0.0","system_template":"Read.","tools":["read"]}}}`), 0o600))
	return path
}

// Compaction shortens what the model is sent. The conversation keeps what the tools
// answered, and the next turn sends the model what the last one did, so that the
// provider's prompt cache still holds.
func TestCompaction_SavedConversationKeepsWholeResults(t *testing.T) {
	path := ksPack(t)
	page := func(n int) string { return fmt.Sprintf("Page %d. ", n) + strings.Repeat("some words to read ", 100) }

	for _, streamed := range []bool{false, true} {
		for name, rules := range map[string][]stage.CompactionRule{
			"folded":                   nil,
			"folded, and some removed": {stage.CollapsePairs(), stage.FoldToolResults()},
		} {
			t.Run(fmt.Sprintf("%s, streamed %v", name, streamed), func(t *testing.T) {
				store := statestore.NewMemoryStore()
				p := &ksProvider{ToolProvider: mock.NewToolProviderWithRepository("m", "m", false, &ksReader{})}
				open := func() *Conversation {
					conv, err := Open(path, "a", WithProvider(p), WithSkipSchemaValidation(), WithStateStore(store), WithConversationID("c"),
						WithCompactionStrategy(&stage.ContextCompactor{BudgetTokens: 5000, Rules: rules}))
					require.NoError(t, err)
					conv.OnTool("read", func(args map[string]any) (any, error) { return page(int(args["page"].(float64))), nil })
					return conv
				}
				send := func(conv *Conversation, text string) *Response {
					if !streamed {
						resp, err := conv.Send(t.Context(), text)
						require.NoError(t, err)
						return resp
					}
					var last *Response
					for chunk := range conv.Stream(t.Context(), text) {
						require.NoError(t, chunk.Error)
						if chunk.Message != nil {
							last = chunk.Message
						}
					}
					return last
				}
				conv := open()
				assert.Equal(t, "answer 13", send(conv, "Read it all.").Text())
				require.Len(t, p.requests, ksPages+1)
				final := p.requests[ksPages]
				require.Positive(t, ksCount(final, "tool: ", "compacted]"), "the model is sent shortened results")
				require.NoError(t, conv.Close())

				state, err := store.Load(t.Context(), "c")
				require.NoError(t, err)
				var results []string
				calls := 0
				for i := range state.Messages {
					calls += len(state.Messages[i].ToolCalls)
					if state.Messages[i].Role == "tool" {
						results = append(results, state.Messages[i].GetContent())
					}
				}
				want := make([]string, ksPages)
				for i := range want {
					want[i] = page((i + 1) % (ksPages - 1))
				}
				assert.Equal(t, want, results, "saved results")
				if rules == nil {
					assert.Equal(t, ksPages, calls, "saved calls")
				}

				// A new process carries on from the store.
				conv = open()
				defer conv.Close()
				assert.Equal(t, "answer 14", send(conv, "And then?").Text())
				next := p.requests[ksPages+1]
				assert.Equal(t, append(append([]string{}, final...), "assistant: answer 13", "user: And then?"), next)
			})
		}
	}
}

// The next turn's first request is held to the limit like every other. A message log has
// each result whole, and so has a store that was filled some other way.
func TestCompaction_FirstRequestOfATurn(t *testing.T) {
	path := ksPack(t)
	for _, streamed := range []bool{false, true} {
		t.Run(fmt.Sprintf("streamed %v", streamed), func(t *testing.T) {
			store := statestore.NewMemoryStore()
			p := &ksProvider{ToolProvider: mock.NewToolProviderWithRepository("m", "m", false, &ksReader{})}
			conv, err := Open(path, "a", WithProvider(p), WithSkipSchemaValidation(), WithStateStore(store), WithMessageLog(store),
				WithConversationID("c"), WithCompactionStrategy(&stage.ContextCompactor{BudgetTokens: 5000}))
			require.NoError(t, err)
			defer conv.Close()
			page := strings.Repeat("some words to read ", 100)
			conv.OnTool("read", func(map[string]any) (any, error) { return page, nil })
			for _, text := range []string{"Read it all.", "And then?", "And now?"} {
				if !streamed {
					_, err = conv.Send(t.Context(), text)
					require.NoError(t, err)
					continue
				}
				for chunk := range conv.Stream(t.Context(), text) {
					require.NoError(t, chunk.Error)
				}
			}
			require.Len(t, p.requests, ksPages+3)
			for i, request := range p.requests {
				size := 0
				for _, text := range request {
					size += tokenizer.CountTokens(text)
				}
				assert.LessOrEqual(t, size, 5000, "request %d is over the window", i+1)
				if i >= ksPages {
					assert.Positive(t, ksCount(request, "tool: ", page), "request %d still has recent results whole", i+1)
				}
			}
			state, err := store.Load(t.Context(), "c")
			require.NoError(t, err)
			whole := 0
			for i := range state.Messages {
				if state.Messages[i].GetContent() == page {
					whole++
				}
			}
			assert.Equal(t, ksPages, whole, "the log keeps every result whole")
		})
	}
}
