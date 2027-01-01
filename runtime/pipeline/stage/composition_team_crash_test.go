package stage

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// mortal is a process whose board and store writes all fail once it is dead.
type mortal struct {
	team.Board
	store   teamhost.Conversations
	mu      sync.Mutex
	dead    bool
	id      string
	running map[string]int
	after   func(cmd *team.Command, res *team.Result) bool // true: dies, the command done
	noted   []*team.Result
	first   map[string]string // message by member, said as the team is made
}

func (p *mortal) Create(ctx context.Context, id string, cfg *team.Config) error {
	err := p.Board.Create(ctx, id, cfg)
	for member, msg := range p.first {
		if _, e := p.Board.Apply(ctx, id, &team.Command{ID: msg, Kind: team.DoMessage, Member: member, Message: json.RawMessage(`"Hi"`)}); e != nil && p.id == "" {
			return e
		}
	}
	return err
}

func newMortal() *mortal {
	return &mortal{Board: team.NewBoard(team.NewMemoryJournal()), store: teamhost.NewMemoryConversations(), running: map[string]int{}}
}

func (p *mortal) Apply(ctx context.Context, id string, cmd *team.Command) (*team.Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dead {
		return nil, errDied
	}
	res, err := p.Board.Apply(ctx, id, cmd)
	if err != nil {
		return nil, err
	}
	if p.id != id { // tools read it while the team runs
		p.id = id
	}
	p.noted = append(p.noted, res)
	switch {
	case cmd.Kind == team.DoStart && res.Number > 0:
		p.running[cmd.Member] = res.Number
	case cmd.Kind == team.DoPause && res.Delivery == nil:
		delete(p.running, cmd.Member)
	}
	if p.after != nil && p.after(cmd, res) {
		p.dead = true
		return nil, errDied
	}
	return res, nil
}

func (p *mortal) die() error { p.mu.Lock(); defer p.mu.Unlock(); p.dead = true; return errDied }

func (p *mortal) restart(t *testing.T) {
	p.dead, p.after = false, nil
	for id, n := range p.running {
		_, _ = p.Board.Apply(t.Context(), p.id, &team.Command{ID: fmt.Sprintf("gone-%s-%d", id, n), Kind: team.DoGone, Member: id, Number: n})
	}
	clear(p.running)
}

// startOf is the number of the start in which a member runs.
func (p *mortal) startOf(member string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running[member]
}

func (p *mortal) isDead() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.dead }

func (p *mortal) Load(ctx context.Context, id string, m team.Member) (*teamhost.Conversation, error) {
	if p.isDead() {
		return nil, errDied
	}
	return p.store.Load(ctx, id, m)
}
func (p *mortal) Save(ctx context.Context, id string, m team.Member, c *teamhost.Conversation) error {
	if p.isDead() {
		return errDied
	}
	return p.store.Save(ctx, id, m, c)
}

func (p *mortal) say(t *testing.T, member, id string) {
	res, err := p.Apply(context.Background(), p.id, &team.Command{ID: id, Kind: team.DoMessage, Member: member, Message: json.RawMessage(`"Hi?"`)})
	require.NoError(t, err)
	require.Empty(t, res.Refused)
}

type fnTool func(ctx context.Context, name string, args string) (json.RawMessage, error)

func (fnTool) Name() string { return "fn" }
func (f fnTool) Execute(ctx context.Context, d *tools.ToolDescriptor, a json.RawMessage) (json.RawMessage, error) {
	return f(ctx, d.Name, string(a))
}
func withFn(t *testing.T, d *CompositionExecutorDeps, f fnTool) {
	d.ToolRegistry = tools.NewRegistry()
	d.ToolRegistry.RegisterExecutor(f)
	for _, n := range []string{"search", "check"} {
		require.NoError(t, d.ToolRegistry.Register(&tools.ToolDescriptor{Name: n, Description: n, Mode: "fn", InputSchema: json.RawMessage(`{"type":"object"}`)}))
	}
}

const finishes = `
      solve/lead-1:
        - content: Here it is.
          tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
        - {type: text, content: Extra.}` + idleWorker

// A crash while the gate runs.
func TestTeamCrash_CrashDuringTheGate(t *testing.T) {
	p, n := newMortal(), 0
	tt := newTeamTest(t, fmt.Sprintf(teamStep, linesGate), finishes, func(d *CompositionExecutorDeps) {
		d.TeamBoard, d.TeamConversations = p, p
		withFn(t, d, func(context.Context, string, string) (json.RawMessage, error) {
			if n++; n == 1 {
				return nil, p.die()
			}
			return json.RawMessage(`{"lines":3}`), nil
		})
	})
	_, err := tt.runAs(t, "run-1")
	require.Error(t, err)
	p.restart(t)
	out, err := tt.runAs(t, "run-1")
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
	assert.Equal(t, 2, n)
}

