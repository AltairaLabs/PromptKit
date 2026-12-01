package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// Artifacts belong to the state that declares them (#2953, decided
// 2026-12-01): workflow__set_artifact writes only the current state's own
// artifacts, and refuses another state's, naming the state it was called in.

func ownershipSpec() *Spec {
	return &Spec{
		Version: 2,
		Entry:   "triage",
		States: map[string]*State{
			"triage": {
				PromptTask: "t",
				OnEvent:    map[string]string{"Review": "review"},
				Artifacts:  map[string]*ArtifactDef{"summary": {Mode: strPtr(ArtifactModeAppend)}},
			},
			"review": {
				PromptTask: "t",
				OnEvent:    map[string]string{"Back": "triage"},
				Artifacts:  map[string]*ArtifactDef{"verdict": {}},
			},
		},
	}
}

func strPtr(s string) *string { return &s }

// ownershipSetup registers the workflow tools the way Arena does: the
// set_artifact descriptor with the union of every state's artifact names, so
// the registry's own enum check lets another state's artifact through and only
// the executor stands between the model and the write.
func ownershipSetup(t *testing.T) (*tools.Registry, *StateMachine) {
	t.Helper()
	spec := ownershipSpec()
	sm := NewStateMachine(spec)
	reg := tools.NewRegistry()
	reg.RegisterExecutor(NewArtifactExecutor(sm))
	RegisterArtifactTool(reg, spec)
	return reg, sm
}

func TestArtifactExecutor_RefusesAnotherStatesArtifact(t *testing.T) {
	reg, sm := ownershipSetup(t)

	res, err := reg.Execute(context.Background(), ArtifactToolName,
		json.RawMessage(`{"name":"verdict","value":"approved"}`))
	require.NoError(t, err)
	assert.Equal(t,
		`artifact "verdict" is not declared by the current state "triage" (it declares: summary): `+
			`a state writes only its own artifacts`,
		res.Error)
	assert.Empty(t, res.Result)
	assert.Nil(t, sm.Artifacts(), "a refused write stores nothing")
}

func TestArtifactExecutor_RefusalIsTyped(t *testing.T) {
	_, sm := ownershipSetup(t)
	_, err := NewArtifactExecutor(sm).Execute(context.Background(), nil,
		json.RawMessage(`{"name":"verdict","value":"approved"}`))
	assert.True(t, errors.Is(err, ErrArtifactNotDeclared), "got %v", err)
}

func TestArtifactExecutor_RefusesInAStateDeclaringNone(t *testing.T) {
	spec := ownershipSpec()
	spec.States["review"].Artifacts = nil
	sm := NewStateMachine(spec)
	_, err := sm.ProcessEvent("Review")
	require.NoError(t, err)

	_, err = NewArtifactExecutor(sm).Execute(context.Background(), nil,
		json.RawMessage(`{"name":"summary","value":"x"}`))
	require.Error(t, err)
	assert.Equal(t,
		`artifact "summary" is not declared by the current state "review" (it declares: none): `+
			`a state writes only its own artifacts`,
		err.Error())
	assert.Nil(t, sm.Artifacts())
}

// A state's own artifact still flows across visits: written in triage, kept
// through review, and appended to on the next triage visit under triage's
// declared mode.
func TestArtifactExecutor_OwnArtifactFlowsAcrossVisits(t *testing.T) {
	reg, sm := ownershipSetup(t)
	ctx := context.Background()

	res, err := reg.Execute(ctx, ArtifactToolName, json.RawMessage(`{"name":"summary","value":"first. "}`))
	require.NoError(t, err)
	require.Empty(t, res.Error)

	_, err = sm.ProcessEvent("Review")
	require.NoError(t, err)
	res, err = reg.Execute(ctx, ArtifactToolName, json.RawMessage(`{"name":"verdict","value":"ok"}`))
	require.NoError(t, err)
	require.Empty(t, res.Error)
	assert.Equal(t, map[string]string{"summary": "first. ", "verdict": "ok"}, sm.Artifacts())

	_, err = sm.ProcessEvent("Back")
	require.NoError(t, err)
	res, err = reg.Execute(ctx, ArtifactToolName, json.RawMessage(`{"name":"summary","value":"second."}`))
	require.NoError(t, err)
	require.Empty(t, res.Error)
	assert.JSONEq(t, `{"status":"artifact_set","artifact":"summary"}`, string(res.Result))
	assert.Equal(t, map[string]string{"summary": "first. second.", "verdict": "ok"}, sm.Artifacts())
}

// SetArtifact is the host's write path and is not restricted to the current
// state. With the cross-state mode lookup removed, a name the current state
// does not declare is written with the default mode, replace, even when
// another state declares it as append.
func TestStateMachine_SetArtifactUsesOnlyTheCurrentStatesMode(t *testing.T) {
	spec := ownershipSpec()
	sm := NewStateMachine(spec)
	_, err := sm.ProcessEvent("Review")
	require.NoError(t, err)

	sm.SetArtifact("summary", "a")
	sm.SetArtifact("summary", "b")
	assert.Equal(t, map[string]string{"summary": "b"}, sm.Artifacts(),
		"review does not declare summary, so triage's append mode does not apply")
}
