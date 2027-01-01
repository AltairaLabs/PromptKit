package team

import (
	"fmt"
	"slices"
	"strings"
)

// refusal is the error of a command that breaks a rule. It becomes Result.Refused.
type refusal string

func (r refusal) Error() string { return string(r) }

func refuse(format string, args ...any) error { return refusal(fmt.Sprintf(format, args...)) }

func malformed(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrBadCommand, fmt.Sprintf(format, args...))
}

// Apply does what cmd says, and returns the entries that record it. A command that was
// refused, or returned an error, did nothing. When the entries cannot be stored, the state
// has gone on without them and is not to be used again: Replay what is stored.
func (s *State) Apply(cmd *Command) ([]Entry, *Result, error) {
	if cmd.ID == "" {
		return nil, nil, malformed("it has no ID")
	}
	if before := s.done[cmd.ID]; before != nil {
		if before.Kind != cmd.Kind || before.Member != cmd.Member {
			return nil, nil, malformed("%q is the ID of another command, %s by %q", cmd.ID, before.Kind, before.Member)
		}
		return nil, s.complete(cmd, before.Result), nil
	}
	s.pending, s.stopped, s.dropped, s.at, s.by = nil, nil, nil, cmd.At, ""
	if !cmd.Kind.ByHost() {
		s.by = cmd.Member
	}
	res := &Result{}
	if err := s.do(cmd, res); err != nil {
		if why, ok := err.(refusal); ok { //nolint:errorlint // made here, and never wrapped
			res = &Result{Refused: string(why)}
			s.emit(&Entry{Kind: EntryRefused, Member: cmd.Member})
			return s.record(cmd, res), s.complete(cmd, res), nil
		}
		return nil, nil, err
	}
	s.settle()
	if len(s.pending) == 0 {
		return nil, res, nil
	}
	s.concerns(res)
	return s.record(cmd, res), s.complete(cmd, res), nil
}

// record keeps what came of a command with its last entry.
func (s *State) record(cmd *Command, res *Result) []Entry {
	last := &s.pending[len(s.pending)-1]
	last.Done = &Done{ID: cmd.ID, Kind: cmd.Kind, Member: cmd.Member, By: cmd.By, Result: res}
	s.done[cmd.ID] = last.Done
	return s.pending
}

// complete is a stored result as the caller gets it, with what is not stored: what a member
// is told of the whole team.
func (s *State) complete(cmd *Command, stored *Result) *Result {
	res := *stored
	res.Members, res.Calls = slices.Clone(res.Members), slices.Clone(res.Calls)
	res.Wake, res.Stop = slices.Clone(res.Wake), slices.Clone(res.Stop)
	res.Unanswered = slices.Clone(res.Unanswered)
	if stored.End != nil {
		end := *stored.End
		res.End = &end
	}
	if stored.Delivery == nil {
		return &res
	}
	delivery := *stored.Delivery
	delivery.Events, delivery.Team = slices.Clone(delivery.Events), s.cfg.clone()
	for _, m := range s.members {
		if m.inTeam() {
			delivery.Members = append(delivery.Members, m.Member)
		}
	}
	delivery.Tasks = slices.Clone(s.member[cmd.Member].tasks)
	if p := s.proposal; p != nil && p.member == cmd.Member {
		delivery.Proposal = &Proposal{Number: p.number, Output: p.output}
	}
	res.Delivery = &delivery
	return &res
}

// concerns notes who a command concerns, from the entries it made.
func (s *State) concerns(res *Result) {
	res.Unanswered = s.dropped
	for i := range s.pending {
		switch e := &s.pending[i]; e.Kind { //nolint:exhaustive // the others concern nobody
		case EntryAdded, EntryEvent, EntryInterrupted, EntryHandedBack:
			m := s.member[e.Member]
			if m.Status == MemberDue && !slices.Contains(res.Wake, m.due()) {
				res.Wake = append(res.Wake, m.due())
			}
		case EntryLeft:
			if s.stopped != nil {
				res.Stop = append(res.Stop, s.stopped.Member)
			}
		case EntryEnded:
			res.End, res.Wake, res.Stop = e.End, nil, s.running()
			for _, m := range s.members {
				res.Unanswered = append(res.Unanswered, s.unanswered(m)...)
			}
		}
	}
}

