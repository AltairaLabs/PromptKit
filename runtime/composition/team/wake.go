package team

import (
	"encoding/json"
	"fmt"
	"slices"
)

// event gives a member, if it is still in the team, something to be told.
func (s *State) event(id string, e *Event) {
	if m := s.member[id]; m != nil && m.inTeam() {
		s.emit(&Entry{Kind: EntryEvent, Member: id, Event: e})
	}
}

// tellCited tells the authors of the posts that one cites, but for those it cited before.
func (s *State) tellCited(by *member, post *Post, before []Cite) {
	told := []string{by.ID}
	for _, cite := range post.Cites {
		if cite.Kind != CitePost || slices.Contains(before, cite) {
			continue
		}
		if author := s.post[cite.ID].Author.ID; !slices.Contains(told, author) {
			told = append(told, author)
			s.event(author, &Event{Kind: EventCited, Post: post.ID})
		}
	}
}

// tellReliant tells the authors of the posts that rest on one that by has changed, directly
// or through others, and its own author when that is not who changed it. Those in told know.
func (s *State) tellReliant(changed *Post, by Author, what *Event, told []string) {
	told = append(slices.Clone(told), by.ID)
	tell := func(id string) {
		if !slices.Contains(told, id) {
			told = append(told, id)
			s.event(id, what)
		}
	}
	tell(changed.Author.ID)
	reached := map[string]bool{changed.ID: true}
	for grew := true; grew; { // a correction can cite a later post
		grew = false
		for _, p := range s.posts {
			if reached[p.ID] || !slices.ContainsFunc(p.Cites, func(c Cite) bool { return c.Kind == CitePost && reached[c.ID] }) {
				continue
			}
			reached[p.ID], grew = true, true
			tell(p.Author.ID)
		}
	}
}

// tellClosed tells who made or gave out a task that it has ended, but for by, who ended it.
func (s *State) tellClosed(post *Post, by string) {
	told := []string{by}
	for _, id := range append([]string{post.Author.ID}, s.tasks[post.ID].assigners...) {
		if !slices.Contains(told, id) {
			told = append(told, id)
			s.event(id, &Event{Kind: EventClosed, Post: post.ID, Outcome: post.Status})
		}
	}
}

// settle does what follows from a command: it offers open tasks to members that could take
// them, reminds those that forgot one, then tells who gave it, and ends a team in which nobody
// can go on.
func (s *State) settle() {
	if s.end != nil {
		return
	}
	s.offerOpen()
	if s.active() || s.remind() || s.warn() {
		return
	}
	s.finish(&End{Kind: EndStalled, Reason: "every member waits, and nothing can wake one"})
}

// offerOpen offers each open task that nobody considers to a member with nothing to do.
func (s *State) offerOpen() {
	if len(s.open) == 0 {
		return
	}
	var idle []*member
	for _, m := range s.members {
		if m.Status == MemberPaused && len(m.tasks) == 0 {
			idle = append(idle, m)
		}
	}
	for _, id := range s.open {
		if len(idle) == 0 {
			return
		}
		if s.considered(id) {
			continue
		}
		if i := slices.IndexFunc(idle, func(m *member) bool { return s.canTake(m, s.post[id]) }); i >= 0 {
			s.offer(s.post[id], idle[i])
			idle = slices.Delete(idle, i, i+1)
		}
	}
}

// considered reports whether the last member that was offered an open task has not paused
// since.
func (s *State) considered(id string) bool {
	m := s.member[s.tasks[id].last]
	return m != nil && (m.Status == MemberDue || m.Status == MemberRunning)
}

// canTake reports whether a member may be offered a task.
func (s *State) canTake(m *member, p *Post) bool {
	t := s.tasks[p.ID]
	return !t.offered[m.ID] && (p.Author.ID != m.ID || t.reopened) && len(m.tasks) == 0
}

func (s *State) offer(p *Post, m *member) {
	s.emit(&Entry{Kind: EntryOffered, Target: p.ID, Member: m.ID})
	s.event(m.ID, &Event{Kind: EventOpenTask, Post: p.ID})
}

// offerTo offers a member that is about to pause one open task that nobody considers.
func (s *State) offerTo(m *member) {
	for _, id := range s.open {
		if s.canTake(m, s.post[id]) && !s.considered(id) {
			s.offer(s.post[id], m)
			return
		}
	}
}

