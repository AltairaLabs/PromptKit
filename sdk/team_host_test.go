package sdk

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// teamInstances is a teamhost.Host with a queue: each job is taken off it by an instance that is
// opened for it, and has nothing of those before.
type teamInstances struct {
	t     *testing.T
	pack  string
	name  string // of the composition
	board team.Board
	store teamhost.Conversations
	open  func(opts ...Option) []Option // what each instance has besides

	started []byte // the team, as it was given to Start the first time
	id      string
	queue   []team.Due
	stopped []team.Member
	ended   int
	ran     []*stage.TeamMemberResult
	deaf    bool // the signals are lost
}

func (h *teamInstances) Start(_ context.Context, t *teamhost.Team, due []team.Due) error {
	if h.started == nil {
		raw, err := json.Marshal(t)
		require.NoError(h.t, err)
		h.started, h.id = raw, t.Request.Key
	}
	h.queue = append(h.queue, due...)
	return nil
}

func (h *teamInstances) Wake(_ context.Context, id string, due []team.Due) error {
	assert.Equal(h.t, h.id, id)
	if h.deaf {
		return context.DeadlineExceeded
	}
	h.queue = append(h.queue, due...)
	return nil
}

func (h *teamInstances) Stop(_ context.Context, id string, members []team.Member) error {
	assert.Equal(h.t, h.id, id)
	h.stopped = append(h.stopped, members...)
	return nil
}

func (h *teamInstances) Ended(_ context.Context, id string) error {
	assert.Equal(h.t, h.id, id)
	if h.deaf {
		return context.DeadlineExceeded
	}
	h.ended++
	return nil
}

func newTeamInstances(t *testing.T, packJSON string, opts func(...Option) []Option) *teamInstances {
	t.Helper()
	dir := t.TempDir()
	h := &teamInstances{t: t, pack: filepath.Join(dir, "p.pack.json"), name: "c", open: opts,
		board: team.NewBoard(team.NewMemoryJournal()), store: teamhost.NewMemoryConversations()}
	require.NoError(t, os.WriteFile(h.pack, []byte(packJSON), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "out.json"), []byte(
		`{"type":"object","required":["answer"],"properties":{"answer":{"type":"string"}}}`), 0o600))
	return h
}

// instance opens a conversation on another instance: it shares the board and the store.
func (h *teamInstances) instance(opts ...Option) *Conversation {
	h.t.Helper()
	all := append(h.open(), WithTeam(h.board, WithTeamConversations(h.store), WithTeamHost(h)))
	conv, err := OpenComposition(h.pack, h.name, append(all, opts...)...)
	require.NoError(h.t, err)
	h.t.Cleanup(func() { _ = conv.Close() })
	return conv
}

func (h *teamInstances) job(due team.Due) *teamhost.Job {
	h.t.Helper()
	var t teamhost.Team
	require.NoError(h.t, json.Unmarshal(h.started, &t))
	return &teamhost.Job{Team: &t, Member: due}
}

// work runs jobs until none is left.
func (h *teamInstances) work() {
	h.t.Helper()
	for range 50 {
		if len(h.queue) == 0 {
			return
		}
		due := h.queue[0]
		h.queue = h.queue[1:]
		res, err := h.instance().RunTeamMember(h.t.Context(), h.job(due))
		require.NoError(h.t, err)
		h.ran = append(h.ran, res)
	}
	h.t.Fatal("the team does not end")
}

func (h *teamInstances) tell(cmd *team.Command) *team.Result {
	h.t.Helper()
	res, err := h.board.Apply(h.t.Context(), h.id, cmd)
	require.NoError(h.t, err)
	require.Empty(h.t, res.Refused)
	h.queue = append(h.queue, membersDue(res)...)
	return res
}

func membersDue(res *team.Result) (due []team.Due) {
	for _, d := range res.Wake {
		if d.Member != "" {
			due = append(due, d)
		}
	}
	return due
}

func lookingTeam() *teamScripts {
	return newTeamScripts(map[string][]mock.Turn{
		"solve/lead-1": {
			does("team__assign", map[string]any{"member": "worker-1", "task": "Look."}), does("team__wait", nil),
			does("team__finish", map[string]any{"output": map[string]any{"answer": "seen"}}),
		},
		"solve/worker-1": {
			does("look", nil),
			does("team__close", map[string]any{"task_id": "lead-1/post-1", "outcome": "done"}), {Content: "Done."},
		},
	})
}

