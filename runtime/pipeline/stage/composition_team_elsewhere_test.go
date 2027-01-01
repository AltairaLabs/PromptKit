package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// teamQueue is a teamhost.Host that keeps the members to run.
type teamQueue struct {
	team    *teamhost.Team
	queue   []team.Due
	stopped []string
	ended   int
	starts  int
	onStart func()
	err     error // of every method
}

func (h *teamQueue) Start(_ context.Context, t *teamhost.Team, due []team.Due) error {
	h.starts++
	if h.onStart != nil {
		h.onStart()
	}
	if h.team == nil {
		h.team = t
		h.queue = append(h.queue, due...)
	}
	return h.err
}

func (h *teamQueue) Wake(_ context.Context, _ string, due []team.Due) error {
	h.queue = append(h.queue, due...)
	return h.err
}

func (h *teamQueue) Stop(_ context.Context, _ string, members []team.Member) error {
	for _, m := range members {
		h.stopped = append(h.stopped, fmt.Sprintf("%s#%d", m.ID, m.Number))
	}
	return h.err
}

func (h *teamQueue) Ended(context.Context, string) error { h.ended++; return h.err }

// elsewhereTest is a team whose members h runs.
func elsewhereTest(
	t *testing.T, step, script string, change func(*CompositionExecutorDeps),
) (*teamTest, *teamQueue) {
	t.Helper()
	h := &teamQueue{}
	tt := newTeamTest(t, step, script, func(d *CompositionExecutorDeps) {
		d.TeamBoard, d.TeamConversations = team.NewBoard(team.NewMemoryJournal()), teamhost.NewMemoryConversations()
		d.TeamHost, d.PackDigest = h, "p1"
		if change != nil {
			change(d)
		}
	})
	return tt, h
}

// resume goes on with the run that the last reply pauses.
func (tt *teamTest) resume(t *testing.T) (string, error) {
	t.Helper()
	held := NewMessageElement(tt.reply)
	held.Meta.FromHistory = true
	sent, err := process(t, tt.stage, held, StreamElement{Meta: ElementMetadata{ResumeComposition: true}})
	if err != nil {
		return "", err
	}
	tt.reply = lastAssistant(sent)
	return tt.reply.GetContent(), nil
}

// work runs the members of the queue, and returns what the starts came to.
func (tt *teamTest) work(t *testing.T, h *teamQueue) []*TeamMemberResult {
	t.Helper()
	var ran []*TeamMemberResult
	for len(h.queue) > 0 {
		due := h.queue[0]
		h.queue = h.queue[1:]
		res, err := tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: h.team, Member: due})
		require.NoError(t, err)
		ran = append(ran, res)
	}
	return ran
}

