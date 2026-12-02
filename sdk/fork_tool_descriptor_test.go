package sdk

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// toolResultRecorder is a caller-tool provider that keeps the content of the
// tool result it is handed back, which is what the model would see.
type toolResultRecorder struct {
	*callerToolProvider
	mu      sync.Mutex
	content string
}

func (p *toolResultRecorder) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, pt providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == "tool" {
		p.mu.Lock()
		p.content = req.Messages[n-1].GetContent()
		p.mu.Unlock()
	}
	return p.callerToolProvider.PredictWithTools(ctx, req, pt, choice)
}

func (p *toolResultRecorder) toolContent() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.content
}

const forkOutputSchema = `{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"]}`

// forkOfConfiguredTool opens a conversation, replaces its lookup tool's
// descriptor in the registry with a fully configured one (as a host does with
// ToolRegistry().Register), and returns the parent, a fork of it, and the
// provider that records what the model is told.
func forkOfConfiguredTool(t *testing.T, timeoutMs int) (parent, fork *Conversation, prov *toolResultRecorder) {
	t.Helper()
	prov = &toolResultRecorder{callerToolProvider: newCallerToolProvider()}
	parent, err := Open(createTestPackFile(t, callerToolsPack), "chat",
		WithProvider(prov), WithSkipSchemaValidation())
	require.NoError(t, err)
	t.Cleanup(func() { _ = parent.Close() })
	base := parent.ToolRegistry().Get("lookup")
	require.NotNil(t, base)
	require.NoError(t, parent.ToolRegistry().Register(&tools.ToolDescriptor{
		Name:         base.Name,
		Description:  base.Description,
		InputSchema:  base.InputSchema,
		Mode:         base.Mode,
		Declaration:  base.Declaration,
		OutputSchema: json.RawMessage(forkOutputSchema),
		TimeoutMs:    timeoutMs,
		Labels:       map[string]string{"tier": "gold"},
		HTTPConfig: &tools.HTTPConfig{
			URL: "http://parent.invalid", Method: http.MethodPost,
			Headers: map[string]string{"X-Team": "a"}, Redact: []string{"secret"},
			Request: &tools.RequestMapping{QueryParams: []string{"who"}},
		},
		A2AConfig: &tools.A2AConfig{
			AgentURL: "http://agent.invalid", SkillID: "skill",
			Auth:        &tools.A2AAuthConfig{Scheme: "Bearer", Token: "tok"},
			Headers:     map[string]string{"X-Agent": "a"},
			SkillFilter: &tools.A2ASkillFilter{Allowlist: []string{"skill"}},
		},
		ExecConfig:   &tools.ExecConfig{Command: "run", Args: []string{"-x"}},
		ClientConfig: &tools.ClientConfig{Categories: []string{"gps"}},
	}))
	fork, err = parent.Fork()
	require.NoError(t, err)
	t.Cleanup(func() { _ = fork.Close() })
	return parent, fork, prov
}

// A fork holds a tool's result to the output schema the tool had in the parent.
func TestFork_ToolKeepsOutputSchema(t *testing.T) {
	_, fork, prov := forkOfConfiguredTool(t, 0)
	fork.OnToolCtx("lookup", func(context.Context, map[string]any) (any, error) {
		return map[string]any{"n": "not an integer"}, nil
	})

	_, err := fork.Send(context.Background(), "ada")
	require.NoError(t, err)
	assert.Contains(t, prov.toolContent(), "result validation failed")
}

// A fork stops a tool call at the timeout the tool had in the parent.
func TestFork_ToolKeepsTimeout(t *testing.T) {
	_, fork, prov := forkOfConfiguredTool(t, 50)
	fork.OnToolCtx("lookup", func(ctx context.Context, _ map[string]any) (any, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Second):
			return map[string]any{"n": 1}, nil
		}
	})

	start := time.Now()
	_, err := fork.Send(context.Background(), "ada")
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Contains(t, prov.toolContent(), "lookup exceeded 50ms")
}

