package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamtools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// TeamReply is what a member of a team replied before it pauses
// (CompositionExecutorDeps.TeamReply).
type TeamReply struct {
	// Team is the ID of the team on its board.
	Team string
	// Member is the member's ID, "lead-1", and Role the prompt it runs.
	Member string
	Role   string
	// Text is what it said. It may be empty: a member can wait without a word.
	Text string
	// Messages are the IDs of the messages it was given since its last reply.
	Messages []string
}

// metaTeamMessage is the Message.Meta key of a person's message to a member: its ID.
const metaTeamMessage = "_team_message"

// teamMember is a member of a team as this process runs it. One goroutine at a time uses it.
type teamMember struct {
	team   *teamRun
	id     string
	role   string
	number int // of its start
	turns  int // of its loop since then

	transcript []types.Message // of its whole life
	unanswered []string        // the messages it was given since it last replied
}

func (r *teamRun) newMember(due *team.Due) *teamMember {
	return &teamMember{team: r, id: due.Member, role: due.Role}
}

func (m *teamMember) organizes() bool {
	step := m.team.attempt.Step
	return m.id == m.team.lead() || step.Organize != nil && *step.Organize == team.OrganizeSelf
}

// apply gives the board a command of the member's runner, named by what.
func (m *teamMember) apply(ctx context.Context, what string, cmd *team.Command) (*team.Result, error) {
	cmd.ID = fmt.Sprintf("%s/%s/%d.%d/%s", m.team.id, m.id, m.number, m.turns, what)
	cmd.Member, cmd.Number = m.id, m.number
	res, err := m.team.board.Apply(ctx, m.team.id, cmd)
	switch {
	case errors.Is(err, team.ErrStale), errors.Is(err, team.ErrEnded), ctx.Err() != nil:
		return nil, errors.Join(err, ctx.Err())
	case err != nil:
		return nil, &boardError{err: err}
	}
	return res, nil
}

// run starts a member whose last start was after, and runs its loop until it pauses, or the
// team ends.
func (m *teamMember) run(ctx context.Context, after int) error {
	m.number, m.turns = after, 0
	res, err := m.apply(ctx, "start", &team.Command{Kind: team.DoStart})
	if err != nil || res.Refused != "" {
		return err // it has nothing to do any more
	}
	m.number = res.Number
	told := res.Delivery
	for {
		news, err := m.news(ctx, told)
		if err != nil {
			return err
		}
		done, err := m.untilItWaits(ctx, news)
		if done || err != nil {
			return err
		}
		if res, err = m.apply(ctx, "pause", &team.Command{Kind: team.DoPause}); err != nil {
			return err
		}
		if told = res.Delivery; told == nil {
			return nil
		}
	}
}

// untilItWaits runs the member's loop with news, and again for as long as the gate does not
// pass what it proposes. done is set when the team has ended.
func (m *teamMember) untilItWaits(ctx context.Context, news []types.Message) (done bool, err error) {
	for {
		m.turns++
		turn := &memberTurn{member: m, transcript: m.transcript, news: news}
		deps, step := m.deps(), m.step()
		reply, transcript, err := deps.execLLM(ctx, step, m.team.attempt.Input, &llmAttempt{member: turn})
		if err != nil {
			return false, err
		}
		m.transcript = transcript
		switch turn.finish {
		case teamtools.StatusFinished:
			return true, nil
		case teamtools.StatusChecking:
			feedback, err := m.gate(ctx, turn.proposed(transcript))
			if feedback == nil || err != nil {
				return true, err
			}
			news = []types.Message{*feedback}
		default:
			return false, m.reply(ctx, reply)
		}
	}
}

// deps are the step's for a turn of this member.
func (m *teamMember) deps() CompositionExecutorDeps {
	own := *m.team.deps
	own.CallOrigin.StepAttempt = m.team.id + "/" + m.id
	own.CallOrigin.Member = tools.MemberOrigin{Team: m.team.id, ID: m.id, Role: m.role, Number: m.number}
	own.member = &capability.TeamMember{ID: m.id, Role: m.role, Organizes: m.organizes()}
	if name := m.team.attempt.Step.OutputSchema; name != "" && own.SchemaResolver != nil {
		own.member.OutputSchema, _ = own.SchemaResolver(name) // the pack was checked for it
	}
	return own
}

// step is the member as an agent step of its own. Its ID is the key of a mock's replies.
func (m *teamMember) step() *composition.Step {
	return &composition.Step{ID: m.team.attempt.Step.ID + "/" + m.id, Kind: composition.KindAgent, PromptTask: m.role}
}

