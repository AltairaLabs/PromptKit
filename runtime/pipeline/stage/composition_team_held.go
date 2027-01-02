package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// pausedTeam is a team in which nobody can go on until a call is decided, as it is stored with
// its run.
type pausedTeam struct {
	Lead string `json:"lead"`
	// Entries are the team's, when its board was the run's own.
	Entries []team.Entry             `json:"entries,omitempty"`
	Members map[string]*pausedMember `json:"members"`
	Gates   int                      `json:"gates,omitempty"`
	Output  json.RawMessage          `json:"output,omitempty"` // the last proposal the board took
	Record  TeamRecord               `json:"record"`
	// Ran are the calls approved on the board that have run, and whose members are still to
	// be told, by the board's ID.
	Ran map[string]ranCall `json:"ran,omitempty"`
}

// ranCall is an approvedCall as it is stored.
type ranCall struct {
	Output json.RawMessage `json:"output"`
	// Logged reports that the board knows that it returned. It does not when the member had
	// paused by then.
	Logged bool `json:"logged,omitempty"`
}

// pausedMember is a teamMember as it is stored.
type pausedMember struct {
	Role       string          `json:"role"`
	Number     int             `json:"number"`
	Transcript []types.Message `json:"transcript,omitempty"`
	Unanswered []string        `json:"unanswered,omitempty"`
	Said       string          `json:"said,omitempty"`
}

// teamSaid is what a person said to a member of a team that waits.
type teamSaid struct {
	key     string // of the attempt that is the team
	id      string
	member  string
	message json.RawMessage
}

// saidParts is a person's message that is more than text, as the board has it.
type saidParts struct {
	Parts []types.ContentPart `json:"parts"`
}

// teamToTell is the run that paused holds, to go on with msg for a member of its team, or nil
// when it waits for no team: a message then starts a run of its own.
func teamToTell(
	comp *composition.Composition, paused *types.Message, answers map[string]*callAnswer, msg *types.Message,
) (*compositionRun, error) {
	run, err := pausedRun(comp, paused, answers)
	if err != nil || run == nil {
		if errors.Is(err, ErrCompositionChanged) {
			err = nil // it is abandoned, as any run whose composition has changed
		}
		return nil, err
	}
	to, _ := msg.Meta[types.MetaTeamMember].(string)
	said, err := run.addressee(to)
	if said == nil || err != nil {
		return nil, err
	}
	if said.id = msg.ID(); said.id == "" {
		said.id = types.NewMessageID()
	}
	var content any = msg.GetContent()
	if slices.ContainsFunc(msg.Parts, func(p types.ContentPart) bool { return p.Type != types.ContentTypeText }) {
		content = saidParts{Parts: msg.Parts}
	}
	if said.message, err = json.Marshal(content); err != nil {
		return nil, fmt.Errorf("a message for the team: %w", err)
	}
	run.said = said
	return run, nil
}

// TellsPausedTeam reports whether msg, sent while the run that held pauses waits, is for a member
// of a team in it. The run goes on then, and still waits for what it waited for. Any other message
// gives the run up.
func TellsPausedTeam(comp *composition.Composition, held, msg *types.Message) bool {
	if comp == nil || held == nil {
		return false
	}
	run, err := teamToTell(comp, held, nil, msg)
	return run != nil || err != nil // it fails for a member that is not there, and the run waits on
}

// addressee is the member of a team that waits whom a message is for: to is its ID, which can
// have its step before it, "find_cause/worker-2", and is empty for the lead of the first such
// team. It is nil when no team waits.
func (r *compositionRun) addressee(to string) (*teamSaid, error) {
	step, member := "", to
	if i := strings.LastIndex(to, "/"); i >= 0 {
		step, member = to[:i], to[i+1:]
	}
	waits := false
	for _, key := range slices.Sorted(maps.Keys(r.Waiting)) {
		paused := r.Waiting[key].Team
		if paused == nil || step != "" && step != engine.StepOfKey(key) {
			continue
		}
		waits = true
		if member == "" {
			return &teamSaid{key: key, member: paused.Lead}, nil
		}
		if paused.Members[member] != nil {
			return &teamSaid{key: key, member: member}, nil
		}
	}
	if !waits && step == "" {
		return nil, nil //nolint:nilnil // no team waits
	}
	return nil, fmt.Errorf("no team that waits has a member %q", to)
}

