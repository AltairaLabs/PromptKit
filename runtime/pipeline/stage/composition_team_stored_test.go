package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// dyingBoard is a board that a process loses touch with as it dies: nothing it does from then
// on reaches the board.
type dyingBoard struct {
	team.Board
	mu      sync.Mutex
	dead    bool
	id      string
	running map[string]int // the numbers of the members that run
}

var errDied = errors.New("the process died")

func (b *dyingBoard) Apply(ctx context.Context, id string, cmd *team.Command) (*team.Result, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.dead {
		return nil, errDied
	}
	res, err := b.Board.Apply(ctx, id, cmd)
	if err != nil {
		return nil, err
	}
	b.id = id
	switch {
	case cmd.Kind == team.DoStart && res.Number > 0:
		b.running[cmd.Member] = res.Number
	case cmd.Kind == team.DoPause && res.Delivery == nil:
		delete(b.running, cmd.Member)
	}
	return res, nil
}

func (b *dyingBoard) die() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dead = true
	return errDied
}

// restart has the host report the members that ran as gone.
func (b *dyingBoard) restart(t *testing.T) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dead = false
	for id, number := range b.running {
		_, err := b.Board.Apply(t.Context(), b.id, &team.Command{
			ID: fmt.Sprintf("gone-%s-%d", id, number), Kind: team.DoGone, Member: id, Number: number,
		})
		if !errors.Is(err, team.ErrEnded) {
			require.NoError(t, err)
		}
	}
	clear(b.running)
}

func (b *dyingBoard) say(t *testing.T, id, text string) {
	t.Helper()
	raw, _ := json.Marshal(text)
	res, err := b.Apply(t.Context(), b.id, &team.Command{ID: id, Kind: team.DoMessage, Member: "lead-1", Message: raw})
	require.NoError(t, err)
	require.Empty(t, res.Refused)
}

// runAs runs the composition under the ID of a run, as a host does again after a crash.
func (tt *teamTest) runAs(t *testing.T, id string) (string, error) {
	t.Helper()
	sent, err := process(t, tt.stage, NewMessageElement(&types.Message{
		Role: "user", Content: `{}`, Meta: map[string]any{types.MetaCompositionRunID: id},
	}))
	if err != nil {
		return "", err
	}
	return sent[len(sent)-1].Message.GetContent(), nil
}

// A process that dies after a member's answer was stored, and before the host had it, loses no
// answer: the next start hands it over, and the model is not asked again.
func TestTeamStored_AnAnswerOutlivesTheProcess(t *testing.T) {
	board := &dyingBoard{Board: team.NewBoard(team.NewMemoryJournal()), running: map[string]int{}}
	var replies []TeamReply
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: I wait.}
        - {type: text, content: Nearly done.}
        - content: Done.
          tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]`+idleWorker,
		func(d *CompositionExecutorDeps) {
			d.TeamBoard, d.TeamConversations = board, teamhost.NewMemoryConversations()
			d.TeamReply = func(_ context.Context, r *TeamReply) error {
				if r.Member != "lead-1" {
					return nil
				}
				replies = append(replies, *r)
				switch len(replies) {
				case 1:
					board.say(t, "m1", "How is it going?")
				case 2:
					return board.die()
				case 3:
					board.say(t, "m2", "Finish now.")
				}
				return nil
			}
		})
	_, err := tt.runAs(t, "run-1")
	require.ErrorIs(t, err, errDied)
	require.Len(t, tt.model.asked["solve/lead-1"], 2)
	board.restart(t)

	out, err := tt.runAs(t, "run-1")
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
	require.Len(t, replies, 4)
	assert.Equal(t, "Nearly done.", replies[1].Text)
	assert.Equal(t, []string{"m1"}, replies[1].Messages)
	assert.Equal(t, replies[1], replies[2], "the same reply again")
	assert.Equal(t, "Done.", replies[3].Text)
	assert.Equal(t, []string{"m2"}, replies[3].Messages, "m1 was answered")
	require.Len(t, tt.model.asked["solve/lead-1"], 3, "no model call for the answer it had")
	var said []string
	for _, msg := range tt.model.asked["solve/lead-1"][2].Messages {
		if !msg.FromRuntime() {
			said = append(said, msg.GetContent())
		}
	}
	assert.Equal(t, []string{"Find the fault.", "I wait.", "How is it going?", "Nearly done.", "Finish now."}, said)
}

// The reply of the turn that ended the team is handed over by the run that finds the end.
func TestTeamStored_TheLastReplyOutlivesTheProcess(t *testing.T) {
	board := &dyingBoard{Board: team.NewBoard(team.NewMemoryJournal()), running: map[string]int{}}
	var replies []TeamReply
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - content: Done.
          tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]`+idleWorker,
		func(d *CompositionExecutorDeps) {
			d.TeamBoard, d.TeamConversations = board, teamhost.NewMemoryConversations()
			d.TeamReply = func(_ context.Context, r *TeamReply) error {
				if replies = append(replies, *r); len(replies) == 1 {
					return board.die()
				}
				return nil
			}
		})
	_, err := tt.runAs(t, "run-1")
	require.ErrorIs(t, err, errDied)
	board.restart(t)
	for range 2 { // the second time nothing is left to hand over
		out, err := tt.runAs(t, "run-1")
		require.NoError(t, err)
		assert.JSONEq(t, `{"answer":"disk"}`, out)
	}
	require.Len(t, replies, 2)
	assert.Equal(t, "Done.", replies[1].Text)
	assert.Equal(t, replies[0], replies[1])
	assert.Len(t, tt.model.asked["solve/lead-1"], 1)
}