// reply hands over what the member said before it pauses.
func (m *teamMember) reply(ctx context.Context, said json.RawMessage) error {
	var text string
	_ = json.Unmarshal(said, &text) // of a step without output_schema, so it is a string
	hand := m.team.deps.TeamReply
	if hand != nil && (text != "" || len(m.unanswered) > 0) {
		if err := hand(ctx, &TeamReply{
			Team: m.team.id, Member: m.id, Role: m.role, Text: text, Messages: m.unanswered,
		}); err != nil {
			return fmt.Errorf("handing over a reply: %w", err)
		}
	}
	m.unanswered = nil
	return nil
}

// gate puts a proposed output to the step's gate. It returns what to tell the member when
// it has not passed, and nil when the team has ended.
func (m *teamMember) gate(ctx context.Context, output json.RawMessage) (*types.Message, error) {
	r := m.team
	r.mu.Lock()
	r.gates++
	n := r.gates
	r.mu.Unlock()
	verdict, err := r.deps.runGate(ctx, r.attempt, nil, output, n)
	cmd := &team.Command{Kind: team.DoGate, Gate: team.GatePassed}
	var final engine.NonRetryable
	switch {
	case err != nil && (endsTeam(err) || ctx.Err() != nil):
		return nil, err
	case err != nil:
		r.cause("", err)
		cmd.Gate, cmd.Reason = team.GateError, err.Error()
		if errors.As(err, &final) && final.NonRetryable() {
			cmd.Gate = team.GateDenied
		}
	case !verdict.passed:
		cmd.Gate, cmd.Output = team.GateFailed, json.RawMessage(verdict.text)
		if !json.Valid(cmd.Output) {
			cmd.Output, _ = json.Marshal(verdict.text)
		}
	}
	if _, err := m.apply(ctx, "gate", cmd); err != nil || cmd.Gate != team.GateFailed {
		return nil, err
	}
	return verdict.feedback(r.attempt.Gate), nil
}

// teamNews is what a member is told of its team, as JSON in a user message.
type teamNews struct {
	You    *teamPlace       `json:"you,omitempty"` // the first time
	Tasks  []string         `json:"tasks,omitempty"`
	Events []team.Event     `json:"events,omitempty"`
	Posts  []teamtools.Post `json:"posts,omitempty"` // those the others name
}

// teamPlace is a member's place in the team.
type teamPlace struct {
	ID       string       `json:"id"`
	Role     string       `json:"role"`
	Members  []teamFellow `json:"members"`
	Organize []team.Role  `json:"roles_you_can_add,omitempty"`
}

type teamFellow struct {
	ID   string `json:"id"`
	Role string `json:"role"`
}

// news is what the member is told as the messages its loop goes on with: what is new in the
// team, and then the messages of people, each as a user message of its own.
func (m *teamMember) news(ctx context.Context, told *team.Delivery) ([]types.Message, error) {
	var news teamNews
	var people []types.Message
	for i := range told.Events {
		e := &told.Events[i]
		if e.Kind != team.EventMessage {
			news.Events = append(news.Events, *e)
		} else if msg := m.personal(e); msg != nil {
			people = append(people, *msg)
		}
	}
	first := len(m.transcript) == 0
	if first {
		news.You, news.Tasks = m.place(told), told.Tasks
	}
	if !first && len(news.Events) == 0 {
		return people, nil
	}
	var err error
	if news.Posts, err = m.posts(ctx, &news); err != nil {
		return nil, err
	}
	return append([]types.Message{{
		Role: core.RoleUser, Content: jsonText(news), Meta: map[string]any{types.MetaTeamDelivery: true},
	}}, people...), nil
}

// personal is a person's message to the member, or nil when it has it already: it was cut
// off after it was given it.
func (m *teamMember) personal(e *team.Event) *types.Message {
	if !slices.Contains(m.unanswered, e.ID) {
		m.unanswered = append(m.unanswered, e.ID)
	}
	if slices.ContainsFunc(m.transcript, func(msg types.Message) bool { return msg.Meta[metaTeamMessage] == e.ID }) {
		return nil
	}
	return &types.Message{
		Role: core.RoleUser, Content: stepInputToText(e.Message), Meta: map[string]any{metaTeamMessage: e.ID},
	}
}

func (m *teamMember) place(told *team.Delivery) *teamPlace {
	place := &teamPlace{ID: m.id, Role: m.role}
	for i := range told.Members {
		place.Members = append(place.Members, teamFellow{ID: told.Members[i].ID, Role: told.Members[i].Role})
	}
	if m.organizes() && told.Team != nil {
		place.Organize = told.Team.Roles
	}
	return place
}