// Each start of each member runs on an instance of its own, and the step's holds no process.
func TestTeamHost_MembersRunAnywhere(t *testing.T) {
	model, looked := lookingTeam(), 0
	packJSON := strings.Replace(teamPack, `"system_template": "You work."`,
		`"system_template": "You work in {{place}}.", "variables": [{"name": "place", "type": "string", "required": true}]`, 1)
	h := newTeamInstances(t, packJSON, func(...Option) []Option { return []Option{WithProvider(model)} })
	look := func(conv *Conversation) *Conversation {
		conv.OnTool("look", func(map[string]any) (any, error) { looked++; return "a disk", nil })
		return conv
	}
	conv := h.instance(WithVariables(map[string]string{"place": "Leeds"}))
	resp, err := conv.Send(t.Context(), `{"goal":"Find it."}`)
	require.NoError(t, err)
	require.Len(t, resp.PendingSteps(), 1)
	assert.Equal(t, "solve", resp.PendingSteps()[0].StepID)
	assert.Equal(t, h.id, resp.PendingSteps()[0].Key)
	assert.Empty(t, model.asked, "no member runs where the step does")

	resp, err = conv.Resume(t.Context())
	require.NoError(t, err)
	require.Len(t, resp.PendingSteps(), 1, "the team has not ended")

	for len(h.queue) > 0 {
		due := h.queue[0]
		h.queue = h.queue[1:]
		for i := range 2 { // a job that comes twice runs once
			res, err := look(h.instance()).RunTeamMember(t.Context(), h.job(due))
			require.NoError(t, err)
			if i == 1 {
				assert.False(t, res.Started)
			} else {
				h.ran = append(h.ran, res)
			}
		}
	}
	assert.Equal(t, 1, looked)
	assert.Equal(t, 1, h.ended)
	assert.Len(t, model.asked["solve/lead-1"], 3)
	assert.Len(t, model.asked["solve/worker-1"], 3)
	assert.Contains(t, model.asked["solve/worker-1"][0].System, "You work in Leeds.", "the step's instance had it")
	last := h.ran[len(h.ran)-1]
	assert.Equal(t, "lead-1", last.Member.ID)
	require.NotNil(t, last.End)
	assert.Equal(t, team.EndAccepted, last.End.Kind)

	resp, err = conv.Resume(t.Context())
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"seen"}`, string(resp.CompositionOutput()))
	assert.Empty(t, resp.PendingSteps())
}

// The signals only save time: with all of them lost, the board says what is due.
func TestTeamHost_LostSignals(t *testing.T) {
	model := lookingTeam()
	h := newTeamInstances(t, teamPack, func(...Option) []Option { return []Option{WithProvider(model)} })
	conv := h.instance()
	_, err := conv.Send(t.Context(), `{"goal":"Find it."}`)
	require.NoError(t, err)
	h.deaf = true
	for range 10 {
		h.work()
		due, err := h.board.Due(t.Context(), h.id)
		require.NoError(t, err)
		h.queue = membersDue(&team.Result{Wake: due})
	}
	assert.Zero(t, h.ended)
	resp, err := conv.Resume(t.Context())
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"seen"}`, string(resp.CompositionOutput()))
}

func TestTeamHost_AnotherPackIsRefused(t *testing.T) {
	h := newTeamInstances(t, teamPack, func(...Option) []Option { return []Option{WithProvider(lookingTeam())} })
	_, err := h.instance().Send(t.Context(), `{"goal":"Find it."}`)
	require.NoError(t, err)
	h.pack = filepath.Join(filepath.Dir(h.pack), "next.pack.json")
	require.NoError(t, os.WriteFile(h.pack, []byte(strings.Replace(teamPack, "You lead.", "You lead well.", 1)), 0o600))
	_, err = h.instance().RunTeamMember(t.Context(), h.job(h.queue[0]))
	require.ErrorIs(t, err, teamhost.ErrPackChanged)
	due, err := h.board.Due(t.Context(), h.id)
	require.NoError(t, err)
	assert.Equal(t, h.queue, due, "the member is still due")
}

