// Benchmarks of SDK operations through the public API, with an in-process
// provider and the default in-memory state store. Per-Send cost across history
// sizes is BenchmarkPipeline_PerSend (sdk/integration).
//
// Run with: go -C sdk test -run '^$' -bench . -benchmem .
package sdk_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/sdk/v2"
)

const benchPackJSON = `{
	"id": "bench",
	"version": "1.0.0",
	"prompts": {
		"chat": {
			"id": "chat", "name": "Chat",
			"system_template": "You help {{customer}}.",
			"tools": ["lookup_order"]
		}
	},
	"tools": {
		"lookup_order": {"name": "lookup_order", "description": "Look up an order", "mode": "local",
			"parameters": {"type": "object", "properties": {"id": {"type": "string"}}}}
	}
}`

// benchToolProvider calls lookup_order once per turn: when the last message
// is not a tool result it asks for the tool, otherwise it answers "done".
type benchToolProvider struct {
	*mock.ToolProvider
}

func newBenchToolProvider() *benchToolProvider {
	return &benchToolProvider{ToolProvider: mock.NewToolProvider("bench", "bench-model", false, nil)}
}

func (p *benchToolProvider) SupportsStreaming() bool { return false }

func (p *benchToolProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == "tool" {
		return providers.PredictionResponse{Content: "done"}, nil, nil
	}
	calls := []types.MessageToolCall{{ID: "call-1", Name: "lookup_order", Args: json.RawMessage(`{"id":"42"}`)}}
	return providers.PredictionResponse{ToolCalls: calls}, calls, nil
}

func (p *benchToolProvider) Predict(
	ctx context.Context, req providers.PredictionRequest,
) (providers.PredictionResponse, error) {
	resp, _, err := p.PredictWithTools(ctx, req, nil, "")
	return resp, err
}

func writeBenchPack(b *testing.B) string {
	b.Helper()
	path := filepath.Join(b.TempDir(), "bench.pack.json")
	if err := os.WriteFile(path, []byte(benchPackJSON), 0o644); err != nil {
		b.Fatal(err)
	}
	return path
}

func openBench(b *testing.B, packPath string, provider providers.Provider) *sdk.Conversation {
	b.Helper()
	conv, err := sdk.Open(packPath, "chat", sdk.WithProvider(provider), sdk.WithSkipSchemaValidation())
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	return conv
}

// BenchmarkOpen measures sdk.Open of a pack with one prompt and one tool, and
// its Close.
func BenchmarkOpen(b *testing.B) {
	packPath := writeBenchPack(b)
	provider := newBenchToolProvider()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		conv := openBench(b, packPath, provider)
		if err := conv.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}
}

// BenchmarkVariableAccess measures Conversation.SetVar and GetVar, alone and
// from parallel goroutines.
func BenchmarkVariableAccess(b *testing.B) {
	conv := openBench(b, writeBenchPack(b), newBenchToolProvider())
	b.Cleanup(func() { _ = conv.Close() })

	b.Run("SetVar", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			conv.SetVar("customer", "Ada")
		}
	})
	b.Run("GetVar", func(b *testing.B) {
		conv.SetVar("customer", "Ada")
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if v, ok := conv.GetVar("customer"); !ok || v != "Ada" {
				b.Fatalf("GetVar = %q, %v; want Ada", v, ok)
			}
		}
	})
	b.Run("Parallel", func(b *testing.B) {
		var n atomic.Int64
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if n.Add(1)%2 == 0 {
					conv.SetVar("customer", "Ada")
				} else {
					conv.GetVar("customer")
				}
			}
		})
	})
}

// BenchmarkOnTool measures registering a tool handler with
// Conversation.OnTool.
func BenchmarkOnTool(b *testing.B) {
	conv := openBench(b, writeBenchPack(b), newBenchToolProvider())
	b.Cleanup(func() { _ = conv.Close() })
	handler := func(map[string]any) (any, error) { return "shipped", nil }
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		conv.OnTool(fmt.Sprintf("tool_%d", i%64), handler)
	}
}

// BenchmarkSendWithToolCall measures one Send whose model round calls a
// registered tool: the provider round, the tool dispatch through the
// executor, and the second round that answers. Each iteration uses a new
// conversation (opened untimed) so history does not grow.
func BenchmarkSendWithToolCall(b *testing.B) {
	packPath := writeBenchPack(b)
	provider := newBenchToolProvider()
	var calls atomic.Int64
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		conv := openBench(b, packPath, provider)
		conv.SetVar("customer", "Ada")
		conv.OnTool("lookup_order", func(map[string]any) (any, error) {
			calls.Add(1)
			return "shipped", nil
		})
		b.StartTimer()

		resp, err := conv.Send(ctx, "where is order 42?")

		b.StopTimer()
		if err != nil || resp.Text() != "done" {
			b.Fatalf("Send = %v, %v; want done", resp, err)
		}
		_ = conv.Close()
		b.StartTimer()
	}
	b.StopTimer()
	if got := calls.Load(); got != int64(b.N) {
		b.Fatalf("tool ran %d times over %d sends", got, b.N)
	}
}