// active reports whether something can still happen without anybody being woken.
func (s *State) active() bool {
	return slices.ContainsFunc(s.members, func(m *member) bool {
		return m.Status == MemberDue || m.Status == MemberRunning || m.Status == MemberHeld
	})
}

// remind tells every member that holds a task that it has not closed it, unless the board is
// as it was when it was last told.
func (s *State) remind() bool {
	told := false
	for _, m := range s.members {
		held := slices.Clone(m.tasks)
		if len(held) == 0 || m.reminded == s.changes {
			continue
		}
		s.emit(&Entry{Kind: EntryReminded, Member: m.ID})
		for _, id := range held {
			s.event(m.ID, &Event{Kind: EventUnclosed, Post: id})
		}
		told = true
	}
	return told
}

// warn tells whoever gave a task that its holder, which was reminded, has not closed it, unless
// the board is as it was when they were last told. They may be able to go on without it.
func (s *State) warn() bool {
	told := false
	for _, m := range s.members {
		left := s.heldFor(m)
		if m.warned == s.changes || len(left) == 0 {
			continue
		}
		s.emit(&Entry{Kind: EntryWarned, Member: m.ID})
		for _, p := range left {
			s.event(m.ID, &Event{Kind: EventUnclosed, Post: p.ID, Holder: p.Holder})
		}
		told = true
	}
	return told
}

// heldFor are the tasks that m gave and others hold.
func (s *State) heldFor(m *member) []*Post {
	var held []*Post
	for _, holder := range s.members {
		for _, id := range holder.tasks {
			if holder != m && slices.Contains(s.givers(id), m.ID) {
				held = append(held, s.post[id])
			}
		}
	}
	return held
}

// givers are who made a task or gave it out and are still in the team, or else its lead, if it has
// one.
func (s *State) givers(id string) []string {
	var ids []string
	for _, by := range append([]string{s.post[id].Author.ID}, s.tasks[id].assigners...) {
		if m := s.member[by]; m != nil && m.inTeam() {
			ids = append(ids, by)
		}
	}
	if len(ids) == 0 && s.cfg.Organize != OrganizeSelf {
		ids = []string{s.members[0].ID}
	}
	return ids
}

func (s *State) finish(end *End) { s.emit(&Entry{Kind: EntryEnded, End: end}) }

// propose is a member that says what the team's output is to be.
func (s *State) propose(m *member, cmd *Command, res *Result) error {
	switch {
	case s.proposal != nil:
		return refuse("the output that %s proposed is being checked. Go on, or wait", s.proposal.member)
	case !validJSON(cmd.Output) || len(cmd.Output) == 0:
		return malformed("the output is not JSON")
	case !s.cfg.Gated:
		s.finish(&End{Kind: EndAccepted, Output: cmd.Output})
		return nil
	}
	s.emit(&Entry{Kind: EntryProposed, Member: m.ID, Output: cmd.Output})
	res.Gate, res.Proposal = true, s.proposal.number
	return nil
}

func (s *State) gateCame(m *member, cmd *Command, _ *Result) error {
	p := s.proposal
	if p == nil || p.member != m.ID {
		return malformed("%s has proposed nothing", m.ID)
	}
	if p.held {
		return malformed("the gate of %s waits for a decision", m.ID)
	}
	if !validJSON(cmd.Output) {
		return malformed("the gate's output is not JSON")
	}
	switch cmd.Gate {
	case GatePassed:
		s.emit(&Entry{Kind: EntryGate, Gate: GatePassed, Output: cmd.Output})
		s.finish(&End{Kind: EndAccepted, Output: p.output})
	case GateHeld, GateFailed:
		e := &Entry{Kind: EntryGate, Gate: cmd.Gate, Output: cmd.Output}
		if cmd.Gate == GateHeld && len(cmd.Calls) > 0 {
			e.Call = &Call{Tool: cmd.Calls[0].Tool, CallKey: cmd.Calls[0].CallKey}
		}
		s.emit(e)
	case GateError:
		s.finish(&End{Kind: EndFailed, Reason: cmd.Reason, Cause: cmd.Cause})
	case GateDenied:
		s.finish(&End{Kind: EndDenied, Reason: cmd.Reason})
	default:
		return malformed("no gate outcome %q", cmd.Gate)
	}
	return nil
}

