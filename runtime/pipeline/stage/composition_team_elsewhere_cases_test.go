package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// eager is a host that acts within its signals.
type eager struct {
	*teamQueue
	onEnd   func()
	onStart func()
}

func (e *eager) Ended(ctx context.Context, id string) error {
	_ = e.teamQueue.Ended(ctx, id)
	if e.onEnd != nil {
		e.onEnd()
	}
	return nil
}

func (e *eager) Start(ctx context.Context, tm *teamhost.Team, due []team.Due) error {
	err := e.teamQueue.Start(ctx, tm, due)
	if e.onStart != nil {
		e.onStart()
	}
	return err
}

// A run that is resumed as soon as the host is told of the end has what the member said as it
// ended the team.
func TestTeamElsewhere_EndedAfterTheReply(t *testing.T) {
	var replies []TeamReply
	e := &eager{}
	tt, h := elsewhereTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - content: It was the disk.
          tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]`+idleWorker, func(d *CompositionExecutorDeps) {
		e.teamQueue = d.TeamHost.(*teamQueue)
		d.TeamHost = e
		d.TeamReply = func(_ context.Context, r *TeamReply) error { replies = append(replies, *r); return nil }
	})
	_, err := tt.run(t)
	require.NoError(t, err)
	_, err = tt.deps.TeamBoard.Apply(t.Context(), h.team.Request.Key, &team.Command{ID: "m1", Kind: team.DoMessage, Member: "lead-1", Message: json.RawMessage(`"What was it?"`)})
	require.NoError(t, err)
	e.onEnd = func() {
		out, err := tt.resume(t)
		require.NoError(t, err)
		assert.JSONEq(t, `{"answer":"disk"}`, out)
	}
	_, err = tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: h.team, Member: h.queue[0]})
	var text string
	for _, r := range replies {
		text += r.Text
	}
	assert.Equal(t, "It was the disk.", text)
}

// The step is not retried for a failure that another attempt would repeat, wherever the member
// failed: here the lead has reached its round limit.
func TestTeamElsewhere_WhyItFailed(t *testing.T) {
	step := strings.Replace(fmt.Sprintf(teamStep, `, "modifiers": {"retry": {"max_attempts": 3}}`), "}}}}", "}}}", 1)
	script := `
      solve/lead-1:
        - tool_calls: [{name: search, arguments: {path: /a}}]
        - tool_calls: [{name: search, arguments: {path: /b}}]
        - tool_calls: [{name: search, arguments: {path: /c}}]
        - tool_calls: [{name: search, arguments: {path: /d}}]
        - tool_calls: [{name: search, arguments: {path: /e}}]` + idleWorker
	change := func(d *CompositionExecutorDeps) { d.Limits.AgentStepMaxRounds = 2; d.Limits.RetryAttempts = 3 }
	board := &watched{Board: team.NewBoard(team.NewMemoryJournal())}
	in := newTeamTest(t, step, script, func(d *CompositionExecutorDeps) { change(d); d.TeamBoard = board })
	_, err := in.run(t)
	require.ErrorIs(t, err, limits.ErrBudgetExhausted)
	board2 := &watched{Board: team.NewBoard(team.NewMemoryJournal())}
	tt, h := elsewhereTest(t, step, script, func(d *CompositionExecutorDeps) { change(d); d.TeamBoard = board2 })
	_, err = tt.run(t)
	for i := 0; err == nil && i < 5 && len(tt.reply.WaitingSteps()) > 0; i++ {
		tt.work(t, h)
		h.team = nil
		_, err = tt.resume(t)
	}
	seen := map[string]bool{}
	for _, id := range board2.ids {
		seen[id] = true
	}
	require.ErrorIs(t, err, limits.ErrBudgetExhausted)
	assert.Len(t, seen, 1)
	assert.Len(t, board.ids, 1)
}

// A parallel whose other branch uses up its time ends the team of this one.
func TestTeamElsewhere_TheOtherBranchIsSlow(t *testing.T) {
	step := `{"id":"p","kind":"parallel","branches":[` + fmt.Sprintf(teamStep, "") + `,{"id":"slow","kind":"tool","tool":"search","args":{}}],
	  "reduce":{"strategy":"append","into":"o"},"modifiers":{"timeout":{"seconds":1,"on_timeout":"late"}}},
	  {"id":"late","kind":"tool","tool":"check","args":{}}`
	tt, h := elsewhereTest(t, step, investigate, func(d *CompositionExecutorDeps) {
		withFn(t, d, func(ctx context.Context, name, _ string) (json.RawMessage, error) {
			if name == "search" {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return json.RawMessage(`{"late":true}`), nil
		})
	})
	_, err := tt.run(t)
	require.NoError(t, err)
	require.NotNil(t, h.team)
	end, err := tt.deps.TeamBoard.Ended(t.Context(), h.team.Request.Key)
	require.NoError(t, err)
	require.NotNil(t, end, "the step timed out: its team is to be ended")
	assert.Equal(t, team.EndCanceled, end.Kind)
}

func processUntil(ctx context.Context, t *testing.T, cs *CompositionStage, elems ...StreamElement) ([]StreamElement, error) {
	t.Helper()
	in, out := make(chan StreamElement, len(elems)), make(chan StreamElement, 16)
	for i := range elems {
		in <- elems[i]
	}
	close(in)
	err := cs.Process(ctx, in, out)
	var sent []StreamElement
	for e := range out {
		sent = append(sent, e)
	}
	return sent, err
}

// A step that was cut off with the turn, beside a team that goes on, runs again with the run.
func TestTeamElsewhere_ACanceledBranch(t *testing.T) {
	step := `{"id":"p","kind":"parallel","branches":[` + fmt.Sprintf(teamStep, "") + `,{"id":"slow","kind":"tool","tool":"search","args":{}}],
	  "reduce":{"strategy":"append","into":"o"}}`
	ctx, cancel := context.WithCancel(t.Context())
	started, n := make(chan struct{}), 0
	e := &eager{onStart: func() { close(started) }}
	tt, h := elsewhereTest(t, step, `
      solve/lead-1:
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]`+idleWorker, func(d *CompositionExecutorDeps) {
		e.teamQueue = d.TeamHost.(*teamQueue)
		d.TeamHost = e
		withFn(t, d, func(ctx context.Context, name, _ string) (json.RawMessage, error) {
			if n++; n == 1 {
				<-started
				time.Sleep(20 * time.Millisecond)
				cancel()
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return json.RawMessage(`{"ok":true}`), nil
		})
	})
	sent, err := processUntil(ctx, t, tt.stage, NewMessageElement(&types.Message{Role: "user", Content: `{}`}))
	tt.reply = lastAssistant(sent)
	require.NotNil(t, tt.reply, "the run is kept")
	e.onStart = nil
	tt.work(t, h)
	_, err = tt.resume(t)
	require.NoError(t, err)
	assert.Equal(t, 2, n, "the branch that was cut off runs again")
}

// lossy is a board whose answer to a start is lost.
type lossy struct {
	team.Board
	lose bool
}

func (l *lossy) Apply(ctx context.Context, id string, cmd *team.Command) (*team.Result, error) {
	res, err := l.Board.Apply(ctx, id, cmd)
	if l.lose && cmd.Kind == team.DoStart {
		l.lose = false
		return nil, errors.New("connection reset")
	}
	return res, err
}

// The board has the start, and its instance does not know: the host reports it gone by the number
// that follows the job's.
func TestTeamElsewhere_TheStartIsLost(t *testing.T) {
	b := &lossy{Board: team.NewBoard(team.NewMemoryJournal())}
	tt, h := elsewhereTest(t, fmt.Sprintf(teamStep, ""), investigate, func(d *CompositionExecutorDeps) { d.TeamBoard = b })
	_, err := tt.run(t)
	require.NoError(t, err)
	b.lose = true
	job := &teamhost.Job{Team: h.team, Member: h.queue[0]}
	_, err = tt.stage.RunTeamMember(t.Context(), job)
	require.ErrorContains(t, err, "connection reset")
	gone, err := b.Apply(t.Context(), h.team.Request.Key, &team.Command{ID: "g", Kind: team.DoGone, Member: "lead-1", Number: job.Member.Number + 1})
	require.NoError(t, err)
	require.Len(t, gone.Wake, 1)
	job.Member = gone.Wake[0]
	res, err := tt.stage.RunTeamMember(t.Context(), job)
	require.NoError(t, err)
	assert.True(t, res.Started, "the job can be run again")
}

// Many members run at once on one stage, and each job comes twice.
func TestTeamElsewhere_ManyAtOnce(t *testing.T) {
	script := `
      solve/lead-1:
        - tool_calls: [{name: team__add, arguments: {role: worker, count: 5, tasks: [a, b, c, d, e]}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]`
	for i := 2; i <= 6; i++ {
		script += fmt.Sprintf(`
      solve/worker-%d:
        - tool_calls: [{name: search, arguments: {path: /var}}]
        - tool_calls: [{name: team__post, arguments: {type: finding, body: It is done., cites: [{kind: post, id: lead-1/post-%d}]}}]
        - {type: text, content: Done.}`, i, i-1)
	}
	script += idleWorker
	m := &multi{teams: map[string]*teamhost.Team{}}
	tt, h := elsewhereTest(t, fmt.Sprintf(teamStep, ""), script, func(d *CompositionExecutorDeps) {
		d.TeamHost = m
		withFn(t, d, func(context.Context, string, string) (json.RawMessage, error) {
			return json.RawMessage(`{"ok":1}`), nil
		})
	})
	_, err := tt.run(t)
	require.NoError(t, err)
	for _, x := range m.teams {
		h.team = x
	}
	key := h.team.Request.Key
	runs := 0
	for range 30 {
		due, err := tt.deps.TeamBoard.Due(t.Context(), key)
		require.NoError(t, err)
		if len(due) == 0 || due[0].Run {
			break
		}
		var wg sync.WaitGroup
		for _, d := range due {
			runs++
			for range 2 {
				wg.Go(func() {
					_, err := tt.stage.RunTeamMember(context.Background(), &teamhost.Job{Team: h.team, Member: d})
					assert.NoError(t, err)
				})
			}
		}
		wg.Wait()
	}
	assert.Greater(t, runs, 6)
}

// Each item of a foreach has a team of its own.
func TestTeamElsewhere_Foreach(t *testing.T) {
	script := ""
	for _, item := range []string{"one", "two"} {
		script += `
      "solve[` + item + `]/lead-1":
        - tool_calls: [{name: team__post, arguments: {type: question, body: Anyone, cites: []}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: ` + item + `}}}]
      "solve[` + item + `]/worker-1": {type: text, content: Idle.}`
	}
	m := &multi{teams: map[string]*teamhost.Team{}}
	tt, _ := elsewhereTest(t, `{"id": "solve", "kind": "foreach", "items": "${input.items}", "as": "it", "key": "${it}",
		"step": {"kind": "team", "goal": "Find ${it}.", "roles": ["lead", "worker"], "start": ["lead", "worker"],
		"output_schema": "s.json"}, "reduce": {"strategy": "append", "into": "o"}}`, script+"\n", func(d *CompositionExecutorDeps) { d.TeamHost = m })
	_, err := tt.run(t)
	require.NoError(t, err)
	require.Len(t, m.teams, 2)
	for id, tm := range m.teams {
		raw, _ := json.Marshal(tm)
		var back teamhost.Team
		require.NoError(t, json.Unmarshal(raw, &back))
		for range 10 {
			due, _ := tt.deps.TeamBoard.Due(t.Context(), id)
			if len(due) == 0 || due[0].Run {
				break
			}
			_, err := tt.stage.RunTeamMember(t.Context(), &teamhost.Job{Team: &back, Member: due[0]})
			require.NoError(t, err)
		}
	}
	out, err := tt.resume(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"o":[{"answer":"one"},{"answer":"two"}]}`, out)
}

