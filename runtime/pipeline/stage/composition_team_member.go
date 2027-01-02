package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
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

// TeamMessage is a person's message to a member of a team, as the host gave it to the board
// (CompositionExecutorDeps.TeamMessage).
type TeamMessage struct {
	// Team is the ID of the team on its board, and Member that of the member.
	Team   string
	Member string
	// ID is the message's: that of its team.DoMessage command.
	ID string
	// Message is the command's.
	Message json.RawMessage
}

// metaTeamMessages is the Message.Meta key of what people said to a member: the IDs of their
// messages, each as a JSON string and a line end.
const metaTeamMessages = "_team_messages"

// teamMember is a member of a team as this process runs it. One goroutine at a time uses it.
type teamMember struct {
	team   *teamRun
	id     string
	role   string
	number int // of its start
	turns  int // of its loop since then

	transcript []types.Message // of its whole life
	unanswered []string        // the messages it was given since it last replied
	said       string          // as it proposed an output whose gate has not passed yet
	results    []team.Event    // of its approved calls, which it is to be told
	stored     bool            // the host's store has had its conversation
	recalled   bool            // this start is the first one here
	unfinished bool            // it was handed back within a turn, and goes on with it
	handBack   <-chan struct{} // closed when its instance is to give it up, nil for never
	again      string          // what tells this start from another with the same Job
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
	res, boardErr := m.team.board.Apply(ctx, m.team.id, cmd)
	if err := hostError(ctx, boardErr); err != nil {
		return nil, err
	}
	if res.Refused != "" && cmd.Kind != team.DoStart {
		return nil, fmt.Errorf("%w: %s", errLeft, res.Refused) // the only thing they are refused for
	}
	return res, nil
}

// errLeft stops a member that has left the team while it ran.
var errLeft = errors.New("the member has left the team")

// hostError is the error of something a host gave the team, as a member is stopped with it:
// one of the host's own means that the team cannot be run on.
func hostError(ctx context.Context, err error) error {
	switch {
	case ctx.Err() != nil:
		return errors.Join(err, ctx.Err())
	case err == nil, isOver(err):
		return err
	}
	return &boardError{err: err}
}

// run starts a member whose last start was after, and runs its loop until it pauses, or the
// team ends.
func (m *teamMember) run(ctx context.Context, after int) error {
	m.number, m.turns = after, 0
	res, err := m.apply(ctx, "start"+m.again, &team.Command{Kind: team.DoStart})
	if err != nil || res.Refused != "" {
		return err // it has nothing to do any more
	}
	m.number = res.Number
	if err := m.recall(ctx); err != nil {
		return err
	}
	told := res.Delivery
	for told != nil {
		news, done, err := m.newsAndGate(ctx, told)
		if err != nil {
			return err
		}
		m.turns++                                     // before the pause below, which is another each time
		if !done && (len(news) > 0 || m.unfinished) { // or else what it was woken for is gone
			done, err = m.untilItWaits(ctx, news)
		}
		if done || err != nil {
			return err
		}
		if res, err = m.apply(ctx, "pause", &team.Command{Kind: team.DoPause}); err != nil {
			return err
		}
		told = res.Delivery
	}
	return nil
}

// newsAndGate is what the member is told, after it went on with the gate of its proposal if
// that was decided. done is set when the team has ended with it.
func (m *teamMember) newsAndGate(
	ctx context.Context, told *team.Delivery,
) (news []types.Message, done bool, err error) {
	if told.Proposal != nil { // another process may have made it
		m.team.mu.Lock()
		m.team.output, m.team.gates = told.Proposal.Output, told.Proposal.Number
		m.team.mu.Unlock()
	}
	if news, err = m.news(ctx, told); err != nil {
		return nil, false, err
	}
	i := slices.IndexFunc(told.Events, asksToSettle)
	if i < 0 {
		return news, false, nil
	}
	feedback, err := m.settle(ctx, &told.Events[i])
	switch {
	case errors.Is(err, errGateHeld):
		return news, false, nil
	case err != nil:
		return nil, false, err
	case feedback == nil:
		return nil, true, m.accepted(ctx)
	}
	return append([]types.Message{*feedback}, news...), false, m.takeBack(ctx)
}

