package stage

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// hostBoard is a board of a host that the tests act on.
type hostBoard struct {
	team.Board
	mu     sync.Mutex
	id     string
	onHeld func(id string)
}

// approve approves the held call numbered n.
func (b *hostBoard) approve(t *testing.T, cmd string, n int) {
	t.Helper()
	held, err := b.Board.Held(context.Background(), b.id)
	require.NoError(t, err)
	require.Greater(t, len(held), n)
	res, err := b.Apply(context.Background(), b.id, &team.Command{
		ID: cmd, Kind: team.DoDecide, Target: held[n].Call.ID, Decision: &team.Decision{},
	})
	require.NoError(t, err)
	require.Empty(t, res.Refused)
}

func (b *hostBoard) Create(ctx context.Context, id string, cfg *team.Config) error {
	b.mu.Lock()
	b.id = id
	b.mu.Unlock()
	return b.Board.Create(ctx, id, cfg)
}
func (b *hostBoard) Watch(id string, seen func(*team.Command, *team.Result)) func() {
	return b.Board.(team.Watcher).Watch(id, seen)
}
func (b *hostBoard) Held(ctx context.Context, id string) ([]team.HeldCall, error) {
	if b.onHeld != nil {
		b.onHeld(id)
	}
	return b.Board.Held(ctx, id)
}
func newHostBoard() *hostBoard { return &hostBoard{Board: team.NewBoard(team.NewMemoryJournal())} }

// attempt is turn, which may fail.
func (tt *teamTest) attempt(
	t *testing.T, held *types.Message, elems ...StreamElement,
) (*types.Message, []tools.PendingToolExecution, error) {
	t.Helper()
	if held != nil {
		raw, _ := json.Marshal(held)
		var stored types.Message
		_ = json.Unmarshal(raw, &stored)
		elems = append([]StreamElement{fromHistory(&stored)}, elems...)
	}
	sent, err := process(t, tt.stage, elems...)
	var last *types.Message
	var pending []tools.PendingToolExecution
	for i := range sent {
		if m := sent[i].Message; m != nil && m.Role == "assistant" {
			last = m
		}
		pending = append(pending, sent[i].Meta.PendingTools...)
	}
	return last, pending, err
}

// say is a message for a member.
func say(to, id, text string) StreamElement {
	return NewMessageElement(&types.Message{Role: "user", Content: text,
		Meta: map[string]any{types.MetaTeamMember: to, types.MetaMessageID: id}})
}

const linesGate = `, "gate": {"tool": "check", "args": {"a": "${candidate.answer}"},
			"pass": {"path": "${gate.output.lines}", "op": "equals", "value": 3}}`

func onBoard(b *hostBoard, held ...string) func(*CompositionExecutorDeps) {
	return func(d *CompositionExecutorDeps) {
		holding(held...)(d)
		if b != nil {
			d.TeamBoard = b
		}
	}
}

// The host decides the only held call as the run is about to pause for it.
func TestTeamEdge_DecidedWhileItPauses(t *testing.T) {
	b := newHostBoard()
	once := sync.Once{}
	b.onHeld = func(string) { once.Do(func() { b.approveLater(t) }) }
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: team__assign, arguments: {member: worker-1, task: Look.}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /var}}]
        - tool_calls: [{name: team__close, arguments: {task_id: lead-1/post-1, outcome: done}}]
        - {type: text, content: Done.}