// An instance that was only slow finds its member started again elsewhere. It changes nothing
// any more: not on the board, nor in the member's conversation.
func TestTeamHost_ASlowInstance(t *testing.T) {
	model := lookingTeam()
	h := newTeamInstances(t, teamPack, func(...Option) []Option { return []Option{WithProvider(model)} })
	_, err := h.instance().Send(t.Context(), `{"goal":"Find it."}`)
	require.NoError(t, err)
	lead, worker := h.queue[0], team.Due{}
	h.queue = h.queue[1:]
	_, err = h.instance().RunTeamMember(t.Context(), h.job(lead)) // it gives the worker its task
	require.NoError(t, err)
	worker, h.queue = h.queue[0], nil

	slow, looks := h.instance(), 0
	slow.OnTool("look", func(map[string]any) (any, error) {
		looks++
		h.tell(&team.Command{ID: "gone", Kind: team.DoGone, Member: "worker-1", Number: 1})
		require.Len(t, h.queue, 1)
		model.turns["solve/worker-1"] = model.turns["solve/worker-1"][1:] // the other one closes the task
		model.asked["solve/worker-1"] = nil
		worker, h.queue = h.queue[0], nil
		res, err := h.instance().RunTeamMember(t.Context(), h.job(worker))
		require.NoError(t, err)
		assert.Equal(t, 2, res.Member.Number)
		return "a disk", nil
	})
	res, err := slow.RunTeamMember(t.Context(), h.job(worker))
	require.NoError(t, err, "it is over for this instance, and that is no failure")
	assert.True(t, res.Started)
	assert.Equal(t, 1, looks)
	c, err := h.store.Load(t.Context(), h.id, team.Member{ID: "worker-1", Number: 9})
	require.NoError(t, err)
	assert.Equal(t, "Done.", c.Transcript[len(c.Transcript)-1].GetContent(), "what the other one said")
	h.work()
	assert.Equal(t, 1, h.ended)
}

// An instance that is cut off says so, and another goes on where the member was.
func TestTeamHost_ACutOffInstance(t *testing.T) {
	model := lookingTeam()
	h := newTeamInstances(t, teamPack, func(...Option) []Option { return []Option{WithProvider(model)} })
	conv := h.instance()
	_, err := conv.Send(t.Context(), `{"goal":"Find it."}`)
	require.NoError(t, err)
	_, err = h.instance().RunTeamMember(t.Context(), h.job(h.queue[0]))
	require.NoError(t, err)
	worker := h.queue[1]
	h.queue = nil

	ctx, cut := context.WithCancel(t.Context())
	board := h.board
	gone := &lostTouch{Board: board, last: map[string]int{}}
	h.board = gone
	dying := h.instance()
	h.board = board
	dying.OnToolCtx("look", func(ctx context.Context, _ map[string]any) (any, error) {
		cut()
		gone.dead = true
		return nil, ctx.Err()
	})
	_, err = dying.RunTeamMember(ctx, h.job(worker))
	require.ErrorIs(t, err, context.Canceled)
	h.tell(&team.Command{ID: "gone", Kind: team.DoGone, Member: "worker-1", Number: 1})
	h.work()
	resp, err := conv.Resume(t.Context())
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"seen"}`, string(resp.CompositionOutput()))
	told := model.asked["solve/worker-1"][1]
	var all strings.Builder
	for i := range told.Messages {
		all.WriteString(told.Messages[i].GetContent())
	}
	assert.Contains(t, all.String(), `"unknown"`, "its call may have run")
}

// A gate that needs an approval is run once it has it by whichever instance is given the
// member, and once.
func TestTeamHost_AGateIsApproved(t *testing.T) {
	packJSON := strings.Replace(teamPack, `"output_schema": "out.json"`, `"output_schema": "out.json",
		"gate": {"tool": "check", "args": {"answer": "${candidate.answer}"},
		"pass": {"path": "${gate.output.ok}", "op": "equals", "value": true}}`, 1)
	packJSON = strings.Replace(packJSON, `"tools": {`, `"tools": {"check": {"name": "check", "description": "Check.",
		"parameters": {"type": "object", "properties": {"answer": {"type": "string"}}}}, `, 1)
	model, checked := newTeamScripts(map[string][]mock.Turn{
		"solve/lead-1":   {does("team__finish", map[string]any{"output": map[string]any{"answer": "seen"}})},
		"solve/worker-1": {{Content: "I wait."}},
	}), 0
	h := newTeamInstances(t, packJSON, func(...Option) []Option { return []Option{WithProvider(model)} })
	instance := func() *Conversation {
		conv := h.instance()
		conv.OnToolAsync("check", func(map[string]any) sdktools.PendingResult {
			return sdktools.PendingResult{Reason: "ask"}
		}, func(map[string]any) (any, error) { checked++; return map[string]any{"ok": true}, nil })
		return conv
	}
	conv := instance()
	_, err := conv.Send(t.Context(), `{"goal":"Find it."}`)
	require.NoError(t, err)
	for _, due := range h.queue {
		_, err = instance().RunTeamMember(t.Context(), h.job(due))
		require.NoError(t, err)
	}
	h.queue = nil
	held, err := h.board.Held(t.Context(), h.id)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.True(t, held[0].Gate)
	assert.Equal(t, "check", held[0].Call.Tool)
	assert.NotEmpty(t, held[0].Call.CallKey)
	assert.Zero(t, checked)
	resp, err := conv.Resume(t.Context())
	require.NoError(t, err)
	assert.Len(t, resp.PendingSteps(), 1)
	assert.Empty(t, resp.PendingTools(), "the host decides it on the board")

	h.tell(&team.Command{ID: "yes", Kind: team.DoDecide, Decision: &team.Decision{}})
	require.Len(t, h.queue, 1)
	for range 2 {
		_, err = instance().RunTeamMember(t.Context(), h.job(h.queue[0]))
		require.NoError(t, err)
	}
	assert.Equal(t, 1, checked)
	resp, err = conv.Resume(t.Context())
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"seen"}`, string(resp.CompositionOutput()))
}