func (s *State) running() []Member {
	var running []Member
	for _, m := range s.members {
		if m.Status == MemberRunning {
			running = append(running, m.Member)
		}
	}
	return running
}

func (s *State) do(cmd *Command, res *Result) error {
	if s.end != nil && cmd.Kind != DoResumed {
		return ErrEnded
	}
	if act := hostCommands[cmd.Kind]; act != nil {
		return act(s, cmd, res)
	}
	act := memberCommands[cmd.Kind]
	if act == nil {
		return malformed("no command %q", cmd.Kind)
	}
	m := s.member[cmd.Member]
	switch {
	case m == nil:
		return malformed("%s by %q, which is no member", cmd.Kind, cmd.Member)
	case cmd.Number != m.Number, m.Status == MemberLost:
		return ErrStale
	case m.Status == MemberRetired:
		return refuse("you are no longer in the team")
	case cmd.Kind != DoStart && m.Status != MemberRunning:
		return ErrStale // it was reported gone, or has paused
	}
	return act(s, m, cmd, res)
}

var hostCommands = map[Kind]func(*State, *Command, *Result) error{
	DoHostWithdraw: func(s *State, cmd *Command, _ *Result) error {
		return s.withdraw(cmd, Author{Kind: ByHost})
	},
	DoMessage: (*State).message,
	DoDecide:  (*State).decide,
	DoGone:    (*State).gone,
	DoLimit: func(s *State, cmd *Command, _ *Result) error {
		s.emit(&Entry{Kind: EntryLimit, Number: cmd.Count})
		return nil
	},
	DoEnd: func(s *State, cmd *Command, _ *Result) error {
		if cmd.End == nil || cmd.End.Kind == "" {
			return malformed("it does not say how the team ended")
		}
		s.finish(cmd.End)
		return nil
	},
	DoResumed: func(s *State, _ *Command, _ *Result) error {
		if s.end == nil {
			return malformed("the team has not ended")
		}
		if !s.resumed {
			s.emit(&Entry{Kind: EntryResumed})
		}
		return nil
	},
}

var memberCommands map[Kind]func(*State, *member, *Command, *Result) error

func init() { //nolint:gochecknoinits // the methods refer to each other
	memberCommands = map[Kind]func(*State, *member, *Command, *Result) error{
		DoStart: (*State).start, DoPause: (*State).pause, DoHandBack: (*State).handBack,
		DoPost: (*State).write, DoCorrect: (*State).correct,
		DoWithdraw: func(s *State, m *member, cmd *Command, _ *Result) error {
			return s.withdraw(cmd, m.author())
		},
		DoClaim: (*State).claim, DoClose: (*State).closeTask,
		DoAssign: organizer((*State).assign), DoAdd: organizer((*State).add), DoRetire: organizer((*State).retire),
		DoCalls: (*State).recordCalls, DoFinish: organizer((*State).propose), DoGate: (*State).gateCame,
	}
}

// organizer is act for the members that may organize the team.
func organizer(act func(*State, *member, *Command, *Result) error) func(*State, *member, *Command, *Result) error {
	return func(s *State, m *member, cmd *Command, res *Result) error {
		if !s.organizes(m) {
			return refuse("only %s can do this. Post what you need", s.members[0].ID)
		}
		return act(s, m, cmd, res)
	}
}

func (s *State) organizes(m *member) bool {
	return s.cfg.Organize == OrganizeSelf || m == s.members[0]
}

func (m *member) author() Author { return Author{Kind: ByMember, ID: m.ID} }