// A crash while a call, or the gate, is held on the board.
func TestTeamCrash_CrashWhileHeld(t *testing.T) {
	for name, c := range map[string]struct{ gate, script, tool, member, args string }{
		"call": {"", investigate, "search", "worker-1", `{"path":"/var"}`},
		"gate": {linesGate, finishes, "check", "lead-1", `{"a":"disk"}`},
	} {
		t.Run(name, func(t *testing.T) {
			p := newMortal()
			tt := newTeamTest(t, fmt.Sprintf(teamStep, c.gate), c.script, func(d *CompositionExecutorDeps) {
				holding(c.tool)(d)
				d.TeamBoard, d.TeamConversations = p, p
			})
			p.after = func(cmd *team.Command, res *team.Result) bool {
				held, _ := p.Board.Held(context.Background(), p.id)
				return len(held) > 0 && cmd.Kind == team.DoPause
			}
			_, _, err := tt.attempt(t, nil, again())
			require.ErrorIs(t, err, errDied)
			p.restart(t)
			held, pending, err := tt.attempt(t, nil, again())
			require.NoError(t, err)
			require.Len(t, pending, 1)
			assert.Equal(t, c.tool, pending[0].ToolName)
			assert.Equal(t, "Someone has to approve this.", pending[0].PendingInfo.Message)
			assert.Equal(t, c.member, pending[0].Member)
			assert.JSONEq(t, c.args, string(pending[0].RawArgs))
			done, _, err := tt.attempt(t, held, approved(pending[0].CallID, c.tool, `{"lines":3}`))
			require.NoError(t, err)
			assert.JSONEq(t, `{"answer":"disk"}`, done.GetContent())
		})
	}
}

// A reply stored by start 1, start 2 cut off as it hands it over, and then the team has ended.
func TestTeamCrash_LastReplyOfAnOlderStart(t *testing.T) {
	p := newMortal()
	var replies []string
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: ""}
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - {type: text, content: Hello.}
`, func(d *CompositionExecutorDeps) {
		d.TeamBoard, d.TeamConversations = p, p
		d.Limits.TeamConcurrency = 1
		d.TeamReply = func(ctx context.Context, r *TeamReply) error {
			replies = append(replies, r.Member+":"+r.Text)
			if len(replies) <= 2 {
				return p.die()
			}
			return nil
		}
	})
	_, err := tt.runAs(t, "run-1") // start 1 of the worker stores its reply, dies
	require.ErrorIs(t, err, errDied)
	p.restart(t)
	_, err = tt.runAs(t, "run-1") // start 2 is handing it over, dies
	require.ErrorIs(t, err, errDied)
	p.restart(t)
	// the team ends before the worker starts again
	_, err = p.Board.Apply(t.Context(), p.id, &team.Command{ID: "x", Kind: team.DoEnd, End: &team.End{Kind: team.EndAccepted, Output: json.RawMessage(`{"answer":"disk"}`)}})
	require.NoError(t, err)
	for range 2 {
		out, err := tt.runAs(t, "run-1")
		require.NoError(t, err)
		assert.JSONEq(t, `{"answer":"disk"}`, out)
	}
	assert.Len(t, replies, 3)
}

// The same, with one crash, in one process: the lead finishes while start 2 hands over.
func TestTeamCrash_LastReplyCutOffByTheEnd(t *testing.T) {
	p := newMortal()
	var mu sync.Mutex
	var replies []string
	handing := make(chan struct{})
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]
        - tool_calls: [{name: search, arguments: {path: /a}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - {type: text, content: Hello.}
`, func(d *CompositionExecutorDeps) {
		d.TeamBoard, d.TeamConversations = p, p
		d.Limits.TeamConcurrency = 2
		withFn(t, d, func(ctx context.Context, _, _ string) (json.RawMessage, error) {
			select {
			case <-handing:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return json.RawMessage(`{}`), nil
		})
		d.TeamReply = func(ctx context.Context, r *TeamReply) error {
			mu.Lock()
			replies = append(replies, r.Member+":"+r.Text)
			n := len(replies)
			mu.Unlock()
			switch n {
			case 1:
				return p.die()
			case 2:
				close(handing)
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}
	})
	_, err := tt.runAs(t, "run-1")
	require.Error(t, err)
	p.restart(t)
	for range 2 {
		out, err := tt.runAs(t, "run-1")
		require.NoError(t, err)
		assert.JSONEq(t, `{"answer":"disk"}`, out)
	}
	assert.Equal(t, []string{"worker-1:Hello.", "worker-1:Hello.", "worker-1:Hello."}, replies)
}

// The reply of an added member that never posted.
func TestTeamCrash_LastReplyOfAnAddedMember(t *testing.T) {
	p := newMortal()
	var replies []TeamReply
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: team__add, arguments: {role: worker}}, {name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1: {type: text, content: ""}
      solve/worker-2: {type: text, content: Hello.}
`, func(d *CompositionExecutorDeps) {
		d.TeamBoard, d.TeamConversations = p, p
		d.TeamReply = func(_ context.Context, r *TeamReply) error {
			if replies = append(replies, *r); len(replies) == 1 {
				return p.die()
			}
			return nil
		}
	})
	first := true
	p.after = func(cmd *team.Command, res *team.Result) bool {
		if cmd.Kind == team.DoAdd && first {
			first = false
			_, err := p.Board.Apply(context.Background(), p.id, &team.Command{ID: "m1", Kind: team.DoMessage, Member: "worker-2", Message: json.RawMessage(`"Hi"`)})
			require.NoError(t, err)
		}
		return false
	}
	_, err := tt.runAs(t, "run-1")
	require.ErrorIs(t, err, errDied)
	require.Equal(t, []string{"m1"}, replies[0].Messages)
	p.restart(t)
	_, err = p.Board.Apply(t.Context(), p.id, &team.Command{ID: "m2", Kind: team.DoMessage, Member: "lead-1", Message: json.RawMessage(`"Finish"`)})
	require.NoError(t, err)
	out, err := tt.runAs(t, "run-1")
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
	n := 0
	for _, r := range replies {
		if r.Member == "worker-2" {
			n++
		}
	}
	assert.Equal(t, 2, n, "handed over again")
}

// A member given a message makes a call that is held, and then the team ends.
func TestTeamCrash_HeldMemberWithAMessageWhenTheTeamEnds(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprint("store ", on), func(t *testing.T) {
			p := newMortal()
			var replies []TeamReply
			tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: ""}
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]
`, func(d *CompositionExecutorDeps) {
				holding("search")(d)
				d.TeamBoard = p
				if on {
					d.TeamConversations = p
				}
				d.TeamReply = func(_ context.Context, r *TeamReply) error { replies = append(replies, *r); return nil }
			})
			p.after = func(cmd *team.Command, res *team.Result) bool {
				msg := func(id, to string) {
					r, err := p.Board.Apply(context.Background(), p.id, &team.Command{ID: id, Kind: team.DoMessage, Member: to, Message: json.RawMessage(`"Hi"`)})
					require.NoError(t, err)
					p.noted = append(p.noted, r)
				}
				if cmd.Kind == team.DoStart && cmd.Member == "lead-1" && res.Number == 1 {
					msg("m1", "worker-1")
				}
				if cmd.Kind == team.DoPause && cmd.Member == "worker-1" {
					msg("m2", "lead-1")
					res.Wake = append(res.Wake, team.Due{Member: "lead-1", Role: "lead", Number: 1})
				}
				return false
			}
			out, err := tt.runAs(t, "run-1")
			require.NoError(t, err)
			assert.JSONEq(t, `{"answer":"disk"}`, out)
			told := false
			for _, r := range replies {
				told = told || slices.Contains(r.Messages, "m1")
			}
			for _, r := range p.noted {
				told = told || slices.Contains(r.Unanswered, "m1")
			}
			assert.Len(t, tt.model.asked["solve/worker-1"], 1)
			assert.True(t, told, "m1 is neither answered nor in Unanswered")
		})
	}
}

