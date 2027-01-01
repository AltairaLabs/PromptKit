package stage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// recall has a member that starts go on with its conversation as the host's store has it, and
// hands over what it said if the start before was cut off as it did.
func (m *teamMember) recall(ctx context.Context) error {
	store := m.team.deps.TeamConversations
	if store == nil {
		return nil
	}
	c, loadErr := store.Load(ctx, m.team.id, team.Member{ID: m.id, Number: m.number})
	if err := storeError(ctx, loadErr); err != nil {
		return err
	}
	if c != nil || m.stored { // or the host has lost it, or dropped it
		m.recalled = c == nil || !m.stored
		m.adopt(c)
	} else {
		m.recalled = m.number > 1
	}
	if c == nil || c.Reply == nil {
		return nil
	}
	return m.handOver(ctx, c.Reply)
}

// adopt has the member go on with c, or with a new conversation when it is nil.
func (m *teamMember) adopt(c *teamhost.Conversation) {
	if m.stored = c != nil; c == nil {
		c = &teamhost.Conversation{}
	}
	m.transcript, m.unanswered, m.said, m.results = c.Transcript, c.Unanswered, c.Said, c.Results
	m.unfinished = c.Unfinished
}

// save stores the member's conversation, with a reply that is still to be handed over, or nil.
func (m *teamMember) save(ctx context.Context, reply *teamhost.Reply) error {
	store := m.team.deps.TeamConversations
	if store == nil {
		return nil
	}
	m.stored = true
	c := &teamhost.Conversation{
		Transcript: types.StripReasoning(m.transcript), Unanswered: m.unanswered, Reply: reply,
		Said: m.said, Unfinished: m.unfinished, Results: append(slices.Clone(m.results), m.finished()...),
	}
	if m.said != "" {
		m.team.mu.Lock()
		c.Proposed = m.team.output // nobody else can propose one before it is settled
		m.team.mu.Unlock()
	}
	return storeError(ctx, store.Save(ctx, m.team.id, team.Member{ID: m.id, Number: m.number}, c))
}

func storeError(ctx context.Context, err error) error {
	if err != nil {
		err = fmt.Errorf("the conversation of a member: %w", err)
	}
	return hostError(ctx, err)
}

// lastReplies hands over what members said and the host was not given, once the team has ended
// as end: they are not started again. They were cut off, with their process or by the end. A
// message that a member never came to answer has a reply without text, unless the board has
// told the host, in this process, that it is unanswered.
func (r *teamRun) lastReplies(ctx context.Context, end *team.End) error {
	members, err := r.board.Members(ctx, r.id)
	if err != nil {
		return err
	}
	for i := range members {
		m := r.members[members[i].ID]
		if m == nil {
			m = r.newMember(&team.Due{Member: members[i].ID, Role: members[i].Role})
		}
		reply, err := m.lastReply(ctx, end)
		if err != nil {
			return err
		}
		if reply.Text == "" && len(reply.Messages) == 0 {
			continue
		}
		if err := m.handOver(ctx, reply); err != nil {
			return err
		}
	}
	return nil
}

// lastReply is what is left to hand over of a member whose team has ended.
func (m *teamMember) lastReply(ctx context.Context, end *team.End) (*teamhost.Reply, error) {
	if store := m.team.deps.TeamConversations; store != nil {
		m.number = teamhost.AfterTheEnd
		c, loadErr := store.Load(ctx, m.team.id, team.Member{ID: m.id, Number: m.number})
		if err := storeError(ctx, loadErr); err != nil {
			return nil, err
		}
		if c != nil {
			m.adopt(c)
			if !sameJSON(c.Proposed, end.Output) { // its gate failed, or the team did
				m.said = ""
			}
			if c.Reply != nil {
				return c.Reply, nil
			}
		}
	}
	m.team.mu.Lock()
	dropped := slices.Clone(m.team.dropped)
	m.team.mu.Unlock()
	reply := &teamhost.Reply{Messages: slices.DeleteFunc(slices.Clone(m.unanswered), func(id string) bool {
		return slices.Contains(dropped, id)
	})}
	if end.Kind == team.EndAccepted {
		reply.Text = m.said
	}
	left := m.said != "" || len(m.unanswered) > 0
	m.unanswered, m.said = nil, ""
	if left && reply.Text == "" && len(reply.Messages) == 0 {
		return reply, m.save(ctx, nil) // or another process would take them for unanswered
	}
	return reply, nil
}

// sameJSON reports whether a and b are the same but for spaces.
func sameJSON(a, b json.RawMessage) bool {
	var left, right bytes.Buffer
	return json.Compact(&left, a) == nil && json.Compact(&right, b) == nil && bytes.Equal(left.Bytes(), right.Bytes())
}

