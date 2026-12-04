package core

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
)

func TestNewTurnState_ReturnsZeroValuedStruct(t *testing.T) {
	state := NewTurnState()
	if assert.NotNil(t, state) {
		assert.Nil(t, state.Template)
		assert.Empty(t, state.AllowedTools)
		assert.Empty(t, state.Validators)
		assert.Empty(t, state.Variables)
		assert.Empty(t, state.SystemPrompt)
		assert.Empty(t, state.ConversationID)
		assert.Empty(t, state.UserID)
	}
}

// TestTurnState_FieldsArePerTurn pins the architectural intent — TurnState
// fields persist across element processing within a Turn. A producer stage
// writes once; consumer stages observe the write on subsequent reads.
//
// (This test exercises the struct shape, not pipeline goroutine sync;
// concurrency invariants are tested through TestContract_TemplateStage
// which exercises the real pipeline at history sizes from 0 to 2000.)
func TestTurnState_FieldsArePerTurn(t *testing.T) {
	state := NewTurnState()

	state.Template = &prompt.Template{RawTemplate: "you are {{role}}"}
	state.AllowedTools = []string{"search", "memory__remember"}
	state.Validators = []prompt.ValidatorConfig{{Type: "content_filter"}}
	state.Variables = map[string]string{"role": "assistant"}
	state.SystemPrompt = "you are assistant"
	state.ConversationID = "conv-1"
	state.UserID = "user-1"

	assert.Equal(t, "you are {{role}}", state.Template.RawTemplate)
	assert.ElementsMatch(t, []string{"search", "memory__remember"}, state.AllowedTools)
	assert.Len(t, state.Validators, 1)
	assert.Equal(t, "assistant", state.Variables["role"])
	assert.Equal(t, "you are assistant", state.SystemPrompt)
	assert.Equal(t, "conv-1", state.ConversationID)
	assert.Equal(t, "user-1", state.UserID)
}

func TestElementMetadata_FromHistoryDefaultsFalse(t *testing.T) {
	var m ElementMetadata
	assert.False(t, m.FromHistory)

	m.FromHistory = true
	assert.True(t, m.FromHistory)
}

func TestTurnState_BeginTurnClearsTheRenderCache(t *testing.T) {
	state := NewTurnState()
	state.SystemPrompt = "rendered for the previous turn"

	state.BeginTurn()

	assert.Empty(t, state.SystemPrompt,
		"a stale SystemPrompt makes TemplateStage skip the render and reuse last turn's prompt")
}

func TestTurnState_BeginTurnKeepsTurnInvariants(t *testing.T) {
	state := NewTurnState()
	state.Template = &prompt.Template{RawTemplate: "hello {{name}}"}
	state.AllowedTools = []string{"search"}
	state.SetTurnIndex(3)

	state.BeginTurn()

	assert.NotNil(t, state.Template, "the assembled template is reloaded per turn, not discarded here")
	assert.Equal(t, []string{"search"}, state.AllowedTools)
	assert.Equal(t, 3, state.TurnIndex(), "turn numbering is owned by the load stage")
}

func TestTurnState_BeginTurnOnNilIsSafe(t *testing.T) {
	var state *TurnState
	assert.NotPanics(t, func() { state.BeginTurn() })
}

func TestTurnState_BeginTurnClearsTheVariables(t *testing.T) {
	state := NewTurnState()
	state.Variables = map[string]string{"topic": "from the previous send"}

	state.BeginTurn()

	assert.Empty(t, state.Variables, "a previous turn's per-send variable must not reach this turn")
}

func TestTurnState_TurnIndexAdvancesFromWhatWasSet(t *testing.T) {
	state := NewTurnState()
	assert.Equal(t, 0, state.TurnIndex(), "no turn established")
	state.SetTurnIndex(4)
	assert.Equal(t, 4, state.TurnIndex())
	assert.Equal(t, 5, state.AdvanceTurn())
	assert.Equal(t, 5, state.TurnIndex())
}

func TestTurnState_SessionTurnsCountCompletedSessionTurns(t *testing.T) {
	state := NewTurnState()
	assert.Equal(t, 0, state.SessionTurns())
	CompleteSessionTurn(state)
	CompleteSessionTurn(state)
	assert.Equal(t, 2, state.SessionTurns())
}

func TestTurnState_CallerTurnReportsTheLatestSet(t *testing.T) {
	state := NewTurnState()
	_, ok := state.CallerTurn()
	assert.False(t, ok, "no duplex turn has completed")

	SetCallerTurn(state, 0)
	index, ok := state.CallerTurn()
	assert.True(t, ok, "caller turn 0 is a turn, not none")
	assert.Equal(t, 0, index)

	SetCallerTurn(state, 3)
	index, ok = state.CallerTurn()
	assert.True(t, ok)
	assert.Equal(t, 3, index)
}

func TestTurnState_NilIsSafe(t *testing.T) {
	var state *TurnState
	assert.Equal(t, 0, state.TurnIndex())
	assert.Equal(t, 0, state.AdvanceTurn())
	assert.Equal(t, 0, state.SessionTurns())
	_, ok := state.CallerTurn()
	assert.False(t, ok)
	assert.NotPanics(t, func() {
		state.SetTurnIndex(1)
		CompleteSessionTurn(state)
		SetCallerTurn(state, 1)
	})
}

// RoundSystemPrompt replaces the suffix the render ended with by what its
// source returns now, keeps what a stage appended after the render, and
// leaves a prompt that is not the render (a workflow state's) as it is.
func TestRoundSystemPrompt_ReplacesTheRenderedSuffix(t *testing.T) {
	current := "A"
	ts := NewTurnState()
	SetSystemPromptSuffix(ts, "base\n\nA", "A", func() string { return current })

	assert.Equal(t, "base\n\nA+tail", RoundSystemPrompt(ts, "base\n\nA+tail"), "an unchanged suffix")
	current = "B"
	assert.Equal(t, "base\n\nB+tail", RoundSystemPrompt(ts, "base\n\nA+tail"), "a changed suffix keeps the tail")
	current = ""
	assert.Equal(t, "base+tail", RoundSystemPrompt(ts, "base\n\nA+tail"), "an emptied suffix")
	assert.Equal(t, "state\n\nA", RoundSystemPrompt(ts, "state\n\nA"), "a prompt that is not the render")

	SetSystemPromptSuffix(ts, "", "", nil)
	assert.Equal(t, "base\n\nA", RoundSystemPrompt(ts, "base\n\nA"), "after the record is cleared")
}
