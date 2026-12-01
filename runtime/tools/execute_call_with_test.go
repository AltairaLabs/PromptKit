package tools_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// echoExecutor returns the arguments it ran with, and records the tool
// definition it was given.
type echoExecutor struct {
	name string
	got  *tools.ToolDescriptor
	wait time.Duration
}

func (e *echoExecutor) Name() string { return e.name }

func (e *echoExecutor) Execute(
	ctx context.Context, d *tools.ToolDescriptor, args json.RawMessage,
) (json.RawMessage, error) {
	e.got = d
	if e.wait > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(e.wait):
		}
	}
	return args, nil
}

// narrowedTransition is workflow__transition as one state narrows it: only
// the events that state declares.
func narrowedTransition() *tools.ToolDescriptor {
	return &tools.ToolDescriptor{
		Name:        "workflow__transition",
		Description: "move on",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"event":{"type":"string","enum":["escalate"]}},` +
			`"required":["event"]}`),
	}
}

// The call is held to the definition it is given, not the registry's: an
// event the narrowed enum leaves out is invalid, one it holds runs on the
// given executor, which sees that definition.
func TestExecuteCallWith_ValidatesAgainstTheGivenDefinition(t *testing.T) {
	reg := tools.NewRegistry()
	wide := narrowedTransition()
	wide.InputSchema = json.RawMessage(`{"type":"object"}`)
	wide.Mode = "local"
	require.NoError(t, reg.Register(wide))
	exec := &echoExecutor{name: "session"}

	_, err := reg.ExecuteCallWith(context.Background(), narrowedTransition(), exec,
		tools.ToolCall{Name: "workflow__transition", Args: json.RawMessage(`{"event":"resolve"}`)}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "event")
	assert.Nil(t, exec.got, "an invalid call does not run")

	res, err := reg.ExecuteCallWith(context.Background(), narrowedTransition(), exec,
		tools.ToolCall{Name: "workflow__transition", Args: json.RawMessage(`{"event":"escalate"}`)}, nil)
	require.NoError(t, err)
	assert.Equal(t, tools.ToolStatusComplete, res.Status)
	assert.JSONEq(t, `{"event":"escalate"}`, string(res.Content))
	require.NotNil(t, exec.got)
	assert.Equal(t, narrowedTransition().InputSchema, exec.got.InputSchema)
}

// The registry's own limits apply: the tool's timeout and the rate limit,
// and the admission gate is asked before the executor runs.
func TestExecuteCallWith_KeepsTheRegistryLimits(t *testing.T) {
	reg := tools.NewRegistry(tools.WithRateLimit(1))
	slow := &tools.ToolDescriptor{Name: "slow", InputSchema: json.RawMessage(`{"type":"object"}`), TimeoutMs: 5}
	exec := &echoExecutor{name: "session", wait: time.Second}

	res, err := reg.ExecuteCallWith(context.Background(), slow, exec,
		tools.ToolCall{Name: "slow", Args: json.RawMessage(`{}`)}, nil)
	require.NoError(t, err)
	assert.Equal(t, tools.ToolStatusFailed, res.Status)
	assert.Contains(t, res.Error, "timed out")

	res, err = reg.ExecuteCallWith(context.Background(), slow, exec,
		tools.ToolCall{Name: "slow", Args: json.RawMessage(`{}`)}, nil)
	require.NoError(t, err)
	assert.Equal(t, tools.ToolStatusFailed, res.Status)
	assert.Contains(t, res.Error, "rate limit")

	refused := assert.AnError
	fresh := tools.NewRegistry()
	_, err = fresh.ExecuteCallWith(context.Background(), slow, &echoExecutor{name: "session"},
		tools.ToolCall{Name: "slow", Args: json.RawMessage(`{}`)}, func() error { return refused })
	assert.ErrorIs(t, err, refused)
}

// Without a definition or an executor there is nothing to run the call with.
func TestExecuteCallWith_NeedsADefinitionAndAnExecutor(t *testing.T) {
	reg := tools.NewRegistry()
	_, err := reg.ExecuteCallWith(context.Background(), nil, &echoExecutor{name: "x"},
		tools.ToolCall{Name: "t"}, nil)
	assert.EqualError(t, err, "tool t: no definition or executor to run it with")
	_, err = reg.ExecuteCallWith(context.Background(), narrowedTransition(), nil,
		tools.ToolCall{Name: "workflow__transition"}, nil)
	assert.EqualError(t, err, "tool workflow__transition: no definition or executor to run it with")
}

// Arguments that are not JSON are rejected before anything runs.
func TestExecuteCallWith_RejectsArgumentsThatAreNotJSON(t *testing.T) {
	reg := tools.NewRegistry()
	exec := &echoExecutor{name: "session"}
	d := &tools.ToolDescriptor{Name: "t", InputSchema: json.RawMessage(`{"type":"object"}`)}

	_, err := reg.ExecuteCallWith(context.Background(), d, exec,
		tools.ToolCall{Name: "t", Args: json.RawMessage(`not json`)}, nil)

	require.Error(t, err)
	assert.Nil(t, exec.got)
}

// String-encoded numbers are coerced toward the schema before the executor
// sees them.
func TestExecuteCallWith_CoercesArguments(t *testing.T) {
	reg := tools.NewRegistry()
	exec := &echoExecutor{name: "session"}
	d := &tools.ToolDescriptor{
		Name: "t", InputSchema: json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer"}}}`),
	}

	res, err := reg.ExecuteCallWith(context.Background(), d, exec,
		tools.ToolCall{Name: "t", Args: json.RawMessage(`{"n":"5"}`)}, nil)

	require.NoError(t, err)
	assert.JSONEq(t, `{"n":5}`, string(res.Content))
}

// A definition with no timeout of its own runs under the registry's default
// timeout, as a registered tool does, and the definition is not changed.
func TestExecuteCallWith_AppliesTheDefaultTimeout(t *testing.T) {
	reg := tools.NewRegistry(tools.WithDefaultTimeout(5))
	d := &tools.ToolDescriptor{Name: "slow", InputSchema: json.RawMessage(`{"type":"object"}`)}

	res, err := reg.ExecuteCallWith(context.Background(), d, &echoExecutor{name: "session", wait: time.Second},
		tools.ToolCall{Name: "slow", Args: json.RawMessage(`{}`)}, nil)

	require.NoError(t, err)
	assert.Equal(t, tools.ToolStatusFailed, res.Status)
	assert.Equal(t, "tool execution timed out: slow exceeded 5ms timeout", res.Error)
	assert.Equal(t, 0, d.TimeoutMs, "the caller's definition is not changed")
}