// untilItWaits runs the member's loop with news, and again for as long as the gate does not
// pass what it proposes. done is set when the team has ended.
func (m *teamMember) untilItWaits(ctx context.Context, news []types.Message) (done bool, err error) {
	for ; ; m.turns++ {
		turn := &memberTurn{member: m, transcript: m.transcript, news: news}
		reply, err := m.turn(ctx, turn)
		switch {
		case err != nil:
			return false, err
		case turn.handedBack:
			return true, m.giveUp(ctx)
		case turn.held && turn.finish == "":
			return false, m.save(ctx, nil)
		case turn.finish == "":
			return false, m.reply(ctx, spoken(reply))
		case turn.finish != teamtools.StatusChecking:
			return true, m.reply(ctx, spoken(reply))
		}
		m.said = spoken(reply)
		if saveErr := m.save(ctx, nil); saveErr != nil {
			return true, saveErr
		}
		feedback, err := m.gate(ctx, false)
		switch {
		case errors.Is(err, errGateHeld):
			return false, nil
		case err != nil:
			return true, err
		case feedback == nil:
			return true, m.accepted(ctx)
		}
		if saveErr := m.takeBack(ctx); saveErr != nil {
			return true, saveErr
		}
		news = []types.Message{*feedback}
	}
}

// giveUp stores the member as it is between two calls of its model, and has it be due again.
func (m *teamMember) giveUp(ctx context.Context) error {
	if err := m.save(ctx, nil); err != nil {
		return err
	}
	_, err := m.apply(ctx, "hand-back", &team.Command{Kind: team.DoHandBack})
	return err
}

// turn runs the member's loop once, and keeps its conversation. t.held is set when calls it
// made wait for a decision.
func (m *teamMember) turn(ctx context.Context, t *memberTurn) (json.RawMessage, error) {
	own := m.deps(m.number)
	if err := own.overBudget(); err != nil { // the others may have reached the limit since
		return nil, err
	}
	deps, holds := m.holding(&own)
	reply, transcript, err := deps.execLLM(ctx, m.step(), m.team.attempt.Input, &llmAttempt{member: t, holds: holds})
	var pending *callsPendingError
	if errors.As(err, &pending) {
		t.ends(lastResults(transcript)) // a round with a call that waits does not ask
		m.hold(pending, t.calls, transcript)
		m.results, t.held, t.handedBack, m.unfinished = nil, true, false, false
		return nil, nil
	}
	if err == nil {
		m.transcript, m.results, m.unfinished = transcript, nil, t.handedBack
	}
	return reply, err
}

// deps are the step's for a turn of this member.
func (m *teamMember) deps(number int) CompositionExecutorDeps {
	own := *m.team.deps
	own.CallOrigin.Member = tools.MemberOrigin{Team: m.team.id, ID: m.id, Role: m.role, Number: number}
	own.member = &capability.TeamMember{ID: m.id, Role: m.role, Organizes: m.organizes()}
	own.Emitter = own.Emitter.For(own.maker())
	if name := m.team.attempt.Step.OutputSchema; name != "" && own.SchemaResolver != nil {
		own.member.OutputSchema, _ = own.SchemaResolver(name) // the pack was checked for it
	}
	return own
}

// step is the member as an agent step of its own. Its ID is the key of a mock's replies.
func (m *teamMember) step() *composition.Step {
	return &composition.Step{
		ID: m.team.attempt.Step.ID + "/" + m.id, Kind: composition.KindAgent,
		PromptTask: m.role, Input: m.team.attempt.Step.Goal,
	}
}

// teamPrompt is what a member's system prompt ends with, and "" for any other step.
func (deps CompositionExecutorDeps) teamPrompt() string {
	switch {
	case deps.member == nil:
		return ""
	case deps.TeamPrompt != nil:
		return deps.TeamPrompt(deps.member)
	}
	return DefaultTeamPrompt(deps.member.Organizes)
}