func (s *State) start(m *member, _ *Command, res *Result) error {
	switch m.Status { //nolint:exhaustive // those that left were refused
	case MemberDue:
	case MemberRunning:
		return refuse("%s already runs", m.ID)
	case MemberHeld:
		return refuse("%s waits for a decision", m.ID)
	default:
		return refuse("%s has nothing to do", m.ID)
	}
	res.Number = m.Number + 1
	s.emit(&Entry{Kind: EntryStarted, Member: m.ID, Number: res.Number})
	s.tell(m, res)
	return nil
}

// tell gives a member all it has not been told.
func (s *State) tell(m *member, res *Result) {
	res.Delivery = &Delivery{Events: slices.Clone(m.events), After: m.told}
	s.emit(&Entry{Kind: EntryTold, Member: m.ID})
}

func (s *State) pause(m *member, _ *Command, res *Result) error {
	if m.hasMessage() {
		s.tell(m, res)
		return nil
	}
	if !s.waits(m) {
		if len(m.events) == 0 {
			if left := s.unfinished(m); len(left) > 0 {
				res.Delivery = &Delivery{Events: left, After: m.told}
				s.emit(&Entry{Kind: EntryTold, Member: m.ID})
				return nil
			}
			if err := s.checkSettled(m); err != nil {
				return err
			}
			s.offerTo(m)
		}
		if len(m.events) > 0 {
			s.tell(m, res)
			return nil
		}
	}
	s.emit(&Entry{Kind: EntryPaused, Member: m.ID})
	if m.Status == MemberPaused { // and is not held for a decision
		s.tellStopped(m)
	}
	return nil
}

// checkSettled reports a member that stops with the gate of its proposal still to be run.
func (s *State) checkSettled(m *member) error {
	if p := s.proposal; p != nil && p.member == m.ID && !p.held {
		return malformed("%s has not said what the gate of its proposal came to", m.ID)
	}
	return nil
}

func (s *State) handBack(m *member, _ *Command, _ *Result) error {
	asked := slices.ContainsFunc(m.events, func(e Event) bool { return e.Kind == EventGate && e.Gate == "" })
	if err := s.checkSettled(m); err != nil && !asked && len(s.unfinished(m)) == 0 {
		return err
	}
	if c := s.underWay(m); c != nil {
		return malformed("%s still runs %s", m.ID, c.ID)
	}
	s.emit(&Entry{Kind: EntryHandedBack, Member: m.ID})
	return nil
}

// checkCite refuses a citation of something there is not.
func (s *State) checkCite(cite Cite) error {
	switch cite.Kind {
	case CitePost:
		if post := s.post[cite.ID]; post == nil {
			return refuse("there is no such post as %q", cite.ID)
		} else if post.Withdrawn {
			return refuse("%s was withdrawn, so nothing can follow from it", cite.ID)
		}
	case CiteCall:
		if c := s.calls[cite.ID]; c == nil || c.Status != CallReturned {
			return refuse("%q is not a tool call that returned a result, so it cannot be cited", cite.ID)
		}
	case CiteFile, CiteSource:
		if cite.ID == "" {
			return refuse("a citation of a %s names nothing", cite.Kind)
		}
	default:
		return refuse("%q is not a kind of citation", cite.Kind)
	}
	return nil
}

// checkPost refuses a post that breaks the rules of its type. Those of its citations that
// it had before are kept, whatever has become of what they name.
func (s *State) checkPost(p *NewPost, had ...Cite) error {
	if strings.TrimSpace(p.Body) == "" {
		return refuse("a post cannot be empty")
	}
	posts := 0
	for _, cite := range p.Cites {
		if err := s.checkCite(cite); err != nil && !slices.Contains(had, cite) {
			return err
		}
		if cite.Kind == CitePost {
			posts++
		}
	}
	switch p.Type {
	case Fact:
		if len(p.Cites) == posts {
			return refuse("a fact must cite a tool call, a file or a source that shows it. " +
				"Cite a tool call by the call_id that its result begins with")
		}
	case Finding:
		if posts == 0 {
			return refuse("a finding must cite the posts it follows from")
		}
	case Task, Question:
	case Notice:
		return refuse("only the runtime writes a notice")
	default:
		return refuse("%q is not a type of post", p.Type)
	}
	return nil
}