// A fork's descriptor carries every setting the parent's has, as a copy:
// changing the fork's does not change the parent's.
func TestFork_ToolDescriptorIsFullCopy(t *testing.T) {
	parent, fork, _ := forkOfConfiguredTool(t, 750)

	want := parent.ToolRegistry().Get("lookup")
	got := fork.ToolRegistry().Get("lookup")
	require.NotNil(t, got)
	assert.NotSame(t, want, got)
	assert.Equal(t, want, got, "the fork keeps every field of the descriptor")
	assert.Equal(t, "tok", got.A2AConfig.Auth.Token, "a field the JSON codec skips is kept")

	got.HTTPConfig.URL = "http://fork.invalid"
	got.HTTPConfig.Headers["X-Team"] = "b"
	got.HTTPConfig.Redact[0] = "other"
	got.HTTPConfig.Request.QueryParams[0] = "whom"
	got.A2AConfig.Auth.Scheme = "Basic"
	got.A2AConfig.Headers["X-Agent"] = "b"
	got.A2AConfig.SkillFilter.Allowlist[0] = "other"
	got.ExecConfig.Args[0] = "-y"
	got.ClientConfig.Categories[0] = "camera"
	got.Labels["tier"] = "bronze"
	got.OutputSchema[0] = 'X'

	assert.Equal(t, "http://parent.invalid", want.HTTPConfig.URL)
	assert.Equal(t, "a", want.HTTPConfig.Headers["X-Team"])
	assert.Equal(t, []string{"secret"}, want.HTTPConfig.Redact)
	assert.Equal(t, []string{"who"}, want.HTTPConfig.Request.QueryParams)
	assert.Equal(t, "Bearer", want.A2AConfig.Auth.Scheme)
	assert.Equal(t, "a", want.A2AConfig.Headers["X-Agent"])
	assert.Equal(t, []string{"skill"}, want.A2AConfig.SkillFilter.Allowlist)
	assert.Equal(t, []string{"-x"}, want.ExecConfig.Args)
	assert.Equal(t, []string{"gps"}, want.ClientConfig.Categories)
	assert.Equal(t, "gold", want.Labels["tier"])
	assert.Equal(t, forkOutputSchema, string(want.OutputSchema))
}

// probeExecutor is a host executor for tools whose Mode is "probe".
type probeExecutor struct{ called atomic.Int32 }

func (e *probeExecutor) Name() string { return "probe" }

func (e *probeExecutor) Execute(
	_ context.Context, _ *tools.ToolDescriptor, _ json.RawMessage,
) (json.RawMessage, error) {
	e.called.Add(1)
	return json.RawMessage(`{"via":"probe"}`), nil
}

