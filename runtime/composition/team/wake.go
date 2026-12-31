package team

import (
	"fmt"
	"slices"
)

// event gives a member, if it is still in the team, something to be told.
func (s *State) event(id string, e *Event) {
	if m := s.member[id]; m != nil && m.inTeam() {
		s.emit(&Entry{Kind: entryEvent, Member: id, Event: e})
	}
}

// tellCited tells the authors of the posts that a new one cites.
func (s *State) tellCited(by *member, post *Post) {
	told := []string{by.ID}
	for _, cite := range post.Cites {
		if cite.Kind != CitePost {
			continue
		}
		if author := s.post[cite.ID].Author.ID; !slices.Contains(told, author) {
			told = append(told, author)
			s.event(author, &Event{Kind: EventCited, Post: post.ID})
		}
	}
}

// tellReliant tells the authors of the posts that rest on one that by has changed, directly
// or through others, and its own author when that is not who changed it.
func (s *State) tellReliant(changed *Post, by Author, what EventKind) {
	told := []string{by.ID}
	tell := func(id string) {
		if !slices.Contains(told, id) {
			told = append(told, id)
			s.event(id, &Event{Kind: what, Post: changed.ID})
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

// settle does what follows from a command: it offers open tasks to members that could take
// them, reminds those that forgot one, and ends a team in which nobody can go on.
func (s *State) settle() {
	if s.end != nil {
		return
	}
	for _, id := range s.open {
		if s.considered(id) {
			continue
		}
		if m := s.candidate(s.post[id]); m != nil {
			s.offer(s.post[id], m)
		}
	}
	if s.active() || s.remind() {
		return
	}
	s.finish(&End{Kind: EndStalled, Reason: "every member waits, and nothing can wake one"})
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

// candidate is the next paused member to offer an open task to.
func (s *State) candidate(p *Post) *member {
	i := slices.IndexFunc(s.members, func(m *member) bool { return m.Status == MemberPaused && s.canTake(m, p) })
	if i < 0 {
		return nil
	}
	return s.members[i]
}

func (s *State) offer(p *Post, m *member) {
	s.emit(&Entry{Kind: entryOffered, Target: p.ID, Member: m.ID})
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
		s.emit(&Entry{Kind: entryReminded, Member: m.ID})
		for _, id := range held {
			s.event(m.ID, &Event{Kind: EventUnclosed, Post: id})
		}
		told = true
	}
	return told
}

func (s *State) finish(end *End) { s.emit(&Entry{Kind: entryEnded, End: end}) }

// propose is a member that says what the team's output is to be.
func (s *State) propose(m *member, cmd *Command, res *Result) error {
	switch {
	case s.proposal != nil:
		return refuse("the output that %s proposed is being checked. Go on, or wait", s.proposal.member)
	case !s.cfg.Gated:
		s.finish(&End{Kind: EndAccepted, Output: cmd.Output})
		return nil
	}
	s.emit(&Entry{Kind: entryProposed, Member: m.ID, Output: cmd.Output})
	res.Gate = true
	return nil
}

func (s *State) gateCame(m *member, cmd *Command, _ *Result) error {
	p := s.proposal
	if p == nil || p.member != m.ID {
		return malformed("%s has proposed nothing", m.ID)
	}
	switch cmd.Gate {
	case GatePassed:
		s.emit(&Entry{Kind: entryGate, Gate: GatePassed, Output: cmd.Output})
		s.finish(&End{Kind: EndAccepted, Output: p.output})
	case GateHeld, GateFailed:
		s.emit(&Entry{Kind: entryGate, Gate: cmd.Gate, Output: cmd.Output})
	case GateError:
		s.finish(&End{Kind: EndFailed, Reason: cmd.Reason})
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
			c.Args = nil
		}
		s.emit(&Entry{Kind: entryCall, Member: m.ID, Call: &c})
		res.Calls = append(res.Calls, c.ID)
	}
	return nil
}

func (s *State) checkCall(m *member, c *Call) error {
	if known := s.calls[c.ID]; c.ID != "" && (known == nil || known.member != m.ID) {
		return malformed("%q is not a call of %s", c.ID, m.ID)
	}
	if c.ID == "" && c.Tool == "" {
		return malformed("a call without a tool")
	}
	switch c.Status {
	case CallStarted, CallReturned, CallDenied, CallHeld:
		return nil
	case CallApproved, CallUnknown: // the rules set these
	}
	return malformed("a member cannot say that a call is %q", c.Status)
}

// cutOff tells a member that was cut off what it does not know of its own work.
func (s *State) cutOff(m *member) {
	for n := range m.calls {
		c := s.calls[fmt.Sprintf("%s/call-%d", m.ID, n+1)]
		if c.Status != CallStarted {
			continue
		}
		unknown := c.Call
		unknown.Status = CallUnknown
		s.emit(&Entry{Kind: entryCall, Member: m.ID, Call: &unknown})
		s.event(m.ID, &Event{Kind: EventUnknown, Call: &unknown})
	}
	if p := s.proposal; p != nil && p.member == m.ID && !p.held {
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
	if cmd.Target == "" {
		return s.decideGate(d)
	}
	c := s.calls[cmd.Target]
	if c == nil || c.Status != CallHeld || !s.member[c.member].inTeam() {
		return refuse("no call waits for a decision as %q", cmd.Target)
	}
	decided := c.Call
	decided.Status = d.status()
	s.emit(&Entry{Kind: entryCall, Member: c.member, Call: &decided})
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
	s.emit(&Entry{Kind: entryGate, Reason: d.Reason})
	s.event(p.member, &Event{Kind: EventGate, Call: &Call{Status: d.status()}, Output: d.Output})
	return nil
}
