package stage

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// holding has every call to the tools wait for an approval.
func holding(names ...string) func(*CompositionExecutorDeps) {
	return func(d *CompositionExecutorDeps) {
		d.ApprovalChecker = func(_ context.Context, _, name string, _ map[string]any) *tools.PendingToolInfo {
			for _, held := range names {
				if name == held {
					return &tools.PendingToolInfo{Reason: "ask", Message: "Someone has to approve this."}
				}
			}
			return nil
		}
	}
}

// turn sends elems after what the conversation holds, and returns the message that ends the
// turn, and the calls that wait.
func (tt *teamTest) turn(t *testing.T, held *types.Message, elems ...StreamElement) (*types.Message, []tools.PendingToolExecution) {
	t.Helper()
	if held != nil {
		raw, err := json.Marshal(held) // as a state store has it
		require.NoError(t, err)
		var stored types.Message
		require.NoError(t, json.Unmarshal(raw, &stored))
		elems = append([]StreamElement{fromHistory(&stored)}, elems...)
	}
	sent, err := process(t, tt.stage, elems...)
	require.NoError(t, err)
	var last *types.Message
	var pending []tools.PendingToolExecution
	for i := range sent {
		if m := sent[i].Message; m != nil && m.Role == "assistant" {
			last = m
		}
		pending = append(pending, sent[i].Meta.PendingTools...)
	}
	return last, pending
}

func approved(id, name, result string) StreamElement {
	msg := types.NewToolResultMessage(types.NewTextToolResult(id, name, result))
	msg.SetCallAnswer(&types.CallAnswer{Result: json.RawMessage(result)})
	return NewMessageElement(&msg)
}

func rejected(id, name string) StreamElement {
	msg := types.NewToolResultMessage(types.NewTextToolResult(id, name, "No."))
	msg.SetCallAnswer(&types.CallAnswer{Rejected: true})
	return NewMessageElement(&msg)
}

const heldSearch = `
      solve/lead-1:
        - tool_calls: [{name: team__assign, arguments: {member: worker-1, task: Look.}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /var}}]
        - {type: text, content: To see if the disk is full.}
        - tool_calls:
            - {name: team__post, arguments: {type: fact, body: Full., cites: [{kind: call, id: worker-1/call-1}]}}
            - {name: team__post, arguments: {type: finding, body: It is done., cites: [{kind: post, id: lead-1/post-1}]}}
        - {type: text, content: Done.}
`

// The run pauses once nobody can go on. A person's message reaches the member whose call is
// held, which answers while the call still waits. The decision then lets it go on.
func TestTeam_HeldCall(t *testing.T) {
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), heldSearch, holding("search"))
	held, pending := tt.turn(t, nil, goMessage())
	require.Len(t, pending, 1)
	assert.Equal(t, "search", pending[0].ToolName)
	require.Len(t, held.ToolCalls, 1)
	assert.Empty(t, tt.search.args, "it did not run")
	id := held.ToolCalls[0].ID
	maker := &types.CallMaker{Step: "solve", Member: "worker-1", Role: "worker", Call: "worker-1/call-1"}
	assert.Equal(t, maker, held.ToolCalls[0].MadeBy)

	why := &types.Message{Role: "user", Content: "Why do you need that?",
		Meta: map[string]any{types.MetaTeamMember: "worker-1", types.MetaMessageID: "msg-7"}}
	held, pending = tt.turn(t, held, NewMessageElement(why))
	require.Len(t, pending, 1, "it still waits")
	assert.Equal(t, id, held.ToolCalls[0].ID)
	assert.Equal(t, "To see if the disk is full.", held.GetContent())
	assert.Equal(t, "Why do you need that?", tt.model.last(t, "solve/worker-1", 1))
	msgs := tt.model.asked["solve/worker-1"][1].Messages
	assert.Contains(t, msgs[len(msgs)-2].GetContent(), "Someone has to approve this.", "the call has a result for the model")
	assert.Empty(t, tt.search.args)

	done, pending := tt.turn(t, held, approved(id, "search", `{"lines":3}`))
	assert.Empty(t, pending)
	assert.JSONEq(t, `{"answer":"disk"}`, done.GetContent())
	var news teamNews
	require.NoError(t, json.Unmarshal([]byte(tt.model.last(t, "solve/worker-1", 2)), &news))
	assert.Equal(t, []team.Event{{Kind: team.EventDecided, Output: json.RawMessage(`{"lines":3}`),
		Call: &team.Call{ID: "worker-1/call-1", Tool: "search", Status: team.CallReturned,
			Args: json.RawMessage(`{"path":"/var"}`)}}}, news.Events)
	assert.Len(t, tt.model.order, 7, "nobody was asked anything twice")

	// The conversation has the call once, with who made it and what a post cites it by.
	answer := approved(id, "search", `{"lines":3}`)
	var searches []evals.ToolCallRecord
	for _, r := range evals.ExtractToolCalls([]types.Message{*held, *answer.Message, *done}) {
		if r.ToolName == "search" {
			searches = append(searches, r)
		}
	}
	require.Len(t, searches, 1)
	assert.Equal(t, maker, searches[0].MadeBy)
}

