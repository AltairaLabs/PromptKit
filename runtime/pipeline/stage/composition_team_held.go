package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// pausedTeam is a team in which nobody can go on until a call is decided, as it is stored with
// its run.
type pausedTeam struct {
	// Entries are the team's, when its board was the run's own.
	Entries []team.Entry             `json:"entries,omitempty"`
	Members map[string]*pausedMember `json:"members"`
	Gates   int                      `json:"gates,omitempty"`
	Output  json.RawMessage          `json:"output,omitempty"` // the last proposal the board took
}

// pausedMember is a teamMember as it is stored.
type pausedMember struct {
	Role       string          `json:"role"`
	Number     int             `json:"number"`
	Transcript []types.Message `json:"transcript,omitempty"`
	Unanswered []string        `json:"unanswered,omitempty"`
}

// teamSaid is what a person said to a member of a team that waits.
type teamSaid struct {
	id      string
	member  string // empty for the lead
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
	waits := false
	for _, w := range run.Waiting {
		waits = waits || w.Team != nil
	}
	if !waits {
		return nil, nil //nolint:nilnil // see above
	}
	said := teamSaid{id: msg.ID()}
	if said.id == "" {
		said.id = types.NewMessageID()
	}
	said.member, _ = msg.Meta[types.MetaTeamMember].(string)
	var content any = msg.GetContent()
	if slices.ContainsFunc(msg.Parts, func(p types.ContentPart) bool { return p.Type != types.ContentTypeText }) {
		content = saidParts{Parts: msg.Parts}
	}
	if said.message, err = json.Marshal(content); err != nil {
		return nil, fmt.Errorf("a message for the team: %w", err)
	}
	run.said = []teamSaid{said}
	return run, nil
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
	r.gates, r.output = paused.Gates, paused.Output
	for id, was := range paused.Members {
		r.members[id] = &teamMember{
			team: r, id: id, role: was.Role, number: was.Number,
			transcript: was.Transcript, unanswered: was.Unanswered,
		}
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
	for _, said := range r.runs.said {
		to := said.member
		if to == "" {
			to = r.lead()
		}
		res, err := r.board.Apply(ctx, r.id, &team.Command{
			ID: said.id, Kind: team.DoMessage, Member: to, Message: said.message,
		})
		if err != nil {
			return err
		}
		if res.Refused != "" {
			return fmt.Errorf("a message for %s: %s", to, res.Refused)
		}
	}
	return nil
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
		decision.Output, _ = json.Marshal(map[string]string{"error": call.Answer.Result.Error}) // it ran, and failed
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
	if err == nil && res.Refused != "" {
		err = fmt.Errorf("the answer to %s: %s", call.Pending.ToolName, res.Refused)
	}
	return err
}

// pause is the error of a team in which nobody can go on until a call is decided: what it
// waits for, and the team as it is.
func (r *teamRun) pause(ctx context.Context) error {
	if len(r.waiting) == 0 {
		return errTeamWaits // for one that the host decides on its own board
	}
	paused := &pausedTeam{Members: map[string]*pausedMember{}, Gates: r.gates, Output: r.output}
	for id, m := range r.members {
		paused.Members[id] = &pausedMember{
			Role: m.role, Number: m.number, Transcript: types.StripReasoning(m.transcript), Unanswered: m.unanswered,
		}
	}
	if r.journal != nil {
		var err error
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

// place is where a member stands among those that were started, by when it joined.
func (r *teamRun) place(id string) []int { return []int{slices.Index(r.joined, id)} }

// hold keeps the calls of a member that wait for a decision, and has its conversation go on
// without them: each has a result that says so, and what comes of it is told later.
func (m *teamMember) hold(pending *callsPendingError, calls *memberCalls, transcript []types.Message) {
	m.transcript = transcript
	for i := range pending.calls {
		call := pending.calls[i]
		call.Member, call.TeamCall = m.id, calls.take(&call)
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

// holding is deps with what makes the calls they hold those of this member.
func (m *teamMember) holding(deps *CompositionExecutorDeps) (CompositionExecutorDeps, *stepHolds) {
	const turnsOfAStart = 1 << 16
	key := strings.TrimPrefix(m.team.id, m.team.runs.ID+"/") + "/" + m.id
	return deps.holding(m.team.runs, key, m.number*turnsOfAStart+m.turns)
}

// settle goes on with the gate of the member's proposal that was held, once it was decided:
// it returns what gate does.
func (m *teamMember) settle(ctx context.Context, e *team.Event) (feedback *types.Message, err error) {
	if len(e.Output) == 0 {
		return m.gate(ctx) // it was approved, and not run yet, or cut off
	}
	m.team.mu.Lock()
	proposed := m.team.output
	m.team.mu.Unlock()
	passed, err := m.team.attempt.Gate.Passed(proposed, e.Output)
	return m.judge(ctx, &gateVerdict{passed: passed, text: string(e.Output)}, err)
}