func (s *State) write(m *member, cmd *Command, res *Result) error {
	if cmd.Post == nil {
		return malformed("it has no post")
	}
	if cmd.Post.Type == Task && !s.organizes(m) {
		return refuse("only %s creates tasks. Post what is to be done as a question or a finding", s.members[0].ID)
	}
	if err := s.checkPost(cmd.Post); err != nil {
		return err
	}
	res.Post = s.addPost(m, cmd.Post)
	return nil
}

func (s *State) addPost(m *member, p *NewPost) string {
	post := &Post{
		ID: fmt.Sprintf("%s/post-%d", m.ID, m.posts+1), Author: m.author(),
		Type: p.Type, Body: p.Body, Cites: p.Cites,
	}
	if p.Type == Task {
		post.Status = TaskOpen
	}
	s.emitPost(post)
	s.tellCited(m, post, nil)
	return post.ID
}

func (s *State) emitPost(post *Post) {
	post.Position, post.At = len(s.posts)+1, s.at
	s.emit(&Entry{Kind: EntryPosted, Post: post})
}

// noticef puts a change to the team on the board.
func (s *State) noticef(format string, args ...any) {
	s.emitPost(&Post{
		ID: fmt.Sprintf("notice-%d", len(s.posts)+1), Author: Author{Kind: ByRuntime},
		Type: Notice, Body: fmt.Sprintf(format, args...),
	})
}

// standing is a post that can still be corrected or withdrawn by by.
func (s *State) standing(id string, by Author) (*Post, error) {
	post := s.post[id]
	switch {
	case post == nil:
		return nil, refuse("there is no such post as %q", id)
	case post.Type == Notice:
		return nil, refuse("%s is a notice, which stands", id)
	case by.Kind != ByHost && post.Author != by:
		return nil, refuse("only its author can change %s. Post what you disagree with, and cite it", id)
	case post.Withdrawn:
		return nil, refuse("%s was withdrawn already", id)
	}
	return post, nil
}

func (s *State) correct(m *member, cmd *Command, _ *Result) error {
	if cmd.Post == nil {
		return malformed("it has no post")
	}
	post, err := s.standing(cmd.Target, m.author())
	if err != nil {
		return err
	}
	now := &NewPost{Type: post.Type, Body: cmd.Post.Body, Cites: cmd.Post.Cites}
	if len(now.Cites) == 0 {
		now.Cites = post.Cites
	}
	if slices.Contains(now.Cites, Cite{Kind: CitePost, ID: post.ID}) {
		return refuse("%s cannot follow from itself", post.ID)
	}
	if err := s.checkPost(now, post.Cites...); err != nil {
		return err
	}
	had := post.Cites
	s.emit(&Entry{Kind: EntryCorrected, Target: post.ID, Post: &Post{Body: now.Body, Cites: now.Cites}})
	s.tellReliant(post, m.author(), &Event{Kind: EventRevised, Post: post.ID}, nil)
	s.tellCited(m, post, had)
	return nil
}

func (s *State) withdraw(cmd *Command, by Author) error {
	id := cmd.Target
	post, err := s.standing(id, by)
	if err != nil {
		return err
	}
	s.emit(&Entry{Kind: EntryWithdrawn, Target: id, Author: &by, Reason: cmd.Reason})
	what, holder := &Event{Kind: EventWithdrawn, Post: id, Reason: cmd.Reason}, post.Holder
	if holder != by.ID {
		s.event(holder, what)
	}
	s.tellReliant(post, by, what, []string{holder})
	if post.Status == TaskOpen || post.Status == TaskClaimed {
		s.emit(&Entry{Kind: EntryTask, Target: id, Outcome: TaskDropped})
	}
	return nil
}