// The option turned on between two pauses.
func TestTeamCrash_TurnedOnBetweenPauses(t *testing.T) {
	script := `
      solve/lead-1:
        - {type: text, content: I wait.}
        - {type: text, content: Still.}
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]
        - {type: text, content: Seen.}
`
	board := team.NewBoard(team.NewMemoryJournal())
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), script, func(d *CompositionExecutorDeps) {
		holding("search")(d)
		d.TeamBoard = board
	})
	held, pending, err := tt.attempt(t, nil, goMessage())
	require.NoError(t, err)
	require.Len(t, pending, 1)
	on := newTeamTest(t, fmt.Sprintf(teamStep, ""), script, func(d *CompositionExecutorDeps) {
		holding("search")(d)
		d.TeamBoard, d.TeamConversations = board, teamhost.NewMemoryConversations()
		d.Provider = tt.model
	})
	held, pending, err = on.attempt(t, held, say("lead-1", "m1", "Hello?"))
	require.NoError(t, err)
	require.Len(t, pending, 1)
	_, _, _ = on.attempt(t, held, approved(pending[0].CallID, "search", `{"lines":3}`))
	msgs := tt.model.asked["solve/worker-1"][1].Messages
	var calls int
	for i := range msgs {
		calls += len(msgs[i].ToolCalls)
	}
	assert.Equal(t, 1, calls, "the worker still knows the call it made: %d messages", len(msgs))
}

// The gate's proposal was decided by the host before the crash was over.
func TestTeamCrash_GateApprovedAfterACrash(t *testing.T) {
	p := newMortal()
	tt := newTeamTest(t, fmt.Sprintf(teamStep, linesGate), finishes, func(d *CompositionExecutorDeps) {
		holding("check")(d)
		d.TeamBoard, d.TeamConversations = p, p
	})
	p.after = func(cmd *team.Command, _ *team.Result) bool { return cmd.Kind == team.DoGate }
	_, err := tt.runAs(t, "run-1")
	require.ErrorIs(t, err, errDied)
	p.restart(t)
	_, err = p.Board.Apply(t.Context(), p.id, &team.Command{ID: "ok", Kind: team.DoDecide, Decision: &team.Decision{}})
	require.NoError(t, err)
	out, err := tt.runAs(t, "run-1")
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
}

