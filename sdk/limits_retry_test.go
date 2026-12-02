package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// retryPackJSON is a composition-entry workflow whose one tool step calls
// "flaky" with the given retry modifier.
func retryPackJSON(retry string) string {
	return strings.Replace(`{
	"schema_version": "2025.1",
	"id": "composition-retry-test",
	"version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {
		"_placeholder": {"id": "_placeholder", "name": "Placeholder", "version": "1.0.0", "system_template": "unused"}
	},
	"tools": {
		"flaky": {
			"description": "Fails its first calls.",
			"parameters": {"type": "object", "properties": {"value": {"type": "string"}}, "required": ["value"]}
		}
	},
	"workflow": {
		"version": 1, "entry": "compose",
		"states": {"compose": {"orchestration": "composition", "composition": "flow", "terminal": true}}
	},
	"compositions": {
		"flow": {
			"version": 1,
			"steps": [{"id": "a", "kind": "tool", "tool": "flaky", "args": {"value": "${input}"}, "modifiers": {"retry": RETRY}}],
			"output": "a"
		}
	}
}`, "RETRY", retry, 1)
}

// flakyToolExecutor fails the first fails calls of "flaky", then returns
// {"attempt": n}.
type flakyToolExecutor struct {
	mu    sync.Mutex
	fails int
	calls int
}

func (e *flakyToolExecutor) Name() string { return "local" }

func (e *flakyToolExecutor) Execute(
	_ context.Context, descriptor *tools.ToolDescriptor, _ json.RawMessage,
) (json.RawMessage, error) {
	if descriptor.Name != "flaky" {
		return nil, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	if e.calls <= e.fails {
		return nil, errors.New("flaky: not yet")
	}
	return json.Marshal(map[string]int{"attempt": e.calls})
}

// sendRetry opens the retry pack with opts, runs one turn whose step fails
// its first fails calls, and returns the reply, the error and the calls made.
func sendRetry(t *testing.T, retry string, fails int, opts ...Option) (string, int, error) {
	t.Helper()
	path := createTestPackFile(t, retryPackJSON(retry))
	opts = append([]Option{WithSkipSchemaValidation(), WithProvider(mock.NewProvider("mock", "m", false))}, opts...)
	wc, err := OpenWorkflow(path, opts...)
	require.NoError(t, err)
	defer wc.Close()
	exec := &flakyToolExecutor{fails: fails}
	wc.ActiveConversation().ToolRegistry().RegisterExecutor(exec)

	resp, err := wc.Send(context.Background(), "go")
	exec.mu.Lock()
	defer exec.mu.Unlock()
	if err != nil {
		return "", exec.calls, err
	}
	return resp.Text(), exec.calls, nil
}

// RFC 0020: `retry: {}` gets the runtime's 3 attempts; the reply is the
// third attempt's.
func TestLimitsRetry_EmptyRetryGetsThreeAttempts(t *testing.T) {
	text, calls, err := sendRetry(t, `{}`, 2)
	require.NoError(t, err)
	assert.JSONEq(t, `{"attempt": 3}`, text)
	assert.Equal(t, 3, calls)
}

// max_attempts is a deprecated pack cap: it limits nothing by default, and
// narrows the count under UsePackLimits.
func TestLimitsRetry_MaxAttemptsOnlyUnderUsePackLimits(t *testing.T) {
	text, calls, err := sendRetry(t, `{"max_attempts": 1}`, 2)
	require.NoError(t, err)
	assert.JSONEq(t, `{"attempt": 3}`, text)
	assert.Equal(t, 3, calls)

	_, calls, err = sendRetry(t, `{"max_attempts": 1}`, 2, WithLimits(Limits{UsePackLimits: true}))
	require.Error(t, err)
	assert.Equal(t, `stage 'flow' (transform) failed: composition "flow": step "a": tool "flaky": `+
		`tool reported failure: flaky: not yet`, err.Error())
	assert.Equal(t, 1, calls)
}

// WithLimits' RetryAttempts sets the count.
func TestLimitsRetry_WithLimitsSetsAttempts(t *testing.T) {
	_, calls, err := sendRetry(t, `{}`, 2, WithLimits(Limits{RetryAttempts: 2}))
	require.Error(t, err)
	assert.Equal(t, `stage 'flow' (transform) failed: composition "flow": step "a": tool "flaky": `+
		`tool reported failure: flaky: not yet`, err.Error())
	assert.Equal(t, 2, calls)
}