// checkOpen refuses anything but a task that nobody holds.
func (s *State) checkOpen(id string) error {
	post := s.post[id]
	switch {
	case post == nil || post.Type != Task:
		return refuse("%q is not a task", id)
	case post.Status == TaskClaimed:
		return refuse("%s is not open: %s holds it", id, post.Holder)
	case post.Status != TaskOpen:
		return refuse("%s is not open: it is %s", id, post.Status)
	}
	return nil
}

// checkGive refuses to have a member hold a task that is not open, or that it created.
func (s *State) checkGive(id string, to *member) error {
	if err := s.checkOpen(id); err != nil {
		return err
	}
	if s.post[id].Author.ID == to.ID {
		return refuse("%s created %s, so another member has to do it", to.ID, id)
	}
	return nil
}

func (s *State) claim(m *member, cmd *Command, _ *Result) error {
	if err := s.checkGive(cmd.Target, m); err != nil {
		return err
	}
	s.emit(&Entry{Kind: EntryTask, Target: cmd.Target, Outcome: TaskClaimed, Member: m.ID})
	return nil
}

func (s *State) closeTask(m *member, cmd *Command, _ *Result) error {
	post := s.post[cmd.Target]
	switch {
	case post == nil || post.Type != Task:
		return refuse("%q is not a task", cmd.Target)
	case post.Status != TaskClaimed && post.Status != TaskOpen:
		return refuse("%s is closed: it is %s", post.ID, post.Status)
	case post.Holder == m.ID:
		return refuse("you hold %s, so you cannot close it. Post your result and cite it", post.ID)
	case !s.closes(m, post):
		return refuse("only %s closes %s, which it created. Post what you know about it and cite it",
			post.Author.ID, post.ID)
	case cmd.Outcome != TaskDone && cmd.Outcome != TaskDropped:
		return refuse("a task is closed as done or dropped, not %q", cmd.Outcome)
	}
	holder := post.Holder
	s.emit(&Entry{Kind: EntryTask, Target: post.ID, Outcome: cmd.Outcome})
	s.event(holder, &Event{Kind: EventClosed, Post: post.ID, Outcome: cmd.Outcome})
	return nil
}

// closes reports whether m may close a task: as its creator, or when that has left the team. Only
// a team that organizes itself can lose one, and there any member may.
func (s *State) closes(m *member, task *Post) bool {
	creator := s.member[task.Author.ID]
	return creator == m || !creator.inTeam()
}

// assign gives a task to a member that is told of it.
func (s *State) assign(m *member, cmd *Command, res *Result) error {
	to := s.member[cmd.Target]
	if to == nil || !to.inTeam() {
		return refuse("there is no member %q in the team", cmd.Target)
	}
	id := cmd.Task
	if id == "" {
		if to == m {
			return refuse("the member that creates a task does not do it. Give it to another, or do it without a task")
		}
		if cmd.Post == nil {
			return malformed("it has no task")
		}
		task := &NewPost{Type: Task, Body: cmd.Post.Body, Cites: cmd.Post.Cites}
		if err := s.checkPost(task); err != nil {
			return err
		}
		id = s.addPost(m, task)
		res.Post = id
	} else if err := s.checkGive(id, to); err != nil {
		return err
	}
	s.give(m, id, to)
	if to != m {
		s.event(to.ID, &Event{Kind: EventAssigned, Post: id})
	}
	return nil
}

func (s *State) give(m *member, id string, to *member) {
	by := m.author()
	s.emit(&Entry{Kind: EntryTask, Target: id, Outcome: TaskClaimed, Member: to.ID, Author: &by})
}