func TestTeam_HeldCallThatIsRejected(t *testing.T) {
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: team__assign, arguments: {member: worker-1, task: Look.}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: none}}}]
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /var}}]
        - tool_calls: [{name: team__post, arguments: {type: finding, body: It is dropped., cites: [{kind: post, id: lead-1/post-1}]}}]
        - {type: text, content: Done.}
`, holding("search"))
	held, _ := tt.turn(t, nil, goMessage())
	done, pending := tt.turn(t, held, rejected(held.ToolCalls[0].ID, "search"))
	assert.Empty(t, pending)
	assert.JSONEq(t, `{"answer":"none"}`, done.GetContent())
	assert.Contains(t, tt.model.last(t, "solve/worker-1", 1), `"status":"denied"`)
}

// Of two calls that wait, the decision on one lets its member go on. The other still waits.
func TestTeam_OneOfTwoHeldCalls(t *testing.T) {
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: search, arguments: {path: /lead}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /worker}}]
        - {type: text, content: Seen.}
`, holding("search"))
	held, pending := tt.turn(t, nil, goMessage())
	require.Len(t, pending, 2)
	workers := pending[1]
	assert.JSONEq(t, `{"path":"/worker"}`, string(workers.RawArgs))
	held, pending = tt.turn(t, held, approved(workers.CallID, "search", `{"lines":1}`))
	require.Len(t, pending, 1)
	assert.JSONEq(t, `{"path":"/lead"}`, string(pending[0].RawArgs))
	assert.Len(t, tt.model.asked["solve/worker-1"], 2)
	assert.Len(t, tt.model.asked["solve/lead-1"], 1)
	done, pending := tt.turn(t, held, approved(pending[0].CallID, "search", `{"lines":2}`))
	assert.Empty(t, pending)
	assert.JSONEq(t, `{"answer":"disk"}`, done.GetContent())
}

func TestTeam_HeldGate(t *testing.T) {
	const gate = `, "gate": {"tool": "check", "args": {"a": "${candidate.answer}"},
		"pass": {"path": "${gate.output.left}", "op": "equals", "value": 0}}`
	const script = `
      solve/lead-1:
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: network}}}]` + idleWorker
	start := func(t *testing.T) (*teamTest, *types.Message) {
		tt := newTeamTest(t, fmt.Sprintf(teamStep, gate), script, holding("check"))
		held, pending := tt.turn(t, nil, goMessage())
		require.Len(t, pending, 1)
		assert.JSONEq(t, `{"a":"disk"}`, string(pending[0].RawArgs))
		return tt, held
	}
	tt, held := start(t)
	done, _ := tt.turn(t, held, approved(held.ToolCalls[0].ID, "check", `{"left":0}`))
	assert.JSONEq(t, `{"answer":"disk"}`, done.GetContent())
	assert.Len(t, tt.model.asked["solve/lead-1"], 1)

	tt, held = start(t)
	held, pending := tt.turn(t, held, approved(held.ToolCalls[0].ID, "check", `{"left":2}`))
	require.Len(t, pending, 1, "it proposed another")
	assert.JSONEq(t, `{"gate":"check","passed":false,"output":{"left":2}}`, tt.model.last(t, "solve/lead-1", 1))
	done, _ = tt.turn(t, held, approved(held.ToolCalls[0].ID, "check", `{"left":0}`))
	assert.JSONEq(t, `{"answer":"network"}`, done.GetContent())

	tt, held = start(t)
	_, err := process(t, tt.stage, fromHistory(held), rejected(held.ToolCalls[0].ID, "check"))
	require.ErrorContains(t, err, "exit gate")
}