// Without a store: the host reports a member gone that runs in this process.
func TestTeamCrash_GoneWhileItRuns(t *testing.T) {
	p := newMortal()
	var replies []TeamReply
	n := 0
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]
        - {type: text, content: Answer.}
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]`+idleWorker, func(d *CompositionExecutorDeps) {
		d.TeamBoard = p
		withFn(t, d, func(context.Context, string, string) (json.RawMessage, error) {
			if n++; n == 1 {
				p.say(t, "worker-1", "w")
				_, err := p.Apply(context.Background(), p.id, &team.Command{ID: "g", Kind: team.DoGone, Member: "lead-1", Number: 1})
				require.NoError(t, err)
			}
			return json.RawMessage(`{}`), nil
		})
		d.TeamReply = func(_ context.Context, r *TeamReply) error { replies = append(replies, *r); return nil }
	})
	p.first = map[string]string{"lead-1": "m0"}
	_, err := tt.runAs(t, "run-1")
	require.ErrorIs(t, err, ErrTeamStalled, "the script ends there")
	var answered []string
	for _, r := range replies {
		if r.Member == "lead-1" {
			answered = append(answered, r.Messages...)
		}
	}
	assert.Equal(t, []string{"m0"}, answered)
}

// What was said in the turn whose output went to the gate.
func TestTeamCrash_SaidWithAProposal(t *testing.T) {
	for _, when := range []string{"before the team ended", "after the team ended", "finish without gate"} {
		t.Run(when, func(t *testing.T) {
			p := newMortal()
			var replies []TeamReply
			n := 0
			gate := linesGate
			if when == "finish without gate" {
				gate = ""
			}
			tt := newTeamTest(t, fmt.Sprintf(teamStep, gate), finishes, func(d *CompositionExecutorDeps) {
				d.TeamBoard, d.TeamConversations = p, p
				if when == "before the team ended" {
					holding("check")(d)
				}
				withFn(t, d, func(context.Context, string, string) (json.RawMessage, error) {
					n++
					return json.RawMessage(`{"lines":3}`), nil
				})
				d.TeamReply = func(_ context.Context, r *TeamReply) error { replies = append(replies, *r); return nil }
			})
			p.after = func(cmd *team.Command, res *team.Result) bool {
				return when == "after the team ended" && cmd.Kind == team.DoGate || when == "finish without gate" && cmd.Kind == team.DoFinish
			}
			p.first = map[string]string{"lead-1": "m1"}
			msg := func() StreamElement {
				return NewMessageElement(&types.Message{Role: "user", Content: `{}`, Meta: map[string]any{types.MetaCompositionRunID: "run-1"}})
			}
			held, pending, err := tt.attempt(t, nil, msg())
			if when == "before the team ended" {
				require.NoError(t, err)
				require.Len(t, pending, 1)
				_, _, err = tt.attempt(t, held, approved(pending[0].CallID, "check", `{"lines":3}`))
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				p.restart(t)
				_, _, err = tt.attempt(t, nil, msg())
				require.NoError(t, err)
			}
			said, ans := false, false
			for _, r := range replies {
				said = said || r.Text == "Here it is."
				ans = ans || slices.Contains(r.Messages, "m1")
			}
			for _, r := range p.noted {
				ans = ans || slices.Contains(r.Unanswered, "m1")
			}
			// The board ends such a team before the model's turn is over: that text is lost.
			assert.Equal(t, when != "finish without gate", said, "the text is handed over")
			assert.True(t, ans, "m1 is answered or reported")
		})
	}
}

// A call approved on the board has run, and the process dies before its member's turn ended.
func TestTeamCrash_ApprovedCallThatRanThenCrash(t *testing.T) {
	p := newMortal()
	ran := 0
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: ""}
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]
        - {type: text, content: Lost.}
        - {type: text, content: Seen.}
`, func(d *CompositionExecutorDeps) {
		holding("search")(d)
		d.TeamBoard, d.TeamConversations = p, p
		withFn(t, d, func(context.Context, string, string) (json.RawMessage, error) {
			ran++
			return json.RawMessage(`{"lines":3}`), nil
		})
	})
	p.after = func(cmd *team.Command, res *team.Result) bool {
		if cmd.Kind == team.DoPause && cmd.Member == "worker-1" {
			r, err := p.Board.Apply(context.Background(), p.id, &team.Command{ID: "ok", Kind: team.DoDecide, Target: "worker-1/call-1", Decision: &team.Decision{}})
			require.NoError(t, err)
			res.Wake = append(res.Wake, r.Wake...)
		}
		return cmd.Kind == team.DoCalls && ran == 1 // it is logged as returned
	}
	_, err := tt.runAs(t, "run-1")
	require.ErrorIs(t, err, errDied)
	asked := len(tt.model.asked["solve/worker-1"])
	p.restart(t)
	_, err = tt.runAs(t, "run-1")
	require.Greater(t, len(tt.model.asked["solve/worker-1"]), asked, "the worker is told what became of its call")
}