// A call that is held is on the board with the key its approval was raised under.
func TestTeamHost_ACallIsApproved(t *testing.T) {
	model, ran := newTeamScripts(heldLook()), 0
	h := newTeamInstances(t, teamPack, func(...Option) []Option { return []Option{WithProvider(model)} })
	conv := h.instance()
	_, err := conv.Send(t.Context(), `{"goal":"Find it."}`)
	require.NoError(t, err)
	instance := func() *Conversation {
		conv := h.instance()
		conv.OnToolAsync("look", func(map[string]any) sdktools.PendingResult {
			return sdktools.PendingResult{Reason: "ask"}
		}, func(map[string]any) (any, error) { ran++; return "a disk", nil })
		return conv
	}
	work := func() {
		for len(h.queue) > 0 {
			due := h.queue[0]
			h.queue = h.queue[1:]
			_, err := instance().RunTeamMember(t.Context(), h.job(due))
			require.NoError(t, err)
		}
	}
	work()
	held, err := h.board.Held(t.Context(), h.id)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.NotEmpty(t, held[0].Call.CallKey)
	assert.Zero(t, ran)
	model.turns["solve/worker-1"] = model.turns["solve/worker-1"][1:]
	h.tell(&team.Command{ID: "yes", Kind: team.DoDecide, Target: held[0].Call.ID, Decision: &team.Decision{}})
	work()
	assert.Equal(t, 1, ran)
	for _, req := range model.asked["solve/worker-1"] {
		for i := range req.Messages {
			assert.NotContains(t, req.Messages[i].GetContent(), held[0].Call.CallKey, "the key is the host's")
		}
	}
	resp, err := conv.Resume(t.Context())
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"seen"}`, string(resp.CompositionOutput()))
}

// A team whose step times out is ended, and those that run are stopped.
func TestTeamHost_TheStepTimesOut(t *testing.T) {
	packJSON := strings.Replace(teamPack, `"output_schema": "out.json"`,
		`"output_schema": "out.json", "modifiers": {"timeout": {"seconds": 1, "on_timeout": "late"}}`, 1)
	packJSON = strings.Replace(packJSON, `"output": "solve"`, `"output": "late"`, 1)
	packJSON = strings.Replace(packJSON, `}]}}
}`, `}, {"id": "late", "kind": "tool", "tool": "look", "args": {}}]}}
}`, 1)
	h := newTeamInstances(t, packJSON, func(...Option) []Option { return []Option{WithProvider(lookingTeam())} })
	conv := h.instance()
	conv.OnTool("look", func(map[string]any) (any, error) { return "too late", nil })
	_, err := conv.Send(t.Context(), `{"goal":"Find it."}`)
	require.NoError(t, err)
	job := h.job(h.queue[0])
	require.False(t, job.Team.Request.Deadline.IsZero())
	_, err = h.board.Apply(t.Context(), h.id, &team.Command{ID: "s", Kind: team.DoStart, Member: "lead-1"})
	require.NoError(t, err)
	time.Sleep(time.Until(job.Team.Request.Deadline) + 10*time.Millisecond)
	resp, err := conv.Resume(t.Context())
	require.NoError(t, err)
	assert.Contains(t, string(resp.CompositionOutput()), "too late")
	require.Len(t, h.stopped, 1)
	assert.Equal(t, "lead-1", h.stopped[0].ID)
	end, err := h.board.Ended(t.Context(), h.id)
	require.NoError(t, err)
	assert.Equal(t, team.EndCanceled, end.Kind)
	res, err := h.instance().RunTeamMember(t.Context(), h.job(h.queue[1]))
	require.NoError(t, err)
	assert.False(t, res.Started, "nobody starts after the end")
}

// A member asks an agent of the pack. Its instance dies as the agent works, and the member asks
// again on another, where the agent works from the start. What both cost is the member's.
func TestTeamHost_AMemberAsksAnAgent(t *testing.T) {
	mustEnd(t)
	model := teamAsksC()
	h := newTeamInstances(t, teamPack, func(...Option) []Option {
		return []Option{WithProvider(model), WithSkipSchemaValidation(), WithLocalAgents()}
	})
	h.pack, h.name = stepsWithAgents(t), "team"
	conv := h.instance()
	_, err := conv.Send(t.Context(), `{"q":"go"}`)
	require.NoError(t, err)
	first := h.queue[0]
	require.Equal(t, "a-1", first.Member)

	board := h.board
	gone := &lostTouch{Board: board, last: map[string]int{}}
	h.board = gone
	dying := h.instance()
	h.board = board
	ctx, cut := context.WithCancel(t.Context())
	conversationOf(dying.Agents()["c"]).OnToolCtx("refund", func(ctx context.Context, _ map[string]any) (any, error) {
		cut()
		gone.dead = true
		return nil, ctx.Err()
	})
	_, err = dying.RunTeamMember(ctx, h.job(first))
	require.Error(t, err)
	h.queue = nil
	h.tell(&team.Command{ID: "gone", Kind: team.DoGone, Member: "a-1", Number: 1})
	refunds := 0
	for len(h.queue) > 0 {
		due := h.queue[0]
		h.queue = h.queue[1:]
		on := h.instance()
		conversationOf(on.Agents()["c"]).OnTool("refund", func(map[string]any) (any, error) { refunds++; return "paid 7", nil })
		res, err := on.RunTeamMember(t.Context(), h.job(due))
		require.NoError(t, err)
		h.ran = append(h.ran, res)
	}
	assert.Equal(t, 1, refunds)
	require.NotEmpty(t, h.ran)
	require.NotNil(t, h.ran[0].Cost)
	assert.InDelta(t, 0.04, h.ran[0].Cost.TotalCost, 1e-9, "two calls of a, and two of c")
	resp, err := conv.Resume(t.Context())
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"paid"}`, string(resp.CompositionOutput()))
}