func TestTeamElsewhere_RunsToItsEnd(t *testing.T) {
	recorder := NewCompositionRecorder()
	tt, h := elsewhereTest(t, fmt.Sprintf(teamStep, ""), investigate, nil)
	tt.stage = NewCompositionStageWithRecorder("comp", tt.stage.comp, tt.deps, recorder)
	_, err := tt.run(t)
	require.NoError(t, err)
	waiting := tt.reply.WaitingSteps()
	require.Len(t, waiting, 1)
	assert.Equal(t, h.team.Request.Key, waiting[0].Key)
	assert.Equal(t, "p1", h.team.Pack)
	assert.True(t, h.team.Request.Continues)
	assert.Empty(t, tt.model.order)
	assert.Equal(t, []team.Due{{Member: "lead-1", Role: "lead"}, {Member: "worker-1", Role: "worker"}}, h.queue)

	_, err = tt.resume(t)
	require.NoError(t, err)
	assert.Len(t, tt.reply.WaitingSteps(), 1)
	assert.Equal(t, 2, h.starts, "the host may have lost the first")

	ran := tt.work(t, h)
	assert.Equal(t, 1, h.ended)
	assert.Empty(t, h.stopped, "a member that ends the team comes to its own end")
	var cost float64
	var made []string
	for _, r := range ran {
		if !r.Started {
			continue // the lead was due twice, for a post and for the pause after it
		}
		cost += r.Cost.TotalCost
		for _, c := range r.ToolCalls {
			made = append(made, c.MadeBy.Member+" "+c.Name)
		}
	}
	assert.InDelta(t, 7*one.TotalCost, cost, 1e-9)
	assert.ElementsMatch(t, []string{"lead-1 team__post", "lead-1 team__wait", "worker-1 team__claim", "worker-1 search",
		"worker-1 team__post", "worker-1 team__post", "lead-1 team__finish"}, made)
	assert.Equal(t, team.MemberPaused, ran[0].Member.Status)
	assert.Nil(t, ran[0].End)
	require.NotNil(t, ran[len(ran)-1].End)

	out, err := tt.resume(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
	assert.Empty(t, tt.reply.WaitingSteps())
	record := recorder.Snapshot().Teams["solve"]
	assert.Len(t, record.Posts, 3, "the record comes from the board")
	assert.Equal(t, team.EndAccepted, record.End.Kind)
}

// What is no failure of the step leaves it waiting.
func TestTeamElsewhere_TheHostFails(t *testing.T) {
	tt, h := elsewhereTest(t, fmt.Sprintf(teamStep, ""), investigate, nil)
	h.err = errors.New("the queue is down")
	sent, err := process(t, tt.stage, NewMessageElement(&types.Message{Role: "user", Content: `{}`}))
	require.ErrorContains(t, err, "the queue is down")
	tt.reply = lastAssistant(sent)
	require.NotNil(t, tt.reply, "the run is kept")
	h.err = nil
	_, err = tt.resume(t)
	require.NoError(t, err)
	h.err = errors.New("the signals are lost")
	tt.work(t, h)
	h.err = nil
	out, err := tt.resume(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
}

func lastAssistant(sent []StreamElement) *types.Message {
	for i := len(sent) - 1; i >= 0; i-- {
		if m := sent[i].Message; m != nil && m.Role == "assistant" {
			return m
		}
	}
	return nil
}

// A host's own step executor sees the team as it does every step.
func TestTeamElsewhere_WithAStepExecutor(t *testing.T) {
	var seen []steps.Status
	tt, h := elsewhereTest(t, fmt.Sprintf(teamStep, ""), investigate, func(d *CompositionExecutorDeps) {
		d.StepExecutor = stepFunc(func(
			ctx context.Context, req *steps.Request, here func(context.Context) (*steps.Result, error),
		) (*steps.Result, error) {
			assert.True(t, req.Continues)
			res, err := here(ctx)
			if err == nil {
				seen = append(seen, res.Status)
			}
			return res, err
		})
	})
	_, err := tt.run(t)
	require.NoError(t, err)
	tt.work(t, h)
	out, err := tt.resume(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
	assert.Equal(t, []steps.Status{steps.StatusPending, steps.StatusComplete}, seen)
}

// teamsEach is a host that runs a foreach itself, and steps in process.
type teamsEach struct {
	stepFunc
	each func(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error)
}

func (h teamsEach) ExecuteForeach(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
	return h.each(ctx, req)
}

type stepFunc func(
	context.Context, *steps.Request, func(context.Context) (*steps.Result, error),
) (*steps.Result, error)

func (f stepFunc) ExecuteStep(
	ctx context.Context, req *steps.Request, here func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	return f(ctx, req, here)
}

// A member whose model fails is lost, which the board has. Losing the lead fails the step.
func TestTeamElsewhere_TheLeadIsLost(t *testing.T) {
	tt, h := elsewhereTest(t, fmt.Sprintf(teamStep, ""), investigate, nil)
	tt.model.fails = "solve/lead-1"
	_, err := tt.run(t)
	require.NoError(t, err)
	res, err := tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: h.team, Member: h.queue[0]})
	require.NoError(t, err, "the host has nothing to see to")
	assert.Equal(t, team.MemberLost, res.Member.Status)
	require.NotNil(t, res.End)
	assert.Equal(t, 1, h.ended)
	_, err = tt.resume(t)
	require.ErrorContains(t, err, "the model is down")
}

// The members that run are stopped when another ends the team.
func TestTeamElsewhere_TheOthersAreStopped(t *testing.T) {
	tt, h := elsewhereTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
`, nil)
	_, err := tt.run(t)
	require.NoError(t, err)
	_, err = tt.deps.TeamBoard.Apply(t.Context(), h.team.Request.Key, &team.Command{
		ID: "other", Kind: team.DoStart, Member: "worker-1"})
	require.NoError(t, err)
	_, err = tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: h.team, Member: h.queue[0]})
	require.NoError(t, err)
	assert.Equal(t, []string{"worker-1#1"}, h.stopped)
}

func TestTeamElsewhere_AJobThatIsRefused(t *testing.T) {
	tt, h := elsewhereTest(t, fmt.Sprintf(teamStep, ""), investigate, nil)
	_, err := tt.run(t)
	require.NoError(t, err)
	due := h.queue[0]
	other := *h.team
	other.Pack = "p2"
	_, err = tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: &other, Member: due})
	require.ErrorIs(t, err, teamhost.ErrPackChanged)
	other = *h.team
	other.Composition = "another"
	_, err = tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: &other, Member: due})
	require.ErrorIs(t, err, teamhost.ErrOtherComposition)
	assert.Equal(t, "comp", h.team.Composition)
	for _, job := range []*teamhost.Job{nil, {}, {Team: &teamhost.Team{}}, {Team: &teamhost.Team{Request: &steps.Request{}}}} {
		_, err = tt.stage.RunTeamMember(t.Context(), job)
		require.ErrorContains(t, err, "the job has no team")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = tt.stage.RunTeamMember(ctx, &teamhost.Job{Team: h.team, Member: due})
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "member lead-1")

	_, err = tt.deps.TeamBoard.Apply(t.Context(), h.team.Request.Key, &team.Command{
		ID: "end", Kind: team.DoEnd, End: &team.End{Kind: team.EndFailed, Reason: "enough"}})
	require.NoError(t, err)
	res, err := tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: h.team, Member: due})
	require.NoError(t, err)
	assert.False(t, res.Started)
	assert.Equal(t, "enough", res.End.Reason)
	_, err = tt.resume(t)
	require.ErrorContains(t, err, "enough")
}

// The board of an instance can be out of reach: the host learns it, and the member is not lost.
func TestTeamElsewhere_TheBoardIsOutOfReach(t *testing.T) {
	board := &dyingBoard{Board: team.NewBoard(team.NewMemoryJournal()), running: map[string]int{}}
	tt, h := elsewhereTest(t, fmt.Sprintf(teamStep, ""), investigate, func(d *CompositionExecutorDeps) { d.TeamBoard = board })
	_, err := tt.run(t)
	require.NoError(t, err)
	_ = board.die()
	_, err = tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: h.team, Member: h.queue[0]})
	require.ErrorIs(t, err, errDied)
	board.restart(t)
	tt.work(t, h)
	out, err := tt.resume(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
}

func TestTeamElsewhere_WhatItNeeds(t *testing.T) {
	tt, _ := elsewhereTest(t, fmt.Sprintf(teamStep, ""), investigate, func(d *CompositionExecutorDeps) { d.TeamConversations = nil })
	_, err := tt.run(t)
	require.ErrorContains(t, err, "TeamHost needs TeamConversations")
	tt, _ = elsewhereTest(t, fmt.Sprintf(teamStep, ""), investigate, func(d *CompositionExecutorDeps) { d.TeamBoard = nil })
	_, err = tt.run(t)
	require.ErrorContains(t, err, "needs a board of the host")
	tt = newTeamTest(t, fmt.Sprintf(teamStep, ""), investigate, nil)
	_, err = tt.stage.RunTeamMember(t.Context(), &teamhost.Job{})
	require.ErrorContains(t, err, "runs no members of teams")
}

// The members' calls are those of the run's caller and conversation, wherever they run, and the
// call that waits for a decision is on the board under the key it was asked about with.
func TestTeamElsewhere_CallsAreTheRuns(t *testing.T) {
	tt, h := elsewhereTest(t, fmt.Sprintf(teamStep, ""), investigate, func(d *CompositionExecutorDeps) {
		d.Caller, d.CallOrigin = types.Caller{ID: "u1"}, tools.CallOrigin{ConversationID: "conv-1"}
		d.ApprovalChecker = func(_ context.Context, _, name string, _ map[string]any) *tools.PendingToolInfo {
			if name == "search" {
				return &tools.PendingToolInfo{Reason: "ask"}
			}
			return nil
		}
	})
	_, err := tt.run(t)
	require.NoError(t, err)
	assert.Equal(t, "u1", h.team.Request.Caller.ID)
	assert.Equal(t, "conv-1", h.team.Request.Origin.ConversationID)
	tt.stage.deps.CallOrigin = tools.CallOrigin{ConversationID: "another"}
	tt.stage.deps.Caller = types.Caller{}
	tt.work(t, h)
	held, err := tt.deps.TeamBoard.Held(t.Context(), h.team.Request.Key)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, "search", held[0].Call.Tool)
	assert.NotEmpty(t, held[0].Call.CallKey)
	assert.Empty(t, tt.search.args)
	_, err = tt.resume(t)
	require.NoError(t, err)
	assert.Empty(t, tt.reply.ToolCalls, "the host decides it on the board")

	res, err := tt.deps.TeamBoard.Apply(t.Context(), h.team.Request.Key, &team.Command{
		ID: "yes", Kind: team.DoDecide, Target: held[0].Call.ID, Decision: &team.Decision{}})
	require.NoError(t, err)
	h.queue = append(h.queue, res.Wake...)
	tt.work(t, h)
	assert.Equal(t, []string{`{"path":"/var"}`}, tt.search.args)
}

// A step that times out ends its team. An end that came in time stands.
func TestTeamElsewhere_TimesOut(t *testing.T) {
	step := strings.Replace(fmt.Sprintf(teamStep, `, "modifiers": {"timeout": {"seconds": 60, "on_timeout": "late"}}`), "}}}}", "}}}", 1) +
		`, {"id": "late", "kind": "tool", "tool": "check", "args": {}}`
	for name, endFirst := range map[string]bool{"running": false, "ended": true} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			tt, h := elsewhereTest(t, step, investigate, func(d *CompositionExecutorDeps) { d.Now = func() time.Time { return now } })
			_, err := tt.run(t)
			require.NoError(t, err)
			if endFirst {
				tt.work(t, h)
			} else {
				_, err = tt.deps.TeamBoard.Apply(t.Context(), h.team.Request.Key, &team.Command{
					ID: "s", Kind: team.DoStart, Member: "lead-1"})
				require.NoError(t, err)
			}
			now = now.Add(time.Hour)
			_, err = tt.resume(t)
			require.NoError(t, err)
			end, err := tt.deps.TeamBoard.Ended(t.Context(), h.team.Request.Key)
			require.NoError(t, err)
			if endFirst {
				assert.Equal(t, team.EndAccepted, end.Kind)
				assert.Len(t, tt.search.args, 1, "the worker's own, and not the step for when it is late")
				return
			}
			assert.Equal(t, &team.End{Kind: team.EndCanceled, Reason: engine.ErrStepTimedOut.Error()}, end)
			assert.Equal(t, []string{"lead-1#1"}, h.stopped)
			assert.Len(t, tt.search.args, 1, "the step for when it is late")
		})
	}
}

const timedTeam = `{"id": "solve", "kind": "team", "goal": "Find the fault.", "roles": ["lead", "worker"],
	"start": ["lead", "worker"], "output_schema": "s.json", "modifiers": {"timeout": {"seconds": 60, "on_timeout": "late"}}},
	{"id": "late", "kind": "tool", "tool": "check", "args": {}}`

// However the step comes to time out, its team is ended.
func TestTeamElsewhere_ATimedOutTeamIsEnded(t *testing.T) {
	endOf := func(t *testing.T, tt *teamTest, h *teamQueue) team.EndKind {
		t.Helper()
		end, err := tt.deps.TeamBoard.Ended(t.Context(), h.team.Request.Key)
		require.NoError(t, err)
		require.NotNil(t, end)
		return end.Kind
	}
	t.Run("the host is slow to start it", func(t *testing.T) {
		now := time.Now()
		tt, h := elsewhereTest(t, timedTeam, investigate, func(d *CompositionExecutorDeps) { d.Now = func() time.Time { return now } })
		h.onStart = func() { now = now.Add(time.Hour) }
		_, err := tt.run(t)
		require.NoError(t, err)
		assert.Equal(t, team.EndCanceled, endOf(t, tt, h))
		assert.Len(t, tt.search.args, 1, "the step for when it is late")
	})
	t.Run("an executor answers for itself once it is late", func(t *testing.T) {
		now := time.Now()
		tt, h := elsewhereTest(t, timedTeam, investigate, func(d *CompositionExecutorDeps) {
			d.Now = func() time.Time { return now }
			d.StepExecutor = stepFunc(func(
				ctx context.Context, req *steps.Request, here func(context.Context) (*steps.Result, error),
			) (*steps.Result, error) {
				if !req.Deadline.IsZero() && now.After(req.Deadline) {
					return &steps.Result{Status: steps.StatusPending}, nil
				}
				return here(ctx)
			})
		})
		_, err := tt.run(t)
		require.NoError(t, err)
		now = now.Add(time.Hour)
		_, err = tt.resume(t)
		require.NoError(t, err)
		assert.Equal(t, team.EndCanceled, endOf(t, tt, h))
		assert.Len(t, tt.search.args, 1, "the step for when it is late")
	})
}

// A team that the board could not end as its step timed out is ended when the run is next gone
// on with.
func TestTeamElsewhere_TheEndIsTriedAgain(t *testing.T) {
	run := &compositionRun{ID: "r", Overdue: []string{"solve#1"}}
	board := &dyingBoard{Board: team.NewBoard(team.NewMemoryJournal()), running: map[string]int{}}
	require.NoError(t, board.Create(t.Context(), "r/solve#1", &team.Config{
		Roles: []team.Role{{Name: "lead"}}, Start: []string{"lead"}, MaxMembers: 1}))
	deps := &CompositionExecutorDeps{TeamBoard: board, TeamHost: &teamQueue{}}
	_ = board.die()
	run.endOverdue(t.Context(), deps)
	assert.Equal(t, []string{"solve#1"}, run.Overdue)
	board.dead = false
	run.endOverdue(t.Context(), deps)
	assert.Empty(t, run.Overdue)
	end, err := board.Ended(t.Context(), "r/solve#1")
	require.NoError(t, err)
	assert.Equal(t, team.EndCanceled, end.Kind)
}

// A host that runs a foreach itself cannot give a team to a worker: it gives the item to Run,
// which hands the team over.
func TestTeamElsewhere_InAHostsForeach(t *testing.T) {
	each := `{"id": "all", "kind": "foreach", "items": "${input.items}", "as": "it", "reduce": {"strategy": "append", "into": "r"}, "step": ` +
		strings.Replace(fmt.Sprintf(teamStep, ""), `"id": "solve", `, "", 1) + `}`
	tt, h := elsewhereTest(t, each, investigate, func(d *CompositionExecutorDeps) {
		d.StepExecutor = teamsEach{stepFunc: func(
			ctx context.Context, _ *steps.Request, here func(context.Context) (*steps.Result, error),
		) (*steps.Result, error) {
			return here(ctx)
		}, each: func(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
			_, err := req.Requests(0, 1)
			require.ErrorIs(t, err, steps.ErrUseRun)
			return req.Run(ctx, 0)
		}}
	})
	_, err := tt.run(t)
	require.NoError(t, err)
	require.NotNil(t, h.team)
	assert.Equal(t, "all[0]", h.team.Request.StepID)
	assert.Len(t, h.queue, 2)
}

// What is told to a member's model has no key of the host's.
func TestTeamElsewhere_TheKeyIsTheHosts(t *testing.T) {
	m := &teamMember{}
	var news teamNews
	e := team.Event{Kind: team.EventUnknown, Call: &team.Call{ID: "w-1/call-1", Tool: "x", CallKey: "secret", Status: team.CallUnknown}}
	_, err := m.take(t.Context(), &e, &news)
	require.NoError(t, err)
	raw, _ := json.Marshal(news)
	assert.NotContains(t, string(raw), "secret")
	assert.Equal(t, "secret", e.Call.CallKey, "the board's stays as it is")
}