// partsOf is what a person's message says, when the host has not kept it itself.
func partsOf(message json.RawMessage) []types.ContentPart {
	var said saidParts
	if json.Unmarshal(message, &said) == nil && len(said.Parts) > 0 {
		return said.Parts
	}
	return []types.ContentPart{types.NewTextPart(stepInputToText(message))}
}

// restore has the runner go on with a team that was paused: with its members, what was
// decided and what people said since.
func (r *teamRun) restore(ctx context.Context, answered *waitingCalls) error {
	paused := answered.Team
	r.gates, r.output, r.record = paused.Gates, paused.Output, paused.Record
	for id, was := range paused.Members {
		r.members[id] = &teamMember{
			team: r, id: id, role: was.Role, number: was.Number,
			transcript: was.Transcript, unanswered: was.Unanswered, said: was.Said,
		}
	}
	for id, was := range paused.Ran {
		r.decided[id] = &approvedCall{ran: true, logged: was.Logged, output: was.Output}
	}
	for i := range answered.Calls {
		call := answered.Calls[i]
		if call.Answer == nil {
			r.waiting = append(r.waiting, call)
			continue
		}
		if err := r.decide(ctx, &call); err != nil {
			return err
		}
	}
	said := r.runs.said
	if said == nil || said.key != r.attempt.Key() {
		return nil
	}
	res, err := r.board.Apply(ctx, r.id, &team.Command{
		ID: said.id, Kind: team.DoMessage, Member: said.member, Message: said.message,
	})
	if err == nil && res.Refused != "" {
		// Another attempt would drop the team that waits, and start one that waits for nobody.
		err = &stepInputError{err: fmt.Errorf("a message for %s: %s", said.member, res.Refused)}
	}
	return err
}

// decide gives the board the answer to a held call.
func (r *teamRun) decide(ctx context.Context, call *waitingCall) error {
	decision := &team.Decision{}
	output, err := answeredCall(call.Pending.ToolName, call.Answer)
	var refused *recordedFailure
	switch {
	case err == nil:
		decision.Output = output
	case errors.As(err, &refused) && !refused.outcome.Final && !refused.outcome.Budget && !call.Gate:
		decision.Output = failedOutput(call.Answer.Result.Error) // it ran, and failed
	default:
		decision.Denied, decision.Reason = true, call.Answer.Result.GetTextContent()
		if decision.Reason == "" {
			decision.Reason = call.Answer.Result.Error
		}
	}
	if call.Gate && err != nil {
		r.cause("", fmt.Errorf("exit gate: %w", err))
	}
	res, err := r.board.Apply(ctx, r.id, &team.Command{
		ID: r.id + "/decide-" + call.ID, Kind: team.DoDecide, Target: call.TeamCall, Decision: decision,
	})
	if err == nil && res.Refused != "" && len(decision.Output) > 0 {
		// It was decided on the board as well, and that stands. If it was approved there, this
		// is what came of it: it is not to run again.
		r.mu.Lock()
		defer r.mu.Unlock()
		if call.Gate {
			r.gated = decision.Output
		} else if r.decided[call.TeamCall] == nil {
			r.decided[call.TeamCall] = &approvedCall{ran: true, output: decision.Output}
		}
	}
	return err
}

// failedOutput is what a member is told of a call that failed.
func failedOutput(why string) json.RawMessage {
	raw, _ := json.Marshal(map[string]string{"error": why}) // of strings
	return raw
}

// pause is what becomes of a team in which nobody runs or is due: the error that has the run
// wait for its calls to be decided, with the team as it is, or nil when somebody can go on
// after all. r is locked.
func (r *teamRun) pause(ctx context.Context) error {
	if r.working > 0 {
		return nil // a call that was approved on the board still runs, and wakes the runner
	}
	held, err := r.board.Held(ctx, r.id)
	if err != nil {
		return err
	}
	// The host may have decided some on the board itself, just now too.
	due, err := r.board.Due(ctx, r.id)
	if err != nil {
		return err
	}
	if len(due) > 0 {
		r.enqueue(due)
		r.wake()
		return nil
	}
	r.keepHeld(held)
	if len(r.waiting) == 0 {
		return errTeamWaits // for one that the host decides on its own board
	}
	paused := &pausedTeam{
		Lead: r.lead(), Members: map[string]*pausedMember{}, Gates: r.gates, Output: r.output, Record: r.record,
		Ran: map[string]ranCall{},
	}
	for id, a := range r.decided {
		if a.ran && !a.told {
			paused.Ran[id] = ranCall{Output: a.output, Logged: a.logged}
		}
	}
	for id, m := range r.members {
		paused.Members[id] = &pausedMember{Role: m.role, Number: m.number}
		if !m.stored { // or it is there
			paused.Members[id].Transcript = types.StripReasoning(m.transcript)
			paused.Members[id].Unanswered, paused.Members[id].Said = m.unanswered, m.said
		}
	}
	if r.journal != nil {
		if paused.Entries, err = r.journal.Load(ctx, r.id, 0); err != nil {
			return err
		}
	}
	// In an order that hangs on nothing but who waits.
	slices.SortStableFunc(r.waiting, func(a, b waitingCall) int {
		return slices.Compare(r.place(a.Member), r.place(b.Member))
	})
	return &callsPendingError{calls: r.waiting, pause: r.pauses + 1, team: paused}
}