// A crash in the middle of a turn, after a call that returned and a post.
func TestTeamCrash_CrashInATurn(t *testing.T) {
	p := newMortal()
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: First.}
        - tool_calls: [{name: search, arguments: {path: /a}}]
        - tool_calls: [{name: team__post, arguments: {type: question, body: My post, cites: []}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]`+idleWorker, func(d *CompositionExecutorDeps) {
		d.TeamBoard, d.TeamConversations = p, p
		n := 0
		d.TeamReply = func(_ context.Context, r *TeamReply) error {
			if n++; n == 1 {
				p.say(t, "lead-1", "m1")
			}
			return nil
		}
	})
	p.after = func(cmd *team.Command, res *team.Result) bool { return cmd.Kind == team.DoPost }
	_, err := tt.runAs(t, "run-1")
	require.Error(t, err)
	p.restart(t)
	_, err = tt.runAs(t, "run-1")
	require.NoError(t, err)
	last := tt.model.asked["solve/lead-1"][len(tt.model.asked["solve/lead-1"])-1].Messages
	var all string
	for _, m := range last {
		all += m.Role + ": " + m.GetContent() + "\n"
	}
	assert.Contains(t, all, "My post", "it is told what it has posted")
}

// Conversations that outlive the team's board would be of a team that no longer exists.
func TestTeamCrash_AStoreNeedsABoard(t *testing.T) {
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), investigate, func(d *CompositionExecutorDeps) {
		d.TeamConversations = teamhost.NewMemoryConversations()
	})
	_, err := tt.run(t)
	require.ErrorIs(t, err, errNoBoard)
	assert.Empty(t, tt.model.order)
}

// again is the input of a run that is sent once more under its ID.
func again() StreamElement {
	return NewMessageElement(&types.Message{Role: "user", Content: `{}`, Meta: map[string]any{types.MetaCompositionRunID: "run-1"}})
}

func holdAB(d *CompositionExecutorDeps) {
	d.ApprovalChecker = func(_ context.Context, _, _ string, args map[string]any) *tools.PendingToolInfo {
		if args["path"] == "/c" {
			return nil
		}
		return &tools.PendingToolInfo{Reason: "ask", Message: "m"}
	}
}

// seen is a mortal whose watchers are told of what the host does.
type seen struct{ *mortal }

func (s seen) Watch(id string, fn func(*team.Command, *team.Result)) func() {
	return s.Board.(team.Watcher).Watch(id, fn)
}

func approveOn(t *testing.T, p *mortal, id, call string) {
	res, err := p.Apply(context.Background(), p.id, &team.Command{ID: id, Kind: team.DoDecide, Target: call, Decision: &team.Decision{}})
	require.NoError(t, err)
	require.Empty(t, res.Refused)
}

// Approved while its member takes a turn; the process dies while, or after, the call runs.
func TestTeamCrash_CrashWithACallApprovedMidTurn(t *testing.T) {
	for _, when := range []string{"while it runs", "after it ran"} {
		t.Run(when, func(t *testing.T) {
			p, ran := newMortal(), 0
			done := make(chan struct{})
			var once sync.Once
			tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: ""}
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]
        - tool_calls: [{name: search, arguments: {path: /c}}]
        - {type: text, content: Told.}
        - {type: text, content: Told.}
`, func(d *CompositionExecutorDeps) {
				d.TeamBoard = seen{p}
				d.TeamConversations = p
				holdAB(d)
				withFn(t, d, func(ctx context.Context, name, args string) (json.RawMessage, error) {
					if args == `{"path":"/c"}` { // in the worker's second turn
						if ran > 0 {
							return json.RawMessage(`{}`), nil // the turn begins again
						}
						approveOn(t, p, "ok", "worker-1/call-1")
						<-done
						return nil, p.die()
					}
					ran++
					if when == "while it runs" {
						_ = p.die()
					}
					once.Do(func() { close(done) })
					return json.RawMessage(`{"lines":3}`), nil
				})
			})
			_, _, err := tt.attempt(t, nil, again())
			require.NoError(t, err)
			p.say(t, "worker-1", "m1")
			_, _, err = tt.attempt(t, nil, again())
			require.Error(t, err)
			p.restart(t)
			require.Equal(t, 1, ran)
			_, _, err = tt.attempt(t, nil, again())
			require.ErrorIs(t, err, ErrTeamStalled, "the script ends so")
			told := ""
			for _, msg := range tt.model.asked["solve/worker-1"][2].Messages {
				told += msg.GetContent()
			}
			assert.Contains(t, told, `{"id":"worker-1/call-1","tool":"search","status":"unknown"}`)
			assert.Equal(t, 1, strings.Count(told, "worker-1/call-1"), "it is told once: %s", told)
			assert.Equal(t, 1, ran)
		})
	}
}

// Two calls held; one approved mid turn, has run, the member is held for the other; crash before the pause is stored.
func TestTeamCrash_OneOfTwoRanThenCrash(t *testing.T) {
	for _, crash := range []bool{false, true} {
		t.Run(fmt.Sprint("crash ", crash), func(t *testing.T) {
			p, ran := newMortal(), 0
			done := make(chan struct{})
			tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: ""}
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /a}}, {name: search, arguments: {path: /b}}]
        - tool_calls: [{name: search, arguments: {path: /c}}]
        - {type: text, content: Because.}
        - {type: text, content: Told.}
`, func(d *CompositionExecutorDeps) {
				holding("search")(d)
				d.TeamBoard, d.TeamConversations = seen{p}, p
				holdAB(d)
				withFn(t, d, func(ctx context.Context, name, args string) (json.RawMessage, error) {
					if args == `{"path":"/c"}` {
						approveOn(t, p, "ok", "worker-1/call-1")
						<-done
						return json.RawMessage(`{}`), nil
					}
					ran++
					close(done)
					return json.RawMessage(`{"lines":3}`), nil
				})
			})
			held, pending, err := tt.attempt(t, nil, again())
			require.NoError(t, err)
			require.Len(t, pending, 2)
			held2, pending, err := tt.attempt(t, held, say("worker-1", "m1", "Why?"))
			require.NoError(t, err)
			require.Len(t, pending, 1)
			require.Equal(t, 1, ran)
			if crash { // held2 was never stored
				_, pending, err = tt.attempt(t, nil, again())
				require.NoError(t, err)
				require.Len(t, pending, 1)
				held2, _, err = tt.attempt(t, nil, again()) // and once more: the same ID
				require.NoError(t, err)
			}
			_, _, err = tt.attempt(t, held2, approved(pending[0].CallID, "search", `{"lines":9}`))
			require.ErrorIs(t, err, ErrTeamStalled)
			last := tt.model.last(t, "solve/worker-1", 3)
			assert.Contains(t, last, `"output":{"lines":3}`)
			assert.Contains(t, last, `"output":{"lines":9}`)
			assert.Equal(t, 1, ran)
		})
	}
}

// Two identical held calls, asked about again, twice.
func TestTeamCrash_TwoIdenticalHeldCalls(t *testing.T) {
	for _, gate := range []bool{false, true} {
		t.Run(fmt.Sprint("approval gate ", gate), func(t *testing.T) {
			p := newMortal()
			var mu sync.Mutex // the calls of a round are asked about side by side
			var asked []string
			tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: ""}
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /a}}, {name: search, arguments: {path: /a}}]
        - {type: text, content: Told.}
        - {type: text, content: Told.}
`, func(d *CompositionExecutorDeps) {
				holding("search")(d)
				d.TeamBoard, d.TeamConversations = p, p
				if gate {
					d.ApprovalChecker = nil
					d.ApprovalGate = func(_ context.Context, id, _ string, _ map[string]any) (*tools.PendingToolInfo, error) {
						mu.Lock()
						asked = append(asked, id)
						mu.Unlock()
						return &tools.PendingToolInfo{Reason: "ask", Message: "m"}, nil
					}
				}
			})
			ids := func(ps []tools.PendingToolExecution) (l []string) {
				for _, x := range ps {
					l = append(l, x.CallID)
				}
				return
			}
			_, _, err := tt.attempt(t, nil, again())
			require.NoError(t, err)
			asked = nil
			_, second, err := tt.attempt(t, nil, again())
			require.NoError(t, err)
			if gate {
				assert.Equal(t, ids(second), asked, "recorded under the ID it is answered by")
			}
			held, third, err := tt.attempt(t, nil, again())
			require.NoError(t, err)
			require.Len(t, third, 2)
			assert.Equal(t, ids(second), ids(third))
			assert.NotEqual(t, third[0].CallID, third[1].CallID)
			_, _, err = tt.attempt(t, held, approved(third[0].CallID, "search", `{"n":1}`), approved(third[1].CallID, "search", `{"n":2}`))
			require.ErrorIs(t, err, ErrTeamStalled)
			assert.Contains(t, tt.model.last(t, "solve/worker-1", 1), `{"n":2}`)
		})
	}
}