// multi is a host of several teams, which looks at the board for what is due.
type multi struct {
	teams map[string]*teamhost.Team
	mu    sync.Mutex
}

func (m *multi) Start(_ context.Context, t *teamhost.Team, _ []team.Due) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.teams[t.Request.Key] = t
	return nil
}

func (*multi) Wake(context.Context, string, []team.Due) error { return nil }

func (*multi) Stop(context.Context, string, []team.Member) error { return nil }

func (*multi) Ended(context.Context, string) error { return nil }

// A gate that fails and then passes, and waits for a decision each time, runs twice.
func TestTeamElsewhere_TheGateOnAnyInstance(t *testing.T) {
	results := []string{`{"lines":1}`, `{"lines":3}`}
	n := 0
	var replies []TeamReply
	tt, h := elsewhereTest(t, fmt.Sprintf(teamStep, linesGate), `
      solve/lead-1:
        - content: First.
          tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
        - content: Second.
          tool_calls: [{name: team__finish, arguments: {output: {answer: network}}}]
        - {type: text, content: Extra.}`+idleWorker, func(d *CompositionExecutorDeps) {
		holding("check")(d)
		d.TeamReply = func(_ context.Context, r *TeamReply) error { replies = append(replies, *r); return nil }
		withFn(t, d, func(context.Context, string, string) (json.RawMessage, error) {
			n++
			return json.RawMessage(results[n-1]), nil
		})
	})
	_, err := tt.run(t)
	require.NoError(t, err)
	tt.work(t, h)
	key := h.team.Request.Key
	for i := range 2 {
		held, err := tt.deps.TeamBoard.Held(t.Context(), key)
		require.NoError(t, err)
		require.Len(t, held, 1)
		if i == 1 {
			res, err := tt.deps.TeamBoard.Apply(t.Context(), key, &team.Command{ID: "msg", Kind: team.DoMessage, Member: "lead-1", Message: json.RawMessage(`"Why?"`)})
			require.NoError(t, err)
			h.queue = append(h.queue, membersOf(res.Wake)...)
			tt.work(t, h)
		}
		res, err := tt.deps.TeamBoard.Apply(t.Context(), key, &team.Command{ID: fmt.Sprint("d", i), Kind: team.DoDecide, Decision: &team.Decision{}})
		require.NoError(t, err)
		h.queue = append(h.queue, membersOf(res.Wake)...)
		tt.work(t, h)
	}
	out, err := tt.resume(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"network"}`, out)
	assert.Equal(t, 2, n)
}