// recordCalls keeps what a member's tool calls come to. Its team tools are not among them.
func (s *State) recordCalls(m *member, cmd *Command, res *Result) error {
	for i := range cmd.Calls {
		if err := s.checkCall(m, &cmd.Calls[i]); err != nil {
			return err
		}
	}
	for i := range cmd.Calls {
		c := cmd.Calls[i]
		if c.ID == "" {
			c.ID = fmt.Sprintf("%s/call-%d", m.ID, m.calls+1)
		} else {
			c.Tool = s.calls[c.ID].Tool
		}
		if c.Status != CallHeld {
			c.Args, c.CallKey = nil, ""
		}
		s.emit(&Entry{Kind: EntryCall, Member: m.ID, Call: &c})
		res.Calls = append(res.Calls, c.ID)
	}
	return nil
}

func (s *State) checkCall(m *member, c *Call) error {
	if !validJSON(c.Args) {
		return malformed("the arguments of a call to %q are not JSON", c.Tool)
	}
	var is CallStatus
	if c.ID != "" {
		known := s.calls[c.ID]
		if known == nil || known.member != m.ID {
			return malformed("%q is not a call of %s", c.ID, m.ID)
		}
		is = known.Status
	} else if c.Tool == "" {
		return malformed("a call without a tool")
	}
	if !slices.Contains(callsGo[is], c.Status) {
		return malformed("a call of %s that is %q cannot become %q", m.ID, is, c.Status)
	}
	return nil
}

// callsGo is what a member can say has become of its call, by what it was. A decision or a
// crash does the rest.
var callsGo = map[CallStatus][]CallStatus{
	"":           {CallStarted, CallReturned, CallDenied, CallHeld},
	CallStarted:  {CallReturned, CallDenied, CallHeld},
	CallApproved: {CallStarted, CallReturned, CallDenied},
}

// validJSON reports whether raw can be stored: empty, or JSON.
func validJSON(raw json.RawMessage) bool { return len(raw) == 0 || json.Valid(raw) }

// underWay is the first call of a member that has begun and not ended, or nil.
func (s *State) underWay(m *member) *call {
	for n := range m.calls {
		if c := s.calls[fmt.Sprintf("%s/call-%d", m.ID, n+1)]; c.Status == CallStarted {
			return c
		}
	}
	return nil
}

// cutOff tells a member that was cut off what it does not know of its own work.
func (s *State) cutOff(m *member) {
	for c := s.underWay(m); c != nil; c = s.underWay(m) {
		unknown := c.Call
		unknown.Status = CallUnknown
		s.emit(&Entry{Kind: EntryCall, Member: m.ID, Call: &unknown})
		s.event(m.ID, &Event{Kind: EventUnknown, Call: &unknown})
	}
	answered := slices.ContainsFunc(m.events, func(e Event) bool { return e.Kind == EventGate })
	if p := s.proposal; p != nil && p.member == m.ID && !p.held && !answered {
		s.event(m.ID, &Event{Kind: EventGate, Call: &Call{Status: CallUnknown}, Output: p.output})
	}
}

// status is what a decision makes of a held call.
func (d *Decision) status() CallStatus {
	switch {
	case d.Denied:
		return CallDenied
	case d.Output != nil:
		return CallReturned
	default:
		return CallApproved
	}
}

func (s *State) decide(cmd *Command, _ *Result) error {
	d := cmd.Decision
	if d == nil {
		return malformed("it has no decision")
	}
	if !validJSON(d.Output) {
		return malformed("the answer is not JSON")
	}
	if cmd.Target == "" {
		return s.decideGate(d)
	}
	c := s.calls[cmd.Target]
	if c == nil || c.Status != CallHeld || !s.member[c.member].inTeam() {
		return refuse("no call waits for a decision as %q", cmd.Target)
	}
	decided := c.Call
	decided.Status = d.status()
	s.emit(&Entry{Kind: EntryCall, Member: c.member, Call: &decided})
	s.event(c.member, &Event{Kind: EventDecided, Call: &decided, Output: d.Output, Reason: d.Reason})
	return nil
}

func (s *State) decideGate(d *Decision) error {
	p := s.proposal
	if p == nil || !p.held {
		return refuse("no gate waits for a decision")
	}
	if d.Denied {
		s.finish(&End{Kind: EndDenied, Reason: d.Reason})
		return nil
	}
	s.emit(&Entry{Kind: EntryGate, Reason: d.Reason})
	s.event(p.member, &Event{Kind: EventGate, Call: &Call{Status: d.status()}, Output: d.Output})
	return nil
}