// The same output proposed twice, held twice, and then a crash.
func TestTeamCrash_TheSameProposalHeldAgainThenCrash(t *testing.T) {
	p := newMortal()
	tt := newTeamTest(t, fmt.Sprintf(teamStep, linesGate), `
      solve/lead-1:
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
        - {type: text, content: Hm.}`+idleWorker, func(d *CompositionExecutorDeps) {
		holding("check")(d)
		d.TeamBoard, d.TeamConversations = p, p
	})
	held, pending, err := tt.attempt(t, nil, again())
	require.NoError(t, err)
	require.Len(t, pending, 1)
	_, second, err := tt.attempt(t, held, approved(pending[0].CallID, "check", `{"lines":1}`))
	require.NoError(t, err)
	require.Len(t, second, 1)
	// the process died before that pause was stored
	held, third, err := tt.attempt(t, nil, again())
	require.NoError(t, err)
	require.Len(t, third, 1)
	done, _, err := tt.attempt(t, held, approved(third[0].CallID, "check", `{"lines":3}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, done.GetContent())
}

// A crash in a resumed run, in which another call was held, and the approval sent again.
func TestTeamCrash_CrashInAResumedRun(t *testing.T) {
	p := newMortal()
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: ""}
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]
        - tool_calls: [{name: search, arguments: {path: /b}}]
        - {type: text, content: Told.}
`, func(d *CompositionExecutorDeps) {
		holding("search")(d)
		d.TeamBoard, d.TeamConversations = p, p
	})
	held, pending, err := tt.attempt(t, nil, again())
	require.NoError(t, err)
	require.Len(t, pending, 1)
	answer := func() StreamElement { return approved(pending[0].CallID, "search", `{"lines":3}`) }
	n := 0
	p.after = func(cmd *team.Command, _ *team.Result) bool {
		if cmd.Kind == team.DoPause {
			n++
		}
		return n == 1
	}
	_, _, err = tt.attempt(t, held, answer())
	require.ErrorIs(t, err, errDied)
	p.restart(t)
	_, next, err := tt.attempt(t, held, answer())
	require.NoError(t, err)
	assert.Len(t, next, 1, "the call on /b")
}

// Text said with a proposal whose gate failed, and another member's output is accepted.
func TestTeamCrash_SaidWithAFailedProposal(t *testing.T) {
	p := newMortal()
	var mu sync.Mutex
	var replies []TeamReply
	n := 0
	step := `{"id": "solve", "kind": "team", "goal": "Find the fault.", "roles": ["lead", "worker"], "organize": "self",
	"start": ["lead", "worker"], "output_schema": "s.json"%s}`
	failed := make(chan struct{})
	tt := newTeamTest(t, fmt.Sprintf(step, linesGate), `
      solve/lead-1:
        - content: It is the network.
          tool_calls: [{name: team__finish, arguments: {output: {answer: network}}}]
        - tool_calls: [{name: search, arguments: {path: /a}}]
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /w}}]
        - content: It is the disk.
          tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
`, func(d *CompositionExecutorDeps) {
		d.TeamBoard, d.TeamConversations = p, p
		d.Limits.TeamConcurrency = 2
		withFn(t, d, func(ctx context.Context, name, args string) (json.RawMessage, error) {
			if name == "search" {
				if args == `{"path":"/a"}` {
					close(failed)
					<-ctx.Done()
					return nil, ctx.Err()
				}
				<-failed
				return json.RawMessage(`{}`), nil
			}
			mu.Lock()
			defer mu.Unlock()
			if n++; n == 1 {
				return json.RawMessage(`{"lines":1}`), nil
			}
			return json.RawMessage(`{"lines":3}`), nil
		})
		d.TeamReply = func(_ context.Context, r *TeamReply) error {
			mu.Lock()
			defer mu.Unlock()
			replies = append(replies, *r)
			return nil
		}
	})
	_, _, err := tt.attempt(t, nil, again())
	require.NoError(t, err)
	for _, r := range replies {
		assert.NotEqual(t, "It is the network.", r.Text)
	}
}

// A team that has ended with a call still held is asked about again.
func TestTeamCrash_AnEndedTeamIsNotAskedAbout(t *testing.T) {
	p, asked := newMortal(), 0
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]
`, func(d *CompositionExecutorDeps) {
		d.TeamBoard, d.TeamConversations = p, p
		d.ApprovalGate = func(context.Context, string, string, map[string]any) (*tools.PendingToolInfo, error) {
			asked++
			return &tools.PendingToolInfo{}, nil
		}
	})
	_, _, err := tt.attempt(t, nil, again())
	require.NoError(t, err)
	_, err = p.Board.Apply(t.Context(), p.id, &team.Command{ID: "x", Kind: team.DoEnd, End: &team.End{Kind: team.EndAccepted, Output: json.RawMessage(`{"answer":"disk"}`)}})
	require.NoError(t, err)
	asked = 0
	_, _, err = tt.attempt(t, nil, again())
	require.NoError(t, err)
	assert.Zero(t, asked)
}

// The board has told of a message that a lost member did not answer; the ended run is sent again.
func TestTeamCrash_UnansweredIsNotAnsweredInTheNextProcess(t *testing.T) {
	p := newMortal()
	var replies []TeamReply
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: team__assign, arguments: {member: worker-1, task: Look.}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: none}}}]
`, func(d *CompositionExecutorDeps) {
		d.TeamBoard, d.TeamConversations = p, p
		d.TeamReply = func(_ context.Context, r *TeamReply) error { replies = append(replies, *r); return nil }
	})
	tt.model.fails = "solve/worker-1"
	p.first = map[string]string{"worker-1": "m1"}
	_, _, err := tt.attempt(t, nil, again())
	require.NoError(t, err)
	var un []string
	for _, r := range p.noted {
		un = append(un, r.Unanswered...)
	}
	require.Contains(t, un, "m1")
	require.Empty(t, replies)
	_, _, err = tt.attempt(t, nil, again())
	require.NoError(t, err)
	assert.Empty(t, replies)
}