// forgetful is a store that has lost every conversation it is asked for.
type forgetful struct{ teamhost.Conversations }

func (f forgetful) Load(ctx context.Context, id string, m team.Member) (*teamhost.Conversation, error) {
	_, err := f.Conversations.Load(ctx, id, m)
	return nil, err
}

// A member whose conversation is lost begins a new one, and knows its place, its goal and what
// it has posted.
func TestTeamStored_ALostConversation(t *testing.T) {
	script := strings.Replace(investigate, "        - tool_calls: [{name: team__wait", `        - tool_calls:
            - {name: team__post, arguments: {type: question, body: "Is it the disk?", cites: []}}
        - tool_calls: [{name: team__wait`, 1)
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), script, func(d *CompositionExecutorDeps) {
		d.TeamBoard = team.NewBoard(team.NewMemoryJournal())
		d.TeamConversations = forgetful{teamhost.NewMemoryConversations()}
	})
	_, _ = tt.run(t) // the script begins again too, and does not come to an end
	msgs := tt.model.asked["solve/lead-1"][3].Messages
	require.Len(t, msgs, 2, "nothing of its last start")
	var told struct {
		You   struct{ ID string }
		Posts []struct{ Body string }
	}
	for _, msg := range msgs {
		if msg.FromRuntime() {
			require.NoError(t, json.Unmarshal([]byte(msg.GetContent()), &told))
		} else {
			assert.Equal(t, "Find the fault.", msg.GetContent())
		}
	}
	assert.Equal(t, "lead-1", told.You.ID)
	require.Len(t, told.Posts, 3)
	assert.Equal(t, "Check the disk.", told.Posts[0].Body)
	assert.Equal(t, "It is done.", told.Posts[1].Body)
	assert.Equal(t, "Is it the disk?", told.Posts[2].Body, "no event names it")
}

// While a team waits for a decision, the store has its members' conversations, and the run
// does not.
func TestTeamStored_AHeldCall(t *testing.T) {
	store := teamhost.NewMemoryConversations()
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), investigate, func(d *CompositionExecutorDeps) {
		holding("search")(d)
		d.TeamBoard, d.TeamConversations = team.NewBoard(team.NewMemoryJournal()), store
	})
	held, pending := tt.turn(t, nil, goMessage())
	require.Len(t, pending, 1)
	raw, err := json.Marshal(held)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "You look for faults.")
	assert.NotContains(t, string(raw), "transcript")
	last, _ := tt.turn(t, held, approved(pending[0].CallID, "search", `{"lines":3}`))
	assert.JSONEq(t, `{"answer":"disk"}`, last.GetContent())
	require.Len(t, tt.model.asked["solve/worker-1"], 4)
	assert.Contains(t, fmt.Sprint(tt.model.asked["solve/worker-1"][2].Messages), "Find the fault.", "it goes on where it was")
}

// A store that is down fails the step: a member's answer could be lost.
func TestTeamStored_AStoreThatIsDown(t *testing.T) {
	down := errors.New("the store is down")
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), investigate, func(d *CompositionExecutorDeps) {
		d.TeamBoard, d.TeamConversations = team.NewBoard(team.NewMemoryJournal()), brokenStore{down}
	})
	_, err := tt.run(t)
	require.ErrorIs(t, err, down)
}

type brokenStore struct{ err error }

func (brokenStore) Load(context.Context, string, team.Member) (*teamhost.Conversation, error) {
	return nil, nil //nolint:nilnil // it has none
}
func (s brokenStore) Save(context.Context, string, team.Member, *teamhost.Conversation) error {
	return s.err
}