// Without anyone in particular to go to, a message is for the lead. One with a file keeps it.
func TestTeam_AMessageWhileItWaitsIsForTheLead(t *testing.T) {
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: I wait.}
        - {type: text, content: Worker 1 waits for you.}
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /var}}]
`, holding("search"))
	held, _ := tt.turn(t, nil, goMessage())
	url := "https://example.com/disk.png"
	msg := &types.Message{Role: "user", Parts: []types.ContentPart{types.NewTextPart("Like this?"), {
		Type: types.ContentTypeImage, Media: &types.MediaContent{URL: &url, MIMEType: "image/png"},
	}}}
	held, pending := tt.turn(t, held, NewMessageElement(msg))
	assert.Len(t, pending, 1)
	assert.Equal(t, "Worker 1 waits for you.", held.GetContent())
	msgs := tt.model.asked["solve/lead-1"][1].Messages
	got := msgs[len(msgs)-1]
	require.Len(t, got.Parts, 2)
	assert.Equal(t, &url, got.Parts[1].Media.URL)
}

// A host that acts on the board while the team runs is noticed: its message, and its approval,
// after which the member runs the call itself, once.
func TestTeam_AHostActsOnTheBoardOfARunningTeam(t *testing.T) {
	board := team.NewBoard(team.NewMemoryJournal())
	ids := make(chan string, 1)
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: I wait.}
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {path: /var}}]
        - {type: text, content: Done.}
`, func(d *CompositionExecutorDeps) {
		holding("search")(d)
		d.TeamBoard = &announced{Board: board, ids: ids}
		d.Limits.TeamConcurrency = 2
		waited := make(chan struct{})
		d.TeamReply = func(_ context.Context, r *TeamReply) error { // the lead waits once it has all been decided
			if r.Member == "worker-1" {
				close(waited)
			} else if len(r.Messages) == 0 {
				<-waited
			}
			return nil
		}
	})
	go func() {
		id := <-ids
		for { // until the worker's call is held
			held, _ := board.Held(context.Background(), id)
			if len(held) == 1 {
				_, _ = board.Apply(context.Background(), id, &team.Command{
					ID: "ok", Kind: team.DoDecide, Target: held[0].Call.ID, Decision: &team.Decision{},
				})
				break
			}
			time.Sleep(time.Millisecond)
		}
		_, _ = board.Apply(context.Background(), id, &team.Command{
			ID: "m", Kind: team.DoMessage, Member: "lead-1", Message: json.RawMessage(`"Finish now."`),
		})
	}()
	out, err := tt.run(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
	assert.Equal(t, []string{`{"path":"/var"}`}, tt.search.args, "once")
	assert.Contains(t, tt.model.last(t, "solve/worker-1", 1), `"output":{"lines":3}`)
	var searched []types.NestedToolCall
	for _, call := range tt.calls {
		if call.Name == "search" {
			searched = append(searched, call)
		}
	}
	require.Len(t, searched, 1)
	assert.Equal(t, "worker-1/call-1", searched[0].MadeBy.Call)
}

// announced says the ID of a team as it is made.
type announced struct {
	team.Board
	ids chan string
}

func (a *announced) Create(ctx context.Context, id string, cfg *team.Config) error {
	err := a.Board.Create(ctx, id, cfg)
	a.ids <- id
	return err
}

func (a *announced) Watch(id string, seen func(*team.Command, *team.Result)) func() {
	return a.Board.(team.Watcher).Watch(id, seen)
}

// A call approved on the host's own board, while the conversation waited for it too, is in the
// conversation's record once: as it ran.
func TestTeam_ACallApprovedOnTheBoardIsRecordedOnce(t *testing.T) {
	ids := make(chan string, 9)
	board := team.NewBoard(team.NewMemoryJournal())
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), heldSearch, func(d *CompositionExecutorDeps) {
		holding("search")(d)
		d.TeamBoard = &announced{Board: board, ids: ids}
	})
	held, _ := tt.turn(t, nil, goMessage())
	_, err := board.Apply(t.Context(), <-ids, &team.Command{
		ID: "ok", Kind: team.DoDecide, Target: "worker-1/call-1", Decision: &team.Decision{},
	})
	require.NoError(t, err)
	sent, err := process(t, tt.stage, fromHistory(held), NewMessageElement(&types.Message{Role: "user", Content: "Go on.",
		Meta: map[string]any{types.MetaTeamMember: "worker-1", types.MetaMessageID: "msg-7"}}))
	require.NoError(t, err)
	var all []types.Message
	answered := false
	for i := range sent {
		if m := sent[i].Message; m != nil {
			all = append(all, *m)
			answered = answered || m.ToolResult != nil && m.ToolResult.ID == held.ToolCalls[0].ID
		}
	}
	assert.True(t, answered, "the history needs a result for every call")
	var searches []evals.ToolCallRecord
	for _, r := range evals.ExtractToolCalls(all) {
		if r.ToolName == "search" {
			searches = append(searches, r)
		}
	}
	require.Len(t, searches, 1)
	assert.Empty(t, searches[0].Error)
	assert.Equal(t, `{"lines":3}`, searches[0].Result)
	assert.Len(t, tt.search.args, 1)
}
