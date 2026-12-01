package sdk

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// executorResultRecorder is a callerToolProvider that keeps the content of every
// tool result message it is sent.
type executorResultRecorder struct {
	*callerToolProvider
	mu      sync.Mutex
	results []string
}

func (p *executorResultRecorder) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, pt providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == "tool" {
		p.mu.Lock()
		p.results = append(p.results, req.Messages[n-1].GetContent())
		p.mu.Unlock()
	}
	return p.callerToolProvider.PredictWithTools(ctx, req, pt, choice)
}

func (p *executorResultRecorder) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.results...)
}

// openHTTPLookup opens the lookup pack with the tool configured as an HTTP
// tool at url, the way a host's descriptor configuration does. The tool stays
// in the pack's local mode, which routes its calls to the SDK's handlers.
func openHTTPLookup(t *testing.T, url string) (*Conversation, *executorResultRecorder) {
	t.Helper()
	prov := &executorResultRecorder{callerToolProvider: newCallerToolProvider()}
	conv, err := Open(createTestPackFile(t, callerToolsPack), "chat",
		WithProvider(prov), WithSkipSchemaValidation(),
		WithToolDescriptorOverride("lookup", func(d *tools.ToolDescriptor) {
			d.HTTPConfig = &tools.HTTPConfig{URL: url, Method: http.MethodPost}
		}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	return conv, prov
}

// An executor registered with OnToolExecutor runs against the descriptor the
// registry holds, so the HTTP executor reaches the configured endpoint.
func TestOnToolExecutor_HTTPExecutorReachesTheConfiguredEndpoint(t *testing.T) {
	var mu sync.Mutex
	var gotMethod, gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotMethod, gotPath, gotBody = r.Method, r.URL.Path, string(body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"found":"ada-record"}`))
	}))
	t.Cleanup(srv.Close)
	conv, prov := openHTTPLookup(t, srv.URL+"/lookup")
	conv.OnToolExecutor("lookup", tools.NewHTTPExecutor())

	_, err := conv.Send(context.Background(), "ada")
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, http.MethodPost, gotMethod)
	assert.Equal(t, "/lookup", gotPath)
	assert.JSONEq(t, `{"who":"ada"}`, gotBody)
	results := prov.seen()
	require.Len(t, results, 1)
	assert.JSONEq(t, `{"found":"ada-record"}`, results[0])
}

// descriptorRecorder is an executor that keeps the descriptor each entry point
// is given.
type descriptorRecorder struct {
	mu   sync.Mutex
	seen []*tools.ToolDescriptor
}

func (r *descriptorRecorder) descriptors() []*tools.ToolDescriptor {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*tools.ToolDescriptor(nil), r.seen...)
}

func (r *descriptorRecorder) Name() string { return "descriptor-recorder" }

func (r *descriptorRecorder) record(d *tools.ToolDescriptor) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, d)
}

func (r *descriptorRecorder) Execute(
	_ context.Context, d *tools.ToolDescriptor, _ json.RawMessage,
) (json.RawMessage, error) {
	r.record(d)
	return json.RawMessage(`{"ok":true}`), nil
}

// callRecorder is a descriptorRecorder that also takes the whole call.
type callRecorder struct{ descriptorRecorder }

func (r *callRecorder) ExecuteCall(
	_ context.Context, d *tools.ToolDescriptor, _ tools.ToolCall,
) (json.RawMessage, []types.ContentPart, error) {
	r.record(d)
	return json.RawMessage(`{"ok":true}`), nil, nil
}

// asyncRecorder is a descriptorRecorder whose calls may suspend.
type asyncRecorder struct{ descriptorRecorder }

func (r *asyncRecorder) ExecuteCallAsync(
	_ context.Context, d *tools.ToolDescriptor, _ tools.ToolCall,
) (*tools.ToolExecutionResult, error) {
	r.record(d)
	return &tools.ToolExecutionResult{Status: tools.ToolStatusComplete, Content: json.RawMessage(`{"ok":true}`)}, nil
}

// Every way a call reaches an executor registered with OnToolExecutor gives it
// the descriptor the registry holds, with the bindings the host configured.
func TestOnToolExecutor_EveryEntryPointGetsTheRegistryDescriptor(t *testing.T) {
	outputSchema := json.RawMessage(`{"type":"object"}`)
	cases := []struct {
		name string
		exec interface {
			tools.Executor
			descriptors() []*tools.ToolDescriptor
		}
	}{
		{"Execute", &descriptorRecorder{}},
		{"ExecuteCall", &callRecorder{}},
		{"ExecuteCallAsync", &asyncRecorder{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prov := &executorResultRecorder{callerToolProvider: newCallerToolProvider()}
			conv, err := Open(createTestPackFile(t, callerToolsPack), "chat",
				WithProvider(prov), WithSkipSchemaValidation(),
				WithToolDescriptorOverride("lookup", func(d *tools.ToolDescriptor) {
					d.TimeoutMs = 4321
					d.OutputSchema = outputSchema
					d.HTTPConfig = &tools.HTTPConfig{URL: "http://example.invalid/x", Method: http.MethodPut}
				}))
			require.NoError(t, err)
			t.Cleanup(func() { _ = conv.Close() })
			conv.OnToolExecutor("lookup", tc.exec)

			_, err = conv.Send(context.Background(), "ada")
			require.NoError(t, err)

			got := tc.exec.descriptors()
			require.Len(t, got, 1)
			d := got[0]
			assert.Equal(t, 4321, d.TimeoutMs)
			assert.JSONEq(t, string(outputSchema), string(d.OutputSchema))
			require.NotNil(t, d.HTTPConfig)
			assert.Equal(t, "http://example.invalid/x", d.HTTPConfig.URL)
			assert.Equal(t, http.MethodPut, d.HTTPConfig.Method)
			assert.Equal(t, "local", d.Mode)
			require.NotNil(t, d.Declaration)
			assert.Equal(t, "lookup", d.Declaration.Name)
		})
	}
}

// A tool registered on the conversation's registry but absent from the pack
// runs through OnToolExecutor with the registry's descriptor.
func TestOnToolExecutor_RegistryOnlyToolGetsTheRegistryDescriptor(t *testing.T) {
	prov := &executorResultRecorder{callerToolProvider: newCallerToolProvider()}
	conv, err := Open(createTestPackFile(t, callerToolsPack), "chat",
		WithProvider(prov), WithSkipSchemaValidation())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	require.NoError(t, conv.ToolRegistry().Register(&tools.ToolDescriptor{
		Name:        "host_only",
		Description: "registered by the host",
		InputSchema: json.RawMessage(`{"type":"object"}`),
		Mode:        "local",
		TimeoutMs:   777,
	}))
	rec := &descriptorRecorder{}
	conv.OnToolExecutor("host_only", rec)

	_, err = conv.ToolRegistry().Execute(context.Background(), "host_only", json.RawMessage(`{}`))
	require.NoError(t, err)

	got := rec.descriptors()
	require.Len(t, got, 1)
	assert.Equal(t, "host_only", got[0].Name)
	assert.Equal(t, "registered by the host", got[0].Description)
	assert.JSONEq(t, `{"type":"object"}`, string(got[0].InputSchema))
	assert.Equal(t, "local", got[0].Mode)
	assert.Equal(t, 777, got[0].TimeoutMs)
	assert.Nil(t, got[0].Declaration)
}