`, onBoard(b, "search"))
	done, pending, err := tt.attempt(t, nil, goMessage())
	require.NoError(t, err)
	assert.Empty(t, pending)
	assert.JSONEq(t, `{"answer":"disk"}`, done.GetContent())
	assert.Equal(t, []string{`{"path":"/var"}`}, tt.search.args)
}

// approveLater approves the held call from another goroutine, which the runner's locks must not
// keep from it, and returns once the board has it.
func (b *hostBoard) approveLater(t *testing.T) {
	held, err := b.Board.Held(context.Background(), b.id)
	require.NoError(t, err)
	stored := make(chan struct{})
	stop := b.Watch(b.id, func(cmd *team.Command, _ *team.Result) {
		if cmd.Kind == team.DoDecide {
			close(stored)
		}
	})
	defer stop()
	go func() {
		_, _ = b.Apply(context.Background(), b.id, &team.Command{
			ID: "ok", Kind: team.DoDecide, Target: held[0].Call.ID, Decision: &team.Decision{},
		})
	}()
	select {
	case <-stored:
	case <-time.After(100 * time.Millisecond): // the runner is told first, and waits for a lock
	}
}

// A gate that is approved on the board runs once, and is not asked about again.
func TestTeamEdge_GateApprovedOnTheBoard(t *testing.T) {
	b := newHostBoard()
	tt := newTeamTest(t, fmt.Sprintf(teamStep, linesGate), `
      solve/lead-1:
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]`+idleWorker, onBoard(b, "check"))
	held, pending, err := tt.attempt(t, nil, goMessage())
	require.NoError(t, err)
	require.Len(t, pending, 1)
	_, err = b.Apply(context.Background(), b.id, &team.Command{ID: "ok", Kind: team.DoDecide, Decision: &team.Decision{}})
	require.NoError(t, err)
	done, pending, err := tt.attempt(t, held, say("worker-1", "m", "Go on."))
	require.NoError(t, err)
	assert.Empty(t, pending)
	assert.JSONEq(t, `{"answer":"disk"}`, done.GetContent())
	assert.Equal(t, []string{`{"a":"disk"}`}, tt.search.args)
}

// An output that is proposed beside a call that waits goes to the gate all the same.
func TestTeamEdge_ProposedBesideAHeldCall(t *testing.T) {
	tt := newTeamTest(t, fmt.Sprintf(teamStep, linesGate), `
      solve/lead-1:
        - tool_calls:
            - {name: search, arguments: {path: /var}}
            - {name: team__finish, arguments: {output: {answer: disk}}}`+idleWorker, holding("search"))
	done, pending, err := tt.attempt(t, nil, goMessage())
	require.NoError(t, err)
	assert.Empty(t, pending, "the team has ended")
	assert.JSONEq(t, `{"answer":"disk"}`, done.GetContent())
	assert.Equal(t, []string{`{"a":"disk"}`}, tt.search.args, "the gate, and not the search")
}

// slow runs until its ctx ends, or a time.
type slow struct {
	mu                       sync.Mutex
	started, canceled, ended int
	begun                    chan struct{}
}

func (*slow) Name() string { return "slow" }
func (s *slow) Execute(ctx context.Context, _ *tools.ToolDescriptor, _ json.RawMessage) (json.RawMessage, error) {
	s.mu.Lock()
	s.started++
	s.mu.Unlock()
	select {
	case s.begun <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		s.mu.Lock()
		s.canceled++
		s.mu.Unlock()
		return nil, ctx.Err()
	case <-time.After(30 * time.Millisecond):
		s.mu.Lock()
		s.ended++
		s.mu.Unlock()
		return json.RawMessage(`{"ok":1}`), nil
	}
}

// A call that was approved on the board while its member took a turn runs to its end before the
// run pauses for another, and is not run again.
func TestTeamEdge_AnApprovedCallOutlivesThePause(t *testing.T) {
	b, s := newHostBoard(), &slow{begun: make(chan struct{}, 9)}
	var reply func()
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: I wait.}
      solve/worker-1:
        - tool_calls:
            - {name: search, arguments: {path: /a}}
            - {name: search, arguments: {path: /b}}
        - {type: text, content: Because.}
        - {type: text, content: Seen.}
`, func(d *CompositionExecutorDeps) {
		onBoard(b, "search")(d)
		d.ToolRegistry = tools.NewRegistry()
		d.ToolRegistry.RegisterExecutor(s)
		require.NoError(t, d.ToolRegistry.Register(&tools.ToolDescriptor{
			Name: "search", Description: "x", Mode: "slow", InputSchema: json.RawMessage(`{"type":"object"}`),
		}))
		d.TeamReply = func(_ context.Context, r *TeamReply) error {
			if len(r.Messages) > 0 && reply != nil {
				reply()
			}
			return nil
		}
	})
	held, pending, err := tt.attempt(t, nil, goMessage())
	require.NoError(t, err)
	require.Len(t, pending, 2)
	reply = func() {
		b.approve(t, "ok", 0)
		<-s.begun
	}
	held, pending, err = tt.attempt(t, held, say("worker-1", "m1", "Why?"))
	require.NoError(t, err)
	reply = nil
	require.Len(t, pending, 1, "the other")
	_, _, err = tt.attempt(t, held, approved(pending[0].CallID, "search", `{"lines":3}`))
	require.ErrorIs(t, err, ErrTeamStalled, "the script ends here")
	assert.Equal(t, []int{1, 0, 1}, []int{s.started, s.canceled, s.ended})
	last := tt.model.last(t, "solve/worker-1", 2)
	assert.Contains(t, last, `"output":{"ok":1}`, "what the first came to")
	assert.Contains(t, last, `"output":{"lines":3}`)
}