const teamPromptAll = `You are a member of a team that works on one goal and shares a board. The others see ` +
	`only what is on the board, not your replies or your tool results.
- Post what they need to know, once. A fact cites the tool call that shows it, by the call_id its result begins with.
- When you have a task, do that task and no other. Post your result and cite the task by its post ID. ` +
	`Whoever created the task is told, and closes it.
- When you are done, call team__wait. You are told when something concerns you.`

const teamPromptWorker = `
- Another member divides the goal into tasks. If you have no task, call team__wait at once, before anything else: ` +
	`you are given one, or told of one to claim. Do not work on the whole goal by yourself.`

const teamPromptOrganizer = `
- You organize the team. Divide the goal into separate tasks and give each to a member with ` +
	`team__assign. Members who are in the team already come first; add one only when all have a task. Then call ` +
	`team__wait: you are told when a member posts about a task of yours, or stops or leaves with one.
- Close each task with team__close once its result is on the board, as done, or as dropped if it is not needed any ` +
	`more. Call team__wait in the same round if nothing else is left to do. To ask its holder for ` +
	`more, post a question that cites the task.
- When the board supports an answer, propose it with team__finish. That ends the team.`

// DefaultTeamPrompt is what is added to the system prompt of a member of a team, one that
// organizes it or one that does not, unless the host has its own
// (CompositionExecutorDeps.TeamPrompt).
func DefaultTeamPrompt(organizes bool) string {
	if organizes {
		return teamPromptAll + teamPromptOrganizer
	}
	return teamPromptAll + teamPromptWorker
}

// reply hands over what the member said before it pauses. It is stored first, so that the
// next start can hand it over if this one is cut off.
func (m *teamMember) reply(ctx context.Context, text string) error {
	reply := &teamhost.Reply{Text: text, Messages: m.unanswered}
	m.unanswered = nil
	if text == "" && len(reply.Messages) == 0 {
		return m.save(ctx, nil)
	}
	if err := m.save(ctx, reply); err != nil {
		return err
	}
	return m.handOver(ctx, reply)
}

// accepted hands over what the member said with the output that ended the team.
func (m *teamMember) accepted(ctx context.Context) error {
	said := m.said
	m.said = ""
	return m.reply(ctx, said)
}

// takeBack drops what the member said with an output that its gate did not pass.
func (m *teamMember) takeBack(ctx context.Context) error {
	if m.said == "" {
		return nil
	}
	m.said = ""
	return m.save(ctx, nil)
}

// spoken is the reply of a step without output_schema, which is a string.
func spoken(reply json.RawMessage) string {
	var text string
	_ = json.Unmarshal(reply, &text) // none is no text
	return text
}

// handOver gives the host a reply that is stored.
func (m *teamMember) handOver(ctx context.Context, reply *teamhost.Reply) error {
	deps := m.team.deps
	if len(reply.Messages) > 0 {
		deps.collected.addReply(reply.Text)
	}
	if deps.TeamReply != nil {
		if err := deps.TeamReply(ctx, &TeamReply{
			Team: m.team.id, Member: m.id, Role: m.role, Text: reply.Text, Messages: reply.Messages,
		}); err != nil {
			return hostError(ctx, fmt.Errorf("handing over a reply: %w", err))
		}
	}
	return m.save(ctx, nil)
}

// gate puts the output the member proposed, as the board took it, to the step's gate. It
// returns what to tell the member when it has not passed, and nil when the team has ended.
//
// approved is set for a gate whose call the host has approved already.
func (m *teamMember) gate(ctx context.Context, approved bool) (*types.Message, error) {
	r := m.team
	r.mu.Lock()
	n, output := r.gates, r.output
	r.mu.Unlock()
	deps, holds := r.deps.holding(r.runs, r.attempt.Key(), n)
	if approved {
		deps.ApprovalGate, deps.ApprovalChecker = nil, nil
	}
	verdict, err := deps.runGate(ctx, r.attempt, holds, output, n)
	var pending *callsPendingError
	if errors.As(err, &pending) {
		call := pending.calls[0]
		call.Member = m.id
		call.Pending.Member, call.Pending.Step = m.id, r.attempt.Step.ID
		r.wait(call)
		if _, err = m.apply(ctx, "gate", &team.Command{
			Kind: team.DoGate, Gate: team.GateHeld,
			Calls: []team.Call{{Tool: call.Pending.ToolName, CallKey: call.Pending.CallKey}},
		}); err == nil {
			err = errGateHeld
		}
		return nil, err
	}
	return m.judge(ctx, verdict, err)
}