// keepHeld drops the calls that are not among held any more. r is locked.
func (r *teamRun) keepHeld(held []team.HeldCall) {
	var kept, gone []waitingCall
	for i := range r.waiting {
		c := r.waiting[i]
		if slices.ContainsFunc(held, func(h team.HeldCall) bool { return isHeld(&h, &c) }) {
			kept = append(kept, c)
		} else {
			gone = append(gone, c)
		}
	}
	r.waiting = kept
	r.giveUp(gone, decidedOnBoard)
}

const decidedOnBoard = "it was decided on the team's board"

// giveUp notes calls that the run no longer waits for, and why. Of one that ran, what its
// member did has the record.
func (r *teamRun) giveUp(calls []waitingCall, why string) {
	for i := range calls {
		c := &calls[i]
		if a := r.decided[c.TeamCall]; !c.Gate && a != nil && a.ran {
			c.ran = true
		}
	}
	r.runs.giveUp(calls, why)
}

// place is where a member stands among those that were started, by when it joined.
func (r *teamRun) place(id string) []int { return []int{slices.Index(r.joined, id)} }

// hold keeps the calls of a member that wait for a decision, and has its conversation go on
// without them: each has a result that says so, and what comes of it is told later.
func (m *teamMember) hold(pending *callsPendingError, calls *memberCalls, transcript []types.Message) {
	m.transcript = transcript
	for i := range pending.calls {
		call := pending.calls[i]
		call.Member, call.TeamCall = m.id, calls.take(&call)
		call.Pending.Member, call.Pending.Step = m.id, m.team.attempt.Step.ID
		told := call.Pending.ToolResult
		told.ID = call.CallID
		m.transcript = append(m.transcript, types.NewToolResultMessage(told))
		m.team.wait(call)
	}
}

// wait keeps a call that waits for a decision.
func (r *teamRun) wait(call waitingCall) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.waiting = slices.DeleteFunc(r.waiting, func(c waitingCall) bool { // a gate that waits again
		return c.Gate && call.Gate && c.Member == call.Member
	})
	r.waiting = append(r.waiting, call)
}

// memberHeld is a call of a member that is held, as its board and its model know it.
type memberHeld struct {
	teamCall, callID, tool string
}

// take is the ID that the board has a held call under.
func (c *memberCalls) take(call *waitingCall) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	i := slices.IndexFunc(c.held, func(h memberHeld) bool {
		return h.callID == call.CallID && h.tool == call.Pending.ToolName
	})
	if i < 0 {
		return ""
	}
	id := c.held[i].teamCall
	c.held = slices.Delete(c.held, i, i+1)
	return id
}

// key names the member's work within the run.
func (m *teamMember) key() string {
	return strings.TrimPrefix(m.team.id, m.team.runs.ID+"/") + "/" + m.id
}

// holding is deps with what makes the calls they hold those of this member.
func (m *teamMember) holding(deps *CompositionExecutorDeps) (CompositionExecutorDeps, *stepHolds) {
	const turnsOfAStart = 1 << 16
	return deps.holding(m.team.runs, m.key(), m.number*turnsOfAStart+m.turns)
}

// approvedCall is a call of a member that the host approved on the board. It runs once.
type approvedCall struct {
	mu     sync.Mutex
	ran    bool
	logged bool // that it returned
	told   bool // to its member
	tool   string
	output json.RawMessage
	err    error // that ends the member, or the team
}

// approved returns a call of the member that was approved, the same one each time.
func (r *teamRun) approved(id string) *approvedCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.decided[id] == nil {
		r.decided[id] = &approvedCall{}
	}
	return r.decided[id]
}

