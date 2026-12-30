package stage

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// repliesInTurn answers with its replies in turn, and keeps the last message of each
// request.
type repliesInTurn struct {
	*mock.Provider
	replies []string
	told    []string
}

func (*repliesInTurn) SupportsStreaming() bool { return false }

func (m *repliesInTurn) Predict(_ context.Context, req providers.PredictionRequest) (providers.PredictionResponse, error) {
	m.told = append(m.told, req.Messages[len(req.Messages)-1].GetContent())
	if len(m.told) > len(m.replies) {
		return providers.PredictionResponse{}, errors.New("asked once too often")
	}
	return providers.PredictionResponse{Content: m.replies[len(m.told)-1]}, nil
}

// checkTool says what its results say, in turn.
type checkTool struct {
	results []string // JSON, or "fails"
	args    []string
}

func (*checkTool) Name() string { return "checker" }

func (c *checkTool) Execute(_ context.Context, _ *tools.ToolDescriptor, args json.RawMessage) (json.RawMessage, error) {
	c.args = append(c.args, string(args))
	result := c.results[len(c.args)-1]
	if result == "fails" {
		return nil, errors.New("the checker broke")
	}
	return json.RawMessage(result), nil
}

func gatedStage(t *testing.T, model providers.Provider, check *checkTool, change func(*CompositionExecutorDeps)) *CompositionStage {
	t.Helper()
	prompts := prompt.NewRegistryWithRepository(newMockRepo())
	registerSimplePrompt(t, prompts, "p")
	reg := tools.NewRegistry()
	reg.RegisterExecutor(check)
	require.NoError(t, reg.Register(&tools.ToolDescriptor{Name: "check", Description: "c", Mode: "checker",
		InputSchema: json.RawMessage(`{"type":"object"}`), OutputSchema: json.RawMessage(`{}`)}))
	var comp composition.Composition
	require.NoError(t, json.Unmarshal([]byte(`{"version": 1, "steps": [{"id": "a", "kind": "agent", "prompt_task": "p", "input": "go",
		"output_schema": "s.json", "termination": {"gate": {"tool": "check", "args": {"n": "${candidate.n}"},
		"pass": {"path": "${gate.output.left}", "op": "equals", "value": 0}}}}]}`), &comp))
	deps := CompositionExecutorDeps{PromptRegistry: prompts, Provider: model, ToolRegistry: reg,
		SchemaResolver: func(string) (json.RawMessage, error) {
			return json.RawMessage(`{"type": "object", "required": ["n"], "properties": {"n": {"type": "number"}}}`), nil
		}}
	if change != nil {
		change(&deps)
	}
	return NewCompositionStage("comp", &comp, deps)
}

func goMessage() StreamElement {
	return NewMessageElement(&types.Message{Role: core.RoleUser, Content: `{}`})
}

func newReplies(replies ...string) *repliesInTurn {
	return &repliesInTurn{Provider: mock.NewProvider("m", "m", false), replies: replies}
}

func TestCompositionStage_ExitGate(t *testing.T) {
	const more = `{"gate":"check","passed":false,"output":{"left":2}}`
	for name, tt := range map[string]struct {
		replies, results []string
		change           func(*CompositionExecutorDeps)
		told, args       []string
		output, failed   string
	}{
		"passes": {replies: []string{`{"n":1}`}, results: []string{`{"left":0}`},
			told: []string{"go"}, args: []string{`{"n":1}`}, output: `{"n":1}`},
		"fails, then passes": {replies: []string{`{"n":1}`, `{"n":2}`}, results: []string{`{"left":2}`, `{"left":0}`},
			told: []string{"go", more}, args: []string{`{"n":1}`, `{"n":2}`}, output: `{"n":2}`},
		"its tool fails": {replies: []string{`{"n":1}`}, results: []string{"fails"},
			told: []string{"go"}, args: []string{`{"n":1}`}, failed: `exit gate: tool "check": `},
		"its value is missing": {replies: []string{`{"n":1}`}, results: []string{`{}`},
			told: []string{"go"}, args: []string{`{"n":1}`}, failed: "gate pass: there is no value at ${gate.output.left} to compare"},
		"another shape": {replies: []string{`text`},
			told: []string{"go"}, failed: "the exit gate cannot check a reply that does not conform to the step's output_schema"},
		"never passes": {replies: []string{`{"n":1}`, `{"n":2}`, `{"n":3}`}, results: []string{`{"left":3}`, `{"left":2}`},
			change: func(d *CompositionExecutorDeps) { d.Limits = limits.Limits{AgentStepMaxRounds: 2} },
			told:   []string{"go", `{"gate":"check","passed":false,"output":{"left":3}}`}, args: []string{`{"n":1}`, `{"n":2}`},
			failed: "max rounds (2) exceeded; the exit gate had not passed, and last said: " + more},
	} {
		t.Run(name, func(t *testing.T) {
			model, check := newReplies(tt.replies...), &checkTool{results: tt.results}
			sent, err := process(t, gatedStage(t, model, check, tt.change), goMessage())
			assert.Equal(t, tt.told, model.told)
			assert.Equal(t, tt.args, check.args)
			if tt.failed != "" {
				require.ErrorContains(t, err, tt.failed)
				assert.Equal(t, strings.Contains(tt.failed, "max rounds"), errors.Is(err, limits.ErrBudgetExhausted))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.output, sent[len(sent)-1].Message.Content)
		})
	}
}