// errGateHeld has a member wait for the gate of its proposal.
var errGateHeld = errors.New("the gate waits for a decision")

// judge tells the board what a call of the gate came to, and returns what gate does.
func (m *teamMember) judge(ctx context.Context, verdict *gateVerdict, err error) (*types.Message, error) {
	r := m.team
	cmd := &team.Command{Kind: team.DoGate, Gate: team.GatePassed}
	if err == nil {
		if cmd.Output = json.RawMessage(verdict.text); !json.Valid(cmd.Output) {
			cmd.Output, _ = json.Marshal(verdict.text)
		}
	}
	var final engine.NonRetryable
	switch {
	case err != nil && (endsTeam(err) || ctx.Err() != nil || errors.As(err, new(*boardError))):
		return nil, err
	case err != nil:
		r.cause("", err)
		cmd.Gate, cmd.Reason, cmd.Cause = team.GateError, err.Error(), causeOf(err)
		if errors.As(err, &final) && final.NonRetryable() {
			cmd.Gate = team.GateDenied
		}
	case !verdict.passed:
		cmd.Gate = team.GateFailed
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
// team, and then the messages of people, which are not marked as the runtime's.
func (m *teamMember) news(ctx context.Context, told *team.Delivery) ([]types.Message, error) {
	var news teamNews
	var people []types.Message
	for i := range told.Events {
		msg, err := m.take(ctx, &told.Events[i], &news)
		if err != nil {
			return nil, err
		}
		if msg != nil {
			people = append(people, *msg)
		}
	}
	if len(people) > 0 { // the board may not list them again once the member ends the team
		if err := m.save(ctx, nil); err != nil {
			return nil, err
		}
	}
	news.Events = append(slices.Clone(m.results), news.Events...)
	first := len(m.transcript) == 0
	if first {
		news.You, news.Tasks = m.place(told), told.Tasks
	}
	var err error
	if news.Posts, err = m.posts(ctx, &news); err != nil {
		return nil, err
	}
	if !first && len(news.Events) == 0 && len(news.Posts) == 0 {
		return people, nil
	}
	return append([]types.Message{{
		Role: core.RoleUser, Content: jsonText(news), Meta: map[string]any{types.MetaTeamDelivery: true},
	}}, people...), nil
}

// take adds an event to news, or returns what a person said. It runs a call that was approved
// first, and tells what came of it. What asks the member to go on with its gate is left to
// newsAndGate.
func (m *teamMember) take(ctx context.Context, e *team.Event, news *teamNews) (*types.Message, error) {
	switch {
	case asksToSettle(*e):
		return nil, nil //nolint:nilnil // it is no news
	case e.Kind == team.EventMessage:
		return m.personal(ctx, e)
	case e.Call != nil && m.hasResult(e.Call.ID):
		return nil, m.alreadyRan(ctx, e.Call)
	case e.Kind == team.EventDecided && e.Call.Status == team.CallApproved:
		return nil, m.finishApproved(ctx, e)
	}
	if e.Kind == team.EventGate { // it did not pass: what was said with the output is void
		m.said = ""
	}
	told := *e
	if told.Call != nil && told.Call.CallKey != "" { // the host's
		call := *told.Call
		call.CallKey, told.Call = "", &call
	}
	news.Events = append(news.Events, told)
	return nil, nil //nolint:nilnil // it is in news
}

// asksToSettle reports whether an event asks the member to go on with the gate of its proposal.
func asksToSettle(e team.Event) bool { return e.Kind == team.EventGate && e.Gate == "" }

// personal is a person's message to the member, or nil when it is gone, or the member has it
// already: it was cut off after it was given it. If it has not answered it, it is among
// unanswered.
func (m *teamMember) personal(ctx context.Context, e *team.Event) (*types.Message, error) {
	id := jsonText(e.ID) + "\n"
	known := slices.ContainsFunc(m.transcript, func(msg types.Message) bool {
		ids, _ := msg.Meta[metaTeamMessages].(string)
		return strings.Contains("\n"+ids, "\n"+id)
	})
	if known {
		return nil, nil //nolint:nilnil // it has it
	}
	msg := &types.Message{Role: core.RoleUser, Meta: map[string]any{metaTeamMessages: id}}
	if look := m.team.deps.TeamMessage; look == nil {
		msg.Parts = partsOf(e.Message)
	} else {
		parts, err := look(ctx, &TeamMessage{Team: m.team.id, Member: m.id, ID: e.ID, Message: e.Message})
		if err != nil {
			return nil, hostError(ctx, fmt.Errorf("looking up a message: %w", err))
		}
		msg.Parts = parts
	}
	if len(msg.Parts) == 0 {
		return nil, nil //nolint:nilnil // it is gone
	}
	if !slices.Contains(m.unanswered, e.ID) {
		m.unanswered = append(m.unanswered, e.ID)
	}
	return msg, nil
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

// posts are those that news names, so that the member need not read them first, and those of its
// own that a process which was cut off has left it without.
func (m *teamMember) posts(ctx context.Context, news *teamNews) ([]teamtools.Post, error) {
	ids := slices.Clone(news.Tasks)
	for i := range news.Events {
		if id := news.Events[i].Post; id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	var posts []teamtools.Post
	var err error
	if len(ids) > 0 {
		posts, err = m.read(ctx, &team.Query{IDs: ids})
	}
	if err != nil || !m.recalled {
		return posts, err
	}
	m.recalled = false
	own, err := m.read(ctx, &team.Query{Author: m.id})
	for i := range own {
		if !slices.Contains(ids, own[i].ID) && !m.mentions(own[i].ID) {
			posts = append(posts, own[i])
		}
	}
	return posts, err
}

// mentions reports whether the member's conversation has a post. One of its own is not there
// when the turn that wrote it was cut off, or the conversation was lost.
func (m *teamMember) mentions(post string) bool {
	return slices.ContainsFunc(m.transcript, func(msg types.Message) bool {
		return strings.Contains(msg.GetContent(), jsonText(post)) ||
			msg.ToolResult != nil && strings.Contains(msg.ToolResult.GetTextContent(), jsonText(post))
	})
}

func (m *teamMember) read(ctx context.Context, q *team.Query) ([]teamtools.Post, error) {
	found, boardErr := m.team.board.Read(ctx, m.team.id, team.Reader{Member: m.id, Number: m.number}, q)
	if err := hostError(ctx, boardErr); err != nil {
		return nil, err
	}
	return teamtools.Posts(found), nil
}

// memberTurn is one run of a member's loop.
type memberTurn struct {
	member     *teamMember
	transcript []types.Message // before it
	news       []types.Message
	calls      *memberCalls
	held       bool   // some of its calls wait for a decision
	handedBack bool   // its instance gives it up
	finish     string // the status of the team__finish that ended it, or statusRetired
	rounds     int    // that its model has left, when there is a limit
}

// statusRetired is the end of the turn of a member that has retired itself.
const statusRetired = "retired"

// configure has the provider stage run the loop of a member.
func (t *memberTurn) configure(cfg *ProviderConfig) {
	cfg.CallPlace = strconv.Itoa(t.member.number) + "." + strconv.Itoa(t.member.turns) + "."
	t.calls = &memberCalls{member: t.member}
	cfg.CallLog = t.calls
	cfg.EndsTurn = t.ends
	cfg.InOrder = func(tool string) bool { return strings.HasPrefix(tool, composition.TeamToolPrefix) }
}

// ends reports whether a round ends the loop: the member waits, or its output was taken.
func (t *memberTurn) ends(results []types.Message) bool {
	t.rounds--
	waits, failed := false, false
	for i := range results {
		res := results[i].ToolResult
		if res == nil {
			continue
		}
		if res.Error != "" {
			failed = true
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
			t.finish = is.Status
		case teamtools.RetireTool:
			var out struct {
				Member string `json:"member"`
			}
			_ = json.Unmarshal([]byte(res.GetTextContent()), &out) // the tool's own
			if out.Member == t.member.id && t.finish == "" {
				t.finish = statusRetired
			}
		}
	}
	// A member that asked to wait did not know that another of its calls would fail. It waits
	// all the same if it has no round left to be told in.
	if waits && (!failed || t.rounds == 0) || t.finish != "" {
		return true
	}
	t.handedBack = closed(t.member.handBack)
	return t.handedBack
}

// lastResults are the tool results that a transcript ends with.
func lastResults(transcript []types.Message) []types.Message {
	n := len(transcript)
	for n > 0 && transcript[n-1].Role == core.RoleTool {
		n--
	}
	return transcript[n:]
}

// input is the turn's: what the member's conversation holds, and what is new. A member that
// has none begins with the goal, as goal has it.
//
// What people said comes last and in one message, the goal too: an input guardrail reads the
// last message, and has to have all of it.
func (t *memberTurn) input(goal *types.Message) []StreamElement {
	var elems []StreamElement
	for i := range t.transcript {
		msg := t.transcript[i]
		msg.Source = core.SourceStateStore
		elem := NewMessageElement(&msg)
		elem.Meta.FromHistory = true
		elems = append(elems, elem)
	}
	var people []types.Message
	if len(t.transcript) == 0 && goal.Content != "" {
		people = append(people, *goal)
	}
	for i := range t.news {
		if msg := &t.news[i]; msg.FromRuntime() {
			elems = append(elems, NewMessageElement(msg))
		} else {
			people = append(people, *msg)
		}
	}
	if len(people) > 0 {
		elems = append(elems, NewMessageElement(asOne(people)))
	}
	return elems
}

// asOne is what people said, as one message.
func asOne(people []types.Message) *types.Message {
	if len(people) == 1 {
		return &people[0]
	}
	said := types.Message{Role: core.RoleUser}
	ids := ""
	for i := range people {
		parts := people[i].Parts
		if len(parts) == 0 {
			parts = []types.ContentPart{types.NewTextPart(people[i].Content)}
		}
		if i > 0 {
			said.Parts = append(said.Parts, types.NewTextPart("\n\n"))
		}
		said.Parts = append(said.Parts, parts...)
		more, _ := people[i].Meta[metaTeamMessages].(string)
		ids += more
	}
	said.Meta = map[string]any{metaTeamMessages: ids}
	return &said
}

// memberCalls has the board keep a member's tool calls, so that posts can cite them. Its
// calls to the team's own tools are not among them.
type memberCalls struct {
	member *teamMember

	mu   sync.Mutex
	made map[string]tools.ToolCall // by the board's ID
	held []memberHeld
}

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
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.made == nil {
		c.made = map[string]tools.ToolCall{}
	}
	for i, id := range res.Calls {
		ids[at[i]], c.made[id] = id, calls[at[i]]
	}
	return ids, nil
}

// Ended implements CallLog.
func (c *memberCalls) Ended(ctx context.Context, id string, end CallEnd) error {
	status := map[CallEnd]team.CallStatus{
		CallReturned: team.CallReturned, CallDenied: team.CallDenied, CallHeld: team.CallHeld,
	}[end]
	call := team.Call{ID: id, Status: status}
	if end == CallHeld {
		c.mu.Lock()
		made := c.made[id]
		c.held = append(c.held, memberHeld{teamCall: id, callID: made.ID, tool: made.Name})
		c.mu.Unlock()
		call.Args, call.CallKey = types.NormalizeRawMessage(made.Args), made.Origin.CallKey
	}
	_, err := c.member.apply(ctx, id+"-"+string(end), &team.Command{Kind: team.DoCalls, Calls: []team.Call{call}})
	return err
}