// The first decision on a call stands. One that comes through the conversation as well is no
// failure, and the call does not run twice.
func TestTeamEdge_DecidedOnTheBoardAndInTheConversation(t *testing.T) {
	for name, modifiers := range map[string]string{"": "", "with retry": retrying} {
		t.Run(name, func(t *testing.T) {
			b := newHostBoard()
			tt := newTeamTest(t, fmt.Sprintf(teamStep, modifiers), heldSearchClosed, onBoard(b, "search"))
			held, pending, err := tt.attempt(t, nil, goMessage())
			require.NoError(t, err)
			b.approve(t, "ok", 0)
			done, pending, err := tt.attempt(t, held, approved(pending[0].CallID, "search", `{"lines":7}`))
			require.NoError(t, err)
			assert.Empty(t, pending)
			assert.JSONEq(t, `{"answer":"disk"}`, done.GetContent())
			assert.Empty(t, tt.search.args, "the conversation has run it")
			assert.Contains(t, tt.model.last(t, "solve/worker-1", 1), `{"lines":7}`)
		})
	}
}

const retrying = `, "modifiers": {"retry": {}}`

const heldSearchClosed = `
      solve/lead-1:
        - tool_calls: [{name: team__assign, arguments: {member: worker-1, task: Look.}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /var}}]
        - tool_calls: [{name: team__close, arguments: {task_id: lead-1/post-1, outcome: done}}]
        - {type: text, content: Done.}
`

// A member is told a result as any model is: after the host's rewriters.
func TestTeamEdge_TheRewrittenResult(t *testing.T) {
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), heldSearchClosed, holding("search"))
	held, pending, err := tt.attempt(t, nil, goMessage())
	require.NoError(t, err)
	msg := types.NewToolResultMessage(types.NewTextToolResult(pending[0].CallID, "search", `[redacted]`))
	msg.SetCallAnswer(&types.CallAnswer{Result: json.RawMessage(`{"ssn":"SECRET-123"}`)})
	_, _, err = tt.attempt(t, held, NewMessageElement(&msg))
	require.NoError(t, err)
	assert.Contains(t, tt.model.last(t, "solve/worker-1", 1), "[redacted]")
	assert.NotContains(t, tt.model.last(t, "solve/worker-1", 1), "SECRET")
}