// A gate's call that waits pauses the run with the reply it is to check. What it is
// answered decides whether the step ends, goes on or fails.
func TestCompositionStage_HeldExitGate(t *testing.T) {
	hold := func(d *CompositionExecutorDeps) {
		d.ApprovalGate = func(context.Context, string, string, map[string]any) (*tools.PendingToolInfo, error) {
			return &tools.PendingToolInfo{Reason: "r"}, nil
		}
	}
	for name, tt := range map[string]struct {
		answer       string
		rejected     bool
		told         []string // after the pause
		pauses, fail bool
	}{
		"passes":   {answer: `{"left":0}`},
		"fails":    {answer: `{"left":2}`, told: []string{`{"gate":"check","passed":false,"output":{"left":2}}`}, pauses: true},
		"rejected": {answer: "no", rejected: true, fail: true},
		"garbled":  {answer: `{}`, fail: true},
	} {
		t.Run(name, func(t *testing.T) {
			user := goMessage()
			sent, err := process(t, gatedStage(t, newReplies(`{"n":1}`), &checkTool{}, hold), user)
			require.NoError(t, err)
			held := sent[1].Message
			require.Len(t, held.ToolCalls, 1)
			assert.Equal(t, []string{held.ToolCalls[0].ID}, held.GateCalls())

			answer := types.NewToolResultMessage(types.NewTextToolResult(held.ToolCalls[0].ID, "check", tt.answer))
			answer.SetCallAnswer(&types.CallAnswer{Result: json.RawMessage(tt.answer), Rejected: tt.rejected})
			if tt.rejected {
				answer.SetCallAnswer(&types.CallAnswer{Rejected: true})
			}
			model := newReplies(`{"n":2}`)
			sent, err = process(t, gatedStage(t, model, &checkTool{}, hold),
				fromHistory(user.Message), fromHistory(held), NewMessageElement(&answer))
			assert.Equal(t, tt.told, model.told)
			if tt.fail {
				require.ErrorContains(t, err, `step "a": `)
				return
			}
			require.NoError(t, err)
			if tt.pauses {
				again := sent[len(sent)-2].Message // the calls it waits for follow it
				require.Len(t, again.ToolCalls, 1, "the next reply is checked too")
				assert.NotEqual(t, held.ToolCalls[0].ID, again.ToolCalls[0].ID)
				assert.JSONEq(t, `{"n":2}`, string(again.ToolCalls[0].Args))
				return
			}
			assert.Equal(t, `{"n":1}`, sent[len(sent)-1].Message.Content)
		})
	}
}

// A host's executor gets the gate, and is not believed about a step it ended without it.
func TestCompositionStage_ExitGateElsewhere(t *testing.T) {
	result := &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`{"n":1}`)}
	run := func() ([]StreamElement, error) {
		return process(t, gatedStage(t, newReplies(), &checkTool{}, func(d *CompositionExecutorDeps) {
			d.StepExecutor = &scriptedSteps{results: map[string]*steps.Result{"a#1": result}}
		}), goMessage())
	}
	_, err := run()
	require.ErrorIs(t, err, errGateNotRun)
	result.GatePassed = true
	sent, err := run()
	require.NoError(t, err)
	assert.Equal(t, `{"n":1}`, sent[len(sent)-1].Message.Content)
}