// R.dropped is read without the lock, while a watcher may still be told of a command.
func TestTeamCrash_RaceOnDropped(t *testing.T) {
	for range 20 {
		b := &late{Board: team.NewBoard(team.NewMemoryJournal())}
		tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: ""}
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]
`, func(d *CompositionExecutorDeps) {
			holding("search")(d)
			d.TeamBoard, d.TeamConversations = b, teamhost.NewMemoryConversations()
		})
		_, _, err := tt.attempt(t, nil, again())
		require.NoError(t, err)
		b.end = true
		done, _, err := tt.attempt(t, nil, again())
		require.NoError(t, err)
		b.wg.Wait()
		assert.JSONEq(t, `{"answer":"disk"}`, done.GetContent())
	}
}

// late tells its watchers of a host's command from the host's goroutine, after it was done.
type late struct {
	team.Board
	end bool
	wg  sync.WaitGroup
}

func (b *late) Create(ctx context.Context, id string, cfg *team.Config) error {
	err := b.Board.Create(ctx, id, cfg)
	_, _ = b.Apply(ctx, id, &team.Command{ID: "m1", Kind: team.DoMessage, Member: "worker-1", Message: json.RawMessage(`"Hi"`)})
	return err
}

func (b *late) Watch(id string, seen func(*team.Command, *team.Result)) func() {
	stop := b.Board.(team.Watcher).Watch(id, seen)
	if b.end {
		_, _ = b.Apply(context.Background(), id, &team.Command{ID: "m", Kind: team.DoMessage, Member: "worker-1", Message: json.RawMessage(`"Hi"`)})
		cmd := &team.Command{ID: "x", Kind: team.DoEnd, End: &team.End{Kind: team.EndAccepted, Output: json.RawMessage(`{"answer":"disk"}`)}}
		res, err := b.Board.Apply(context.Background(), id, cmd)
		if err == nil {
			for range 8 {
				b.wg.Go(func() {
					for range 200 {
						seen(cmd, res)
					}
				})
			}
		}
	}
	return stop
}

// A gate that was approved, and has run, is run again when the process dies before the verdict is stored.
func TestTeamCrash_ApprovedGateRunsAgain(t *testing.T) {
	p, n := newMortal(), 0
	tt := newTeamTest(t, fmt.Sprintf(teamStep, linesGate), finishes, func(d *CompositionExecutorDeps) {
		holding("check")(d)
		d.TeamBoard, d.TeamConversations = p, p
		withFn(t, d, func(context.Context, string, string) (json.RawMessage, error) {
			if n++; n == 1 {
				_ = p.die()
			}
			return json.RawMessage(`{"lines":3}`), nil
		})
	})
	_, _, err := tt.attempt(t, nil, again())
	require.NoError(t, err)
	_, err = p.Board.Apply(t.Context(), p.id, &team.Command{ID: "ok", Kind: team.DoDecide, Decision: &team.Decision{}})
	require.NoError(t, err)
	_, _, err = tt.attempt(t, nil, again())
	require.Error(t, err)
	p.restart(t)
	_, pending, err := tt.attempt(t, nil, again())
	require.NoError(t, err)
	assert.Empty(t, pending)
	assert.Equal(t, 2, n, "with the same call key")
}

// A call approved mid-turn has run, and the host reports the member gone while this process runs it.
func TestTeamCrash_GoneAfterAnApprovedCallRan(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprint("store ", on), func(t *testing.T) {
			p, ran, cs := newMortal(), 0, 0
			done := make(chan struct{})
			tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: ""}
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]
        - tool_calls: [{name: search, arguments: {path: /c}}]
        - {type: text, content: Told.}
        - {type: text, content: Told.}
`, func(d *CompositionExecutorDeps) {
				d.TeamBoard = seen{p}
				if on {
					d.TeamConversations = p
				}
				holdAB(d)
				withFn(t, d, func(_ context.Context, _, args string) (json.RawMessage, error) {
					if args == `{"path":"/c"}` {
						if cs++; cs == 1 {
							approveOn(t, p, "ok", "worker-1/call-1")
							<-done
							_, err := p.Apply(context.Background(), p.id, &team.Command{ID: "g", Kind: team.DoGone, Member: "worker-1", Number: p.startOf("worker-1")})
							require.NoError(t, err)
						}
						return json.RawMessage(`{}`), nil
					}
					ran++
					close(done)
					return json.RawMessage(`{"lines":3}`), nil
				})
			})
			held, _, err := tt.attempt(t, nil, again())
			require.NoError(t, err)
			_, _, err = tt.attempt(t, held, say("worker-1", "m1", "Why?"))
			require.ErrorIs(t, err, ErrTeamStalled, "the script ends so")
		})
	}
}