// posts are those that news names, so that the member need not read them first.
func (m *teamMember) posts(ctx context.Context, news *teamNews) ([]teamtools.Post, error) {
	ids := slices.Clone(news.Tasks)
	for i := range news.Events {
		if id := news.Events[i].Post; id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	found, err := m.team.board.Read(
		ctx, m.team.id, team.Reader{Member: m.id, Number: m.number}, &team.Query{IDs: ids})
	if err != nil {
		return nil, err
	}
	return teamtools.Posts(found), nil
}

// memberTurn is one run of a member's loop.
type memberTurn struct {
	member     *teamMember
	transcript []types.Message // before it
	news       []types.Message
	finish     string // the status of the team__finish that ended it
	finishID   string // and its ID
}

// configure has the provider stage run the loop of a member.
func (t *memberTurn) configure(cfg *ProviderConfig) {
	cfg.CallPlace = strconv.Itoa(t.member.number) + "." + strconv.Itoa(t.member.turns) + "."
	cfg.CallLog = &memberCalls{member: t.member}
	cfg.EndsTurn = t.ends
}

// ends reports whether a round ends the loop: the member waits, or its output was taken.
func (t *memberTurn) ends(results []types.Message) bool {
	waits := false
	for i := range results {
		res := results[i].ToolResult
		if res == nil || res.Error != "" {
			continue
		}
		switch res.Name {
		case teamtools.WaitTool:
			waits = true
		case teamtools.FinishTool:
			var is struct {
				Status string `json:"status"`
			}
			_ = json.Unmarshal([]byte(res.GetTextContent()), &is) // the tool's own
			t.finish, t.finishID = is.Status, res.ID
		}
	}
	return waits || t.finish != ""
}

// proposed is the output of the call to team__finish that was taken.
func (t *memberTurn) proposed(transcript []types.Message) json.RawMessage {
	for i := len(transcript) - 1; i >= 0; i-- {
		for _, call := range transcript[i].ToolCalls {
			if call.ID != t.finishID || call.Name != teamtools.FinishTool {
				continue
			}
			var args struct {
				Output json.RawMessage `json:"output"`
			}
			_ = json.Unmarshal(call.Args, &args) // the tool took them
			return args.Output
		}
	}
	return nil
}

// input is the turn's: what the member's conversation holds, and what is new. A member that
// has none begins with the goal, as goal has it.
func (t *memberTurn) input(goal *types.Message) []StreamElement {
	var elems []StreamElement
	for i := range t.transcript {
		msg := t.transcript[i]
		msg.Source = core.SourceStateStore
		elem := NewMessageElement(&msg)
		elem.Meta.FromHistory = true
		elems = append(elems, elem)
	}
	if len(t.transcript) == 0 && goal.Content != "" {
		elems = append(elems, NewMessageElement(goal))
	}
	for i := range t.news {
		elems = append(elems, NewMessageElement(&t.news[i]))
	}
	return elems
}

// memberCalls has the board keep a member's tool calls, so that posts can cite them. Its
// calls to the team's own tools are not among them.
type memberCalls struct{ member *teamMember }

// Starting implements CallLog.
func (c *memberCalls) Starting(ctx context.Context, calls []tools.ToolCall) ([]string, error) {
	ids := make([]string, len(calls))
	var starting []team.Call
	var at []int
	for i := range calls {
		if !strings.HasPrefix(calls[i].Name, composition.TeamToolPrefix) {
			starting, at = append(starting, team.Call{Tool: calls[i].Name, Status: team.CallStarted}), append(at, i)
		}
	}
	if len(starting) == 0 {
		return ids, nil
	}
	res, err := c.member.apply(ctx, "calls-"+calls[at[0]].Origin.CallKey, &team.Command{
		Kind: team.DoCalls, Calls: starting,
	})
	if err != nil {
		return nil, err
	}
	for i, id := range res.Calls {
		ids[at[i]] = id
	}
	return ids, nil
}

// Ended implements CallLog.
func (c *memberCalls) Ended(ctx context.Context, id string, end CallEnd) error {
	status := map[CallEnd]team.CallStatus{
		CallReturned: team.CallReturned, CallDenied: team.CallDenied, CallHeld: team.CallHeld,
	}[end]
	_, err := c.member.apply(ctx, id+"-"+string(end), &team.Command{
		Kind: team.DoCalls, Calls: []team.Call{{ID: id, Status: status}},
	})
	return err
}
