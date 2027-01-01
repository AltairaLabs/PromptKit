package stage

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// recorded has the stage of a test record what happens.
func (tt *teamTest) recorded(t *testing.T, steps string) *CompositionRecorder {
	t.Helper()
	var comp composition.Composition
	require.NoError(t, json.Unmarshal([]byte(`{"version": 1, "steps": [`+steps+`]}`), &comp))
	rec := NewCompositionRecorder()
	tt.stage = NewCompositionStageWithRecorder("comp", &comp, tt.deps, rec)
	return rec
}

func teamsOf(rec *CompositionRecorder) map[string]TeamRecord {
	teams, _ := rec.CompositionMetadata()["composition_teams"].(map[string]TeamRecord)
	return teams
}

func TestTeam_IsRecorded(t *testing.T) {
	const gate = `, "gate": {"tool": "check", "args": {"a": "${candidate.answer}"},
		"pass": {"path": "${gate.output.left}", "op": "equals", "value": 0}}`
	steps := fmt.Sprintf(teamStep, gate)
	tt := newTeamTest(t, steps, `
      solve/lead-1:
        - tool_calls: [{name: team__add, arguments: {role: worker, tasks: [Look.]}}]
        - tool_calls: [{name: team__retire, arguments: {member: worker-1}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: network}}}]
      solve/worker-2:
        - tool_calls: [{name: search, arguments: {}}]
        - tool_calls:
            - {name: team__post, arguments: {type: fact, body: Full., cites: [{kind: call, id: worker-2/call-1}]}}
            - {name: team__post, arguments: {type: finding, body: It is done., cites: [{kind: post, id: lead-1/post-1}]}}
        - {type: text, content: Done.}
`, nil)
	tt.search.results = []string{`{"lines":3}`, `{"left":1}`, `{"left":0}`}
	rec := tt.recorded(t, steps)
	_, err := tt.run(t)
	require.NoError(t, err)
	got := teamsOf(rec)["solve"]
	assert.Equal(t, []TeamMemberRecord{
		{ID: "lead-1", Role: "lead"}, {ID: "worker-1", Role: "worker", Ended: team.MemberRetired},
		{ID: "worker-2", Role: "worker", AddedBy: "lead-1"},
	}, got.Members)
	assert.Equal(t, []TeamProposal{
		{Member: "lead-1", Output: json.RawMessage(`{"answer":"disk"}`), Gate: team.GateFailed, GateOutput: json.RawMessage(`{"left":1}`)},
		{Member: "lead-1", Output: json.RawMessage(`{"answer":"network"}`), Gate: team.GatePassed, GateOutput: json.RawMessage(`{"left":0}`)},
	}, got.Proposals)
	require.Len(t, got.Posts, 5, "with the notices")
	assert.Equal(t, team.TaskClaimed, got.Posts[0].Status, "nobody closed it")
	fact := got.Posts[3]
	assert.Equal(t, []string{"worker-2", "Full.", "worker-2/call-1"}, []string{fact.Author, fact.Body, fact.Cites[0].ID})
	assert.Equal(t, team.EndAccepted, got.End.Kind)
	assert.Equal(t, got, rec.Snapshot().Teams["solve"])
}

// A team that failed, or waits, has its record too.
func TestTeam_IsRecordedHoweverItEnds(t *testing.T) {
	steps := fmt.Sprintf(teamStep, "")
	tt := newTeamTest(t, steps, investigate, nil)
	tt.model.fails = "solve/lead-1"
	rec := tt.recorded(t, steps)
	_, err := tt.run(t)
	require.Error(t, err)
	got := teamsOf(rec)["solve"]
	assert.Equal(t, team.EndFailed, got.End.Kind)
	assert.Equal(t, team.MemberLost, got.Members[0].Ended)
	assert.Contains(t, got.Members[0].Reason, "the model is down")

	tt = newTeamTest(t, steps, heldSearch, holding("search"))
	rec = tt.recorded(t, steps)
	held, _ := tt.turn(t, nil, goMessage())
	assert.Nil(t, teamsOf(rec)["solve"].End, "it waits")
	_, _ = tt.turn(t, held, approved(held.ToolCalls[0].ID, "search", `{"lines":3}`))
	got = teamsOf(rec)["solve"]
	assert.Equal(t, team.EndAccepted, got.End.Kind)
	assert.Len(t, got.Members, 2)
	assert.Equal(t, "lead-1/post-1", got.Posts[0].ID, "from before the pause")
}

// Every event of a step's work says which step and member it is of.
func TestCompositionEventsSayWhoseTheyAre(t *testing.T) {
	bus := events.NewEventBus()
	defer bus.Close()
	seen := make(chan *events.Event, 500)
	bus.SubscribeAll(func(e *events.Event) { seen <- e })
	tt := newTeamTest(t, `{"id":"first","kind":"prompt","prompt_task":"lead","input":"hi"}, `+fmt.Sprintf(teamStep, ""),
		investigate+"      first: {type: text, content: Hello.}\n",
		func(d *CompositionExecutorDeps) { d.Emitter = events.NewEmitter(bus, "e", "s", "c") })
	_, err := tt.run(t)
	require.NoError(t, err)
	bus.Close()
	close(seen)
	by := map[types.CallMaker]map[events.EventType]int{}
	for e := range seen {
		if e.MadeBy != nil {
			if by[*e.MadeBy] == nil {
				by[*e.MadeBy] = map[events.EventType]int{}
			}
			by[*e.MadeBy][e.Type]++
		}
	}
	worker := by[types.CallMaker{Step: "solve", Member: "worker-1", Role: "worker"}]
	assert.Equal(t, 4, worker[events.EventProviderCallCompleted])
	assert.Equal(t, 4, worker[events.EventToolCallStarted])
	lead := by[types.CallMaker{Step: "solve", Member: "lead-1", Role: "lead"}]
	assert.Equal(t, 3, lead[events.EventProviderCallCompleted])
	assert.NotEmpty(t, by[types.CallMaker{Step: "first"}], "an ordinary step too")
}