// A gate approved on the board whose tool then waits itself.
func TestTeamCrash_ApprovedGateThatWaitsAgain(t *testing.T) {
	b := newHostBoard()
	tt := newTeamTest(t, fmt.Sprintf(teamStep, linesGate), finishes, func(d *CompositionExecutorDeps) {
		onBoard(b, "check")(d)
		d.ToolRegistry = tools.NewRegistry()
		d.ToolRegistry.RegisterExecutor(waits{})
		for _, n := range []string{"search", "check"} {
			require.NoError(t, d.ToolRegistry.Register(&tools.ToolDescriptor{Name: n, Description: n, Mode: "waits", InputSchema: json.RawMessage(`{"type":"object"}`)}))
		}
	})
	held, pending, err := tt.attempt(t, nil, goMessage())
	require.NoError(t, err)
	require.Len(t, pending, 1)
	_, err = b.Apply(context.Background(), b.id, &team.Command{ID: "ok", Kind: team.DoDecide, Decision: &team.Decision{}})
	require.NoError(t, err)
	held, again, err := tt.attempt(t, held, say("worker-1", "m", "Go on."))
	require.NoError(t, err)
	require.Len(t, again, 1)
	done, pending, err := tt.attempt(t, held, approved(again[0].CallID, "check", `{"lines":3}`))
	require.NoError(t, err)
	assert.Empty(t, pending)
	assert.JSONEq(t, `{"answer":"disk"}`, done.GetContent())
}

type waits struct{}

func (waits) Name() string { return "waits" }
func (waits) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, fmt.Errorf("not sync")
}
func (waits) ExecuteAsync(context.Context, *tools.ToolDescriptor, json.RawMessage) (*tools.ToolExecutionResult, error) {
	return &tools.ToolExecutionResult{Status: tools.ToolStatusPending, PendingInfo: &tools.PendingToolInfo{Message: "later"}}, nil
}

// The process dies when the board has it that the gate failed, and the store does not.
func TestTeamCrash_StaleSaidAfterACrash(t *testing.T) {
	p := newMortal()
	var mu sync.Mutex
	var replies []TeamReply
	n := 0
	step := `{"id": "solve", "kind": "team", "goal": "Find the fault.", "roles": ["lead", "worker"], "organize": "self",
	"start": ["lead", "worker"], "output_schema": "s.json"%s}`
	tt := newTeamTest(t, fmt.Sprintf(step, linesGate), `
      solve/lead-1:
        - content: It is the network.
          tool_calls: [{name: team__finish, arguments: {output: {answer: network}}}]
        - {type: text, content: I was wrong.}
      solve/worker-1:
        - content: It is the disk.
          tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
`, func(d *CompositionExecutorDeps) {
		d.TeamBoard, d.TeamConversations = p, p
		withFn(t, d, func(context.Context, string, string) (json.RawMessage, error) {
			if n++; n == 1 {
				return json.RawMessage(`{"lines":1}`), nil
			}
			return json.RawMessage(`{"lines":3}`), nil
		})
		d.TeamReply = func(_ context.Context, r *TeamReply) error {
			mu.Lock()
			defer mu.Unlock()
			replies = append(replies, *r)
			return nil
		}
	})
	p.after = func(cmd *team.Command, _ *team.Result) bool { return cmd.Kind == team.DoGate }
	_, _, err := tt.attempt(t, nil, again())
	require.Error(t, err)
	p.restart(t)
	_, _, err = tt.attempt(t, nil, again())
	require.NoError(t, err)
	for _, r := range replies {
		assert.NotEqual(t, "It is the network.", r.Text)
	}
}

// The process dies between the proposal and the hold of its gate; then a person approves the gate.
func TestTeamCrash_GateHeldAfterACrashBeforeTheHold(t *testing.T) {
	p := newMortal()
	tt := newTeamTest(t, fmt.Sprintf(teamStep, linesGate), finishes, func(d *CompositionExecutorDeps) {
		holding("check")(d)
		d.TeamBoard, d.TeamConversations = p, p
	})
	p.after = func(cmd *team.Command, _ *team.Result) bool { return cmd.Kind == team.DoFinish }
	_, _, err := tt.attempt(t, nil, again())
	require.Error(t, err)
	p.restart(t)
	held, pending, err := tt.attempt(t, nil, again())
	require.NoError(t, err)
	require.Len(t, pending, 1)
	for range 3 {
		var err error
		held, pending, err = tt.attempt(t, held, approved(pending[0].CallID, "check", `{"lines":3}`))
		require.NoError(t, err)
		if len(pending) == 0 {
			break
		}
	}
	require.Empty(t, pending, "it was approved, with an answer that passes")
	assert.JSONEq(t, `{"answer":"disk"}`, held.GetContent())
}