func (s *State) add(m *member, cmd *Command, res *Result) error {
	if !s.cfg.hasRole(cmd.Role) {
		return refuse("%q is not a role of this team", cmd.Role)
	}
	for _, body := range cmd.Tasks {
		if err := s.checkPost(&NewPost{Type: Task, Body: body}); err != nil {
			return err
		}
	}
	count := max(cmd.Count, len(cmd.Tasks), 1)
	if limit := s.cfg.MaxMembers; limit > 0 {
		if count = min(count, limit-len(s.members)); count <= 0 {
			return refuse("the team can have %d members in all, and has had them", limit)
		}
	}
	for i := range count {
		added := s.addMember(cmd.Role)
		res.Members = append(res.Members, added.ID)
		if i < len(cmd.Tasks) {
			s.give(m, s.addPost(m, &NewPost{Type: Task, Body: cmd.Tasks[i]}), added)
		}
	}
	s.noticef("%s added %s to the team.", m.ID, strings.Join(res.Members, ", "))
	return nil
}

func (s *State) addMember(role string) *member {
	s.emit(&Entry{Kind: EntryAdded, Member: fmt.Sprintf("%s-%d", role, s.byRole[role]+1), Role: role})
	return s.members[len(s.members)-1]
}

func (s *State) retire(m *member, cmd *Command, _ *Result) error {
	out := s.member[cmd.Target]
	switch {
	case out == nil || !out.inTeam():
		return refuse("there is no member %q in the team", cmd.Target)
	case out == s.members[0] && s.cfg.Organize != OrganizeSelf:
		return refuse("the lead cannot be retired")
	}
	s.leave(out, MemberRetired, fmt.Sprintf("%s retired %s from the team.", m.ID, out.ID))
	return nil
}

// unanswered are the messages that a member which goes on no more leaves without an answer.
func (s *State) unanswered(m *member) []string {
	if m.ID == s.by {
		return messages(m.events)
	}
	return append(messages(m.given), messages(m.events)...)
}

// leave takes a member out of the team, and gives back what it held.
func (s *State) leave(m *member, as MemberStatus, why string) {
	if m.Status == MemberRunning {
		s.stopped = m
	}
	s.dropped = s.unanswered(m)
	s.emit(&Entry{Kind: EntryLeft, Member: m.ID, Status: as})
	for _, id := range slices.Clone(m.tasks) {
		s.emit(&Entry{Kind: EntryTask, Target: id, Outcome: TaskOpen})
		if creator := s.post[id].Author.ID; creator != s.by {
			s.event(creator, &Event{Kind: EventStopped, Post: id, Holder: m.ID, Reason: why})
		}
	}
	if p := s.proposal; p != nil && p.member == m.ID {
		s.emit(&Entry{Kind: EntryGate, Gate: GateFailed, Reason: why})
	}
	s.noticef("%s", why)
}

// message passes a person's message to a member.
func (s *State) message(cmd *Command, _ *Result) error {
	if len(cmd.Message) == 0 || !validJSON(cmd.Message) {
		return malformed("the message is not JSON")
	}
	m := s.member[cmd.Member]
	if m == nil || !m.inTeam() {
		return refuse("there is no member %q in the team", cmd.Member)
	}
	s.event(m.ID, &Event{Kind: EventMessage, ID: cmd.ID, Message: cmd.Message})
	return nil
}

func (s *State) gone(cmd *Command, _ *Result) error {
	m := s.member[cmd.Member]
	if m == nil {
		return malformed("%q is no member", cmd.Member)
	}
	if cmd.Number != m.Number || !m.inTeam() {
		return nil // it was started again since, or has left
	}
	if cmd.Lost {
		why := fmt.Sprintf("%s was lost.", m.ID)
		if cmd.Reason != "" {
			why = fmt.Sprintf("%s was lost: %s", m.ID, cmd.Reason)
		}
		s.leave(m, MemberLost, why)
		if m == s.members[0] && s.cfg.Organize != OrganizeSelf {
			s.finish(&End{Kind: EndFailed, Reason: "the lead, " + why, Cause: cmd.Cause})
		}
		return nil
	}
	if m.Status != MemberRunning {
		return nil
	}
	s.emit(&Entry{Kind: EntryInterrupted, Member: m.ID})
	s.cutOff(m)
	return nil
}