// An agent that needs an approval cannot wait inside a member that runs elsewhere: the member is
// told so, and nothing is left waiting.
func TestTeamHost_AnAgentCannotWait(t *testing.T) {
	mustEnd(t)
	var told []string
	asks := true
	model := newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
		switch {
		case nameIn(system) == "c":
			return "", refunds("7"), nil
		case asks:
			asks = false
			return "", []types.MessageToolCall{callAgent("1", "c", "go")}, nil
		}
		told = append(told, strings.Join(texts, "\n"))
		return "", []types.MessageToolCall{{ID: "f", Name: "team__finish", Args: []byte(`{"output":{"answer":"no"}}`)}}, nil
	})
	h := newTeamInstances(t, teamPack, func(...Option) []Option {
		return []Option{WithProvider(model), WithSkipSchemaValidation(), WithLocalAgents()}
	})
	h.pack, h.name = stepsWithAgents(t), "team"
	_, err := h.instance().Send(t.Context(), `{"q":"go"}`)
	require.NoError(t, err)
	var ran refunded
	on := h.instance()
	holdRefunds(on, &ran)
	_, err = on.RunTeamMember(t.Context(), h.job(h.queue[0]))
	require.NoError(t, err)
	require.Len(t, told, 1)
	assert.Contains(t, told[0], "agent c waits for an answer to a tool call, which its caller cannot pass on")
	assert.Empty(t, ran.ran())
	assert.Empty(t, on.agentExecutor().waiting.in)
	assert.Equal(t, 1, h.ended)
}

func TestTeamHost_Needs(t *testing.T) {
	err := WithTeam(team.NewBoard(team.NewMemoryJournal()), WithTeamHost(&teamInstances{}))(&config{})
	require.ErrorContains(t, err, "needs WithTeamConversations")
	err = WithTeam(team.NewBoard(team.NewMemoryJournal()), WithTeamLedger(teamhost.NewMemoryLedger()))(&config{})
	require.ErrorContains(t, err, "needs WithTeamHost")
	conv := openTeam(t, WithProvider(lookingTeam()))
	_, err = conv.RunTeamMember(t.Context(), &teamhost.Job{})
	require.ErrorContains(t, err, "runs no members of teams")
	require.NoError(t, conv.Close())
	_, err = conv.RunTeamMember(t.Context(), &teamhost.Job{})
	require.ErrorIs(t, err, ErrConversationClosed)
}