// A fork runs a tool on the executor the host registered, whether it went on
// the host's registry (WithToolRegistry) or on the conversation's.
func TestFork_RunsToolOnHostRegisteredExecutor(t *testing.T) {
	for name, onHostRegistry := range map[string]bool{"host registry": true, "conversation registry": false} {
		t.Run(name, func(t *testing.T) {
			exec := &probeExecutor{}
			prov := &toolResultRecorder{callerToolProvider: newCallerToolProvider()}
			opts := []Option{WithProvider(prov), WithSkipSchemaValidation()}
			if onHostRegistry {
				host := tools.NewRegistry()
				host.RegisterExecutor(exec)
				opts = append(opts, WithToolRegistry(host))
			}
			parent, err := Open(createTestPackFile(t, callerToolsPack), "chat", opts...)
			require.NoError(t, err)
			t.Cleanup(func() { _ = parent.Close() })
			if !onHostRegistry {
				parent.ToolRegistry().RegisterExecutor(exec)
			}
			require.NoError(t, parent.ToolRegistry().Register(&tools.ToolDescriptor{
				Name: "lookup", Description: "look up", Mode: "probe",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"who":{"type":"string"}}}`),
			}))

			fork, err := parent.Fork()
			require.NoError(t, err)
			t.Cleanup(func() { _ = fork.Close() })
			_, err = fork.Send(context.Background(), "ada")
			require.NoError(t, err)

			assert.Equal(t, int32(1), exec.called.Load())
			assert.JSONEq(t, `{"via":"probe"}`, prov.toolContent())
		})
	}
}

// forkOfHostRegistry opens a conversation over a host registry built with
// opts, and returns a fork of it and the provider that records the model's view.
func forkOfHostRegistry(t *testing.T, opts ...tools.RegistryOption) (fork *Conversation, prov *toolResultRecorder) {
	t.Helper()
	prov = &toolResultRecorder{callerToolProvider: newCallerToolProvider()}
	parent, err := Open(createTestPackFile(t, callerToolsPack), "chat",
		WithProvider(prov), WithSkipSchemaValidation(), WithToolRegistry(tools.NewRegistry(opts...)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = parent.Close() })
	require.NoError(t, parent.ToolRegistry().Register(&tools.ToolDescriptor{
		Name: "lookup", Description: "look up", Mode: "local",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"who":{"type":"string"}}}`),
	}))
	fork, err = parent.Fork()
	require.NoError(t, err)
	t.Cleanup(func() { _ = fork.Close() })
	return fork, prov
}

// A fork truncates a tool result at the size limit the host set on its registry.
func TestFork_KeepsHostMaxToolResultSize(t *testing.T) {
	fork, prov := forkOfHostRegistry(t, tools.WithMaxToolResultSize(20))
	fork.OnToolCtx("lookup", func(context.Context, map[string]any) (any, error) {
		return strings.Repeat("x", 500), nil
	})

	_, err := fork.Send(context.Background(), "ada")
	require.NoError(t, err)
	require.NotEmpty(t, prov.toolContent())
	assert.Less(t, len(prov.toolContent()), 200, "the fork must cut the result at the host's limit")
}

// A fork refuses calls beyond the rate limit the host set on its registry.
func TestFork_KeepsHostRateLimit(t *testing.T) {
	fork, prov := forkOfHostRegistry(t, tools.WithRateLimit(1))
	fork.OnToolCtx("lookup", func(context.Context, map[string]any) (any, error) {
		return map[string]any{"ok": true}, nil
	})

	_, err := fork.Send(context.Background(), "ada")
	require.NoError(t, err)
	assert.Contains(t, prov.toolContent(), "ok", "the first call is within the limit")
	_, err = fork.Send(context.Background(), "ada")
	require.NoError(t, err)
	assert.Contains(t, strings.ToLower(prov.toolContent()), "rate limit", "the second call is over it")
}

// A fork registers its own executors (local, client) on a registry that has
// none of the parent's yet, and adopts the parent's only for the names left:
// no executor of the fork replaces another, so nothing is logged about it.
func TestFork_ReplacesNoExecutor(t *testing.T) {
	exec := &probeExecutor{}
	parent, err := Open(createTestPackFile(t, callerToolsPack), "chat",
		WithProvider(newCallerToolProvider()), WithSkipSchemaValidation())
	require.NoError(t, err)
	t.Cleanup(func() { _ = parent.Close() })
	parent.ToolRegistry().RegisterExecutor(exec)
	logs := captureLogs(t)

	fork, err := parent.Fork()
	require.NoError(t, err)
	t.Cleanup(func() { _ = fork.Close() })

	assert.NotContains(t, logs.String(), "tool executor replaced")
	got, ok := fork.ToolRegistry().LookupExecutor("probe")
	require.True(t, ok, "the parent's host executor is adopted")
	assert.Same(t, exec, got)
	local, ok := fork.ToolRegistry().LookupExecutor("local")
	require.True(t, ok)
	parentLocal, _ := parent.ToolRegistry().LookupExecutor("local")
	assert.NotSame(t, parentLocal, local, "the fork runs its own handlers")
}