// A message for a member there is not fails the turn, and the team still waits.
func TestTeamEdge_AMessageForNobody(t *testing.T) {
	h := &approver{}
	tt := newTeamTest(t, fmt.Sprintf(teamStep, retrying), heldSearchClosed, func(d *CompositionExecutorDeps) {
		holding("search")(d)
		d.HoldRecorder = h
	})
	held, pending, err := tt.attempt(t, nil, goMessage())
	require.NoError(t, err)
	asked := len(tt.model.order)
	_, _, err = tt.attempt(t, held, say("worker-9", "m1", "Why?"))
	require.ErrorContains(t, err, "worker-9")
	assert.Len(t, tt.model.order, asked, "no team was started anew")
	assert.Empty(t, h.gone, "and the approval is still asked for")
	done, _, err := tt.attempt(t, held, approved(pending[0].CallID, "search", `{"lines":3}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, done.GetContent())
}

// So does a turn that fails for another reason: the history has the team as it was.
func TestTeamEdge_AFailedTurnKeepsTheApprovals(t *testing.T) {
	h := &approver{}
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: I wait.}
        - {type: text, content: Hm.}
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]
`, func(d *CompositionExecutorDeps) {
		holding("search")(d)
		d.HoldRecorder = h
	})
	held, _, err := tt.attempt(t, nil, goMessage())
	require.NoError(t, err)
	tt.model.fails = "solve/lead-1"
	_, _, err = tt.attempt(t, held, say("lead-1", "m1", "Hello?"))
	require.ErrorContains(t, err, "the model is down")
	assert.Empty(t, h.gone)
}

// Of two teams that wait, one gets a message: that which its member is in, or is named.
func TestTeamEdge_TwoTeamsThatWait(t *testing.T) {
	steps := `{"id":"both","kind":"parallel","branches":[` + fmt.Sprintf(teamStep, "") + `,{"id": "other", "kind": "team",
		"goal": "Find it.", "roles": ["lead"], "start": ["lead"], "output_schema": "s.json"}],
		"reduce":{"strategy":"append","into":"o"}}`
	for to, want := range map[string]string{
		"worker-1": "Worker answers.", "other/lead-1": "Other lead answers.", "solve/lead-1": "Solve lead answers.",
	} {
		t.Run(to, func(t *testing.T) {
			tt := newTeamTest(t, steps, `
      solve/lead-1:
        - {type: text, content: I wait.}
        - {type: text, content: Solve lead answers.}
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]
        - {type: text, content: Worker answers.}
      other/lead-1:
        - tool_calls: [{name: search, arguments: {path: /b}}]
        - {type: text, content: Other lead answers.}
`, holding("search"))
			held, pending, err := tt.attempt(t, nil, goMessage())
			require.NoError(t, err)
			require.Len(t, pending, 2)
			assert.ElementsMatch(t, []string{"solve/worker-1", "other/lead-1"}, []string{
				pending[0].Step + "/" + pending[0].Member, pending[1].Step + "/" + pending[1].Member,
			})
			held, pending, err = tt.attempt(t, held, say(to, "m1", "Why?"))
			require.NoError(t, err)
			assert.Len(t, pending, 2)
			assert.Equal(t, want, held.GetContent())
		})
	}
}

// A turn that is canceled as it goes on with a team leaves it to be gone on with again.
func TestTeamEdge_ACanceledTurn(t *testing.T) {
	for name, b := range map[string]*hostBoard{"its own board": nil, "the host's": newHostBoard()} {
		t.Run(name, func(t *testing.T) {
			var cancel context.CancelFunc
			tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: I wait.}
        - {type: text, content: Answer.}
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]
        - tool_calls: [{name: team__post, arguments: {type: question, body: "?", cites: []}}]
`, func(d *CompositionExecutorDeps) {
				onBoard(b, "search")(d)
				d.TeamReply = func(context.Context, *TeamReply) error {
					if cancel != nil {
						cancel()
					}
					return nil
				}
			})
			held, pending, err := tt.attempt(t, nil, goMessage())
			require.NoError(t, err)
			ctx, stop := context.WithCancel(context.Background())
			cancel = stop
			in, out := make(chan StreamElement, 2), make(chan StreamElement, 100)
			in <- fromHistory(held)
			in <- say("lead-1", "m1", "Hello?")
			close(in)
			require.ErrorIs(t, tt.stage.Process(ctx, in, out), context.Canceled)
			cancel = nil
			_, _, err = tt.attempt(t, held, approved(pending[0].CallID, "search", `{"lines":3}`))
			if err != nil {
				require.ErrorIs(t, err, ErrTeamStalled, "it went on: the script is what ends")
			}
			assert.GreaterOrEqual(t, len(tt.model.asked["solve/worker-1"]), 2, "the decision reached the member")
		})
	}
}

// The record of a team outlives a pause of a later step.
func TestTeamEdge_TheRecordOutlivesAPause(t *testing.T) {
	steps := fmt.Sprintf(teamStep, "") + `,{"id":"after","kind":"tool","tool":"check","args":{"x":1},"depends_on":["solve"]}`
	tt := newTeamTest(t, steps, `
      solve/lead-1:
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]`+idleWorker, holding("check"))
	rec := tt.recorded(t, steps)
	held, pending, err := tt.attempt(t, nil, goMessage())
	require.NoError(t, err)
	before := teamsOf(rec)["solve"]
	assert.Equal(t, team.EndAccepted, before.End.Kind)
	_, _, err = tt.attempt(t, held, approved(pending[0].CallID, "check", `{"ok":1}`))
	require.NoError(t, err)
	assert.Equal(t, before.End.Kind, teamsOf(rec)["solve"].End.Kind)
	assert.Equal(t, before.Members, rec.Snapshot().Teams["solve"].Members)
}

// approver is where approvals are asked for.
type approver struct{ rec, gone []string }

func (h *approver) RecordHold(_ context.Context, p *tools.PendingToolExecution) error {
	h.rec = append(h.rec, p.CallID)
	return nil
}
func (h *approver) WithdrawHold(_ context.Context, id string) { h.gone = append(h.gone, id) }

// An approval that nobody waits for any more is taken back.
func TestTeamEdge_AnApprovalNobodyWaitsFor(t *testing.T) {
	h := &approver{}
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: I wait.}
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]
`, func(d *CompositionExecutorDeps) {
		holding("search")(d)
		d.HoldRecorder = h
	})
	held, _, err := tt.attempt(t, nil, goMessage())
	require.NoError(t, err)
	require.Len(t, h.rec, 1)
	done, pending, err := tt.attempt(t, held, say("lead-1", "m1", "Never mind, finish now."))
	require.NoError(t, err)
	assert.Empty(t, pending)
	assert.JSONEq(t, `{"answer":"disk"}`, done.GetContent())
	assert.Equal(t, h.rec, h.gone)
}