// runDecided runs a call that was just approved if its member runs, which has taken a turn
// while the call waited. Any other member runs its call as it starts for the decision. r is
// locked.
func (r *teamRun) runDecided(id string) {
	i := slices.IndexFunc(r.waiting, func(c waitingCall) bool { return c.TeamCall == id })
	if i < 0 || r.running[r.waiting[i].Member] == nil {
		return
	}
	m, ctx := r.members[r.waiting[i].Member], r.ctx
	call := team.Call{ID: id, Tool: r.waiting[i].Pending.ToolName, Args: r.waiting[i].Pending.RawArgs}
	r.working++
	r.work.Go(func() {
		_, _ = m.runApproved(ctx, &call) // the member is told, and tries again if it could not
		r.mu.Lock()
		r.working--
		r.mu.Unlock()
		r.wake()
	})
}

// runApproved runs a call of the member that the host approved, unless it has run, and
// returns its output. With a store, the board is told that it returned only once the output is
// there (finishApproved).
func (m *teamMember) runApproved(ctx context.Context, call *team.Call) (json.RawMessage, error) {
	a := m.team.approved(call.ID)
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ran {
		if err := m.logApproved(ctx, call.ID, team.CallStarted); err != nil {
			return nil, err
		}
		a.ran, a.tool = true, call.Tool
		a.output, a.err = m.callApproved(ctx, call, m.lastStart())
	}
	if a.err != nil {
		return nil, a.err
	}
	if m.team.deps.TeamConversations == nil {
		if err := m.logReturned(ctx, call.ID, a); err != nil {
			return nil, err
		}
	}
	return a.output, nil
}

// returned tells the board that an approved call returned, and notes that its member is told.
func (m *teamMember) returned(ctx context.Context, id string) error {
	a := m.team.approved(id)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.told = true
	return m.logReturned(ctx, id, a)
}

// logReturned tells the board that a returned, once. a is locked.
func (m *teamMember) logReturned(ctx context.Context, id string, a *approvedCall) error {
	if a.logged {
		return nil
	}
	err := m.logApproved(ctx, id, team.CallReturned)
	a.logged = err == nil
	return err
}

func (m *teamMember) lastStart() int {
	m.team.mu.Lock()
	defer m.team.mu.Unlock()
	return m.team.numbers[m.id]
}

// logApproved has the board keep what an approved call has come to.
func (m *teamMember) logApproved(ctx context.Context, id string, status team.CallStatus) error {
	number := m.lastStart()
	res, err := m.team.board.Apply(ctx, m.team.id, &team.Command{
		ID: fmt.Sprintf("%s/%s/%d/%s-%s", m.team.id, m.id, number, id, status), Kind: team.DoCalls,
		Member: m.id, Number: number, Calls: []team.Call{{ID: id, Status: status}},
	})
	if err == nil && res.Refused != "" {
		err = fmt.Errorf("%w: %s", errLeft, res.Refused)
	}
	return hostError(ctx, err)
}

// callApproved makes the call itself.
func (m *teamMember) callApproved(ctx context.Context, call *team.Call, number int) (json.RawMessage, error) {
	own := m.deps(number)
	own.ApprovalGate, own.ApprovalChecker = nil, nil
	own.CallOrigin.StepAttempt = m.team.runs.dispatchKey(m.key())
	own.collected = &turnCollector{}
	_, text, err := own.callForStep(ctx, &stepCall{tool: call.Tool, args: call.Args, place: call.ID}, nil)
	did := own.collected.take()
	for i := range did.calls {
		did.calls[i].MadeBy.Call = call.ID
	}
	m.team.deps.collected.addRecord(&did)
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil && (endsTeam(err) || errors.As(err, new(*boardError))): // it may have run
		return nil, err
	case err != nil:
		return failedOutput(err.Error()), nil
	}
	return textOrJSON(text), nil // as a model reads it
}

// settle goes on with the gate of the member's proposal that was held, once it was decided:
// it returns what gate does.
func (m *teamMember) settle(ctx context.Context, e *team.Event) (feedback *types.Message, err error) {
	m.team.mu.Lock()
	proposed, output := m.team.output, e.Output
	if len(output) == 0 {
		output = m.team.gated
	}
	m.team.gated = nil
	m.team.mu.Unlock()
	if e.Call != nil && e.Call.Status == team.CallUnknown {
		output = nil // it is the proposal: nobody knows what the gate said
	}
	if len(output) == 0 { // it was approved, and not run yet, or cut off
		return m.gate(ctx, e.Call != nil && e.Call.Status == team.CallApproved)
	}
	passed, err := m.team.attempt.Gate.Passed(proposed, output)
	return m.judge(ctx, &gateVerdict{passed: passed, text: string(output)}, err)
}