// finishApproved runs a call of the member that a person approved, unless it has run, and keeps
// what came of it to be told. That is stored before the board has it that the call returned:
// from then on the board does not tell of it again.
func (m *teamMember) finishApproved(ctx context.Context, e *team.Event) error {
	output, err := m.runApproved(ctx, e.Call)
	if errors.Is(err, team.ErrBadCommand) { // another process has begun it, and is gone
		m.results = append(m.results, team.Event{
			Kind: team.EventUnknown, Call: &team.Call{ID: e.Call.ID, Tool: e.Call.Tool, Status: team.CallUnknown},
		})
		return m.save(ctx, nil)
	}
	if err != nil {
		return err
	}
	m.results = append(m.results, returnedCall(e.Call.ID, e.Call.Tool, output, e.Reason))
	if err := m.save(ctx, nil); err != nil {
		return err
	}
	return m.alreadyRan(ctx, e.Call)
}

// alreadyRan is for a call whose result the member has: another process ran it, or this one,
// while the member took a turn. The board may still have it that it runs.
func (m *teamMember) alreadyRan(ctx context.Context, c *team.Call) error {
	if c.Status != team.CallApproved {
		return nil
	}
	if err := m.returned(ctx, c.ID); err != nil && !errors.Is(err, team.ErrBadCommand) {
		return err
	}
	return nil
}

func returnedCall(id, tool string, output json.RawMessage, reason string) team.Event {
	return team.Event{
		Kind: team.EventDecided, Output: output, Reason: reason,
		Call: &team.Call{ID: id, Tool: tool, Status: team.CallReturned},
	}
}

// finished are the results of approved calls that ran while the member took a turn, and that
// it is still to be told.
func (m *teamMember) finished() []team.Event {
	m.team.mu.Lock()
	calls := maps.Clone(m.team.decided)
	m.team.mu.Unlock()
	var results []team.Event
	for _, id := range slices.Sorted(maps.Keys(calls)) {
		a := calls[id]
		if !strings.HasPrefix(id, m.id+"/") || m.hasResult(id) || !a.mu.TryLock() {
			continue // locked while it runs
		}
		if a.ran && !a.told && a.err == nil {
			results = append(results, returnedCall(id, a.tool, a.output, ""))
		}
		a.mu.Unlock()
	}
	return results
}

// hasResult reports whether the member is to be told what came of a call.
func (m *teamMember) hasResult(id string) bool {
	return slices.ContainsFunc(m.results, func(e team.Event) bool { return e.Call.ID == id })
}

// askAgain has the calls that the board holds, and that this run does not know of, wait for a
// decision once more: the process they were made in was cut off before the run was stored.
func (r *teamRun) askAgain(ctx context.Context) error {
	members, err := r.board.Members(ctx, r.id)
	if err != nil || !slices.ContainsFunc(members, func(m team.Member) bool { return m.Number > 0 }) {
		return err // the team is new
	}
	end, err := r.board.Ended(ctx, r.id)
	if end != nil || err != nil {
		return err
	}
	held, err := r.board.Held(ctx, r.id)
	if err != nil {
		return err
	}
	for i := range held {
		h := &held[i]
		if slices.ContainsFunc(r.waiting, func(c waitingCall) bool { return isHeld(h, &c) }) {
			continue
		}
		if err := r.askAbout(ctx, h); err != nil {
			return err
		}
	}
	return nil
}

// isHeld reports whether c is the call that the board holds as h.
func isHeld(h *team.HeldCall, c *waitingCall) bool {
	return h.Gate == c.Gate && h.Member == c.Member && h.Call.ID == c.TeamCall
}

// askAbout puts a call that the board holds to the host's approval check again, for the reason
// it gives. Nothing runs: only a decision has the call run, whatever the check says now, and a
// call can have been held by its tool.
func (r *teamRun) askAbout(ctx context.Context, h *team.HeldCall) error {
	c := &stepCall{tool: h.Call.Tool, args: h.Call.Args, place: h.Call.ID}
	var deps CompositionExecutorDeps
	var holds *stepHolds
	if h.Gate {
		args, err := r.attempt.Gate.Args(h.Call.Args)
		if err != nil {
			return err
		}
		r.gates, r.output = h.Proposal, h.Call.Args
		c = &stepCall{tool: r.attempt.Gate.Tool, args: args, place: gatePlace(r.gates), gate: true}
		deps, holds = r.deps.holding(r.runs, r.attempt.Key(), r.gates)
	} else {
		m := r.newMember(&team.Due{Member: h.Member, Role: roleOf(h.Member)})
		own := m.deps(0)
		deps, holds = m.holding(&own)
	}
	err := deps.approveToolStep(ctx, c, holds)
	var pending *callsPendingError
	if !errors.As(err, &pending) {
		err = holdToolStep(c, holds, &tools.PendingToolInfo{ToolName: c.tool, Args: c.args})
		holds.announce(err)
		errors.As(err, &pending)
	}
	call := pending.calls[0]
	call.Member, call.TeamCall = h.Member, h.Call.ID
	call.Pending.Member, call.Pending.Step = h.Member, r.attempt.Step.ID
	r.wait(call)
	return nil
}

// roleOf is the role of a member by its ID, "worker-2".
func roleOf(id string) string { return id[:max(strings.LastIndex(id, "-"), 0)] }