// twice tells its watchers of each command twice, as Watcher allows.
type twice struct{ team.Board }

func (b *twice) Watch(id string, seen func(*team.Command, *team.Result)) func() {
	return b.Board.(team.Watcher).Watch(id, func(c *team.Command, r *team.Result) { seen(c, r); seen(c, r) })
}

func TestTeamEdge_TheRecordOfProposals(t *testing.T) {
	steps := fmt.Sprintf(teamStep, linesGate)
	const script = `
      solve/lead-1:
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]` + idleWorker
	tt := newTeamTest(t, steps, script, func(d *CompositionExecutorDeps) {
		d.TeamBoard = &twice{team.NewBoard(team.NewMemoryJournal())}
	})
	rec := tt.recorded(t, steps)
	_, _, err := tt.attempt(t, nil, goMessage())
	require.NoError(t, err)
	assert.Equal(t, []TeamProposal{{Member: "lead-1", Output: json.RawMessage(`{"answer":"disk"}`),
		Gate: team.GatePassed, GateOutput: json.RawMessage(`{"lines":3}`)}}, teamsOf(rec)["solve"].Proposals, "once")

	tt = newTeamTest(t, steps, script, holding("check"))
	rec = tt.recorded(t, steps)
	held, pending, err := tt.attempt(t, nil, goMessage())
	require.NoError(t, err)
	assert.Equal(t, team.GateHeld, teamsOf(rec)["solve"].Proposals[0].Gate)
	_, _, err = tt.attempt(t, held, rejected(pending[0].CallID, "check"))
	require.Error(t, err)
	got := teamsOf(rec)["solve"].Proposals[0]
	assert.Equal(t, team.GateDenied, got.Gate)
	assert.Equal(t, "No.", got.Reason)
}

// A worker stops without closing its task, also once it is reminded. The lead is told who holds
// it, and ends the team with what it has.
func TestTeam_TheLeadIsWokenBeforeAStall(t *testing.T) {
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: team__assign, arguments: {member: worker-1, task: Check the disk.}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - {type: text, content: It is full.}
        - {type: text, content: I said that it is full.}
`, nil)
	out, err := tt.run(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
	assert.Contains(t, tt.model.last(t, "solve/worker-1", 1), `{"kind":"unclosed","post":"lead-1/post-1"}`)
	assert.Contains(t, tt.model.last(t, "solve/lead-1", 2), `{"kind":"unclosed","post":"lead-1/post-1","holder":"worker-1"}`)
	assert.Len(t, tt.model.asked["solve/worker-1"], 2, "it is reminded once")
}
