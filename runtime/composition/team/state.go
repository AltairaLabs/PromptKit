package team

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// EntryFormat is the version of Entry this package writes.
const EntryFormat = 1

// EntryKind is what an Entry records.
type EntryKind string

// The kinds of Entry.
const (
	EntryCreated     EntryKind = "created"
	EntryAdded       EntryKind = "added"       // Member, in Role
	EntryStarted     EntryKind = "started"     // Member, as Number
	EntryPaused      EntryKind = "paused"      // Member, or held when it waits for a decision
	EntryInterrupted EntryKind = "interrupted" // Member runs no more, and is due again
	EntryLeft        EntryKind = "left"        // Member, as Status
	EntryPosted      EntryKind = "posted"      // Post
	EntryCorrected   EntryKind = "corrected"   // Target, by Post
	EntryWithdrawn   EntryKind = "withdrawn"   // Target, by Author
	EntryTask        EntryKind = "task"        // Target is now Outcome, held by Member
	EntryOffered     EntryKind = "offered"     // the task Target, to Member
	EntryReported    EntryKind = "reported"    // Target's holder has paused, to its creator
	EntryEvent       EntryKind = "event"       // Event, for Member
	EntryTold        EntryKind = "told"        // Member, of all its events
	EntryCall        EntryKind = "call"        // Call, by Member
	EntryProposed    EntryKind = "proposed"    // Output, by Member
	EntryGate        EntryKind = "gate"        // the proposal's, as Gate
	EntryLimit       EntryKind = "limit"       // Number is the new Config.MaxMembers
	EntryEnded       EntryKind = "ended"       // as End
	EntryResumed     EntryKind = "resumed"
	EntryRefused     EntryKind = "refused"     // Done, as its Result says
	EntryHandedBack  EntryKind = "handed_back" // Member is due again
)

// Entry is one thing that happened in a team. A team is the sequence of its entries: a
// host stores them in order and unchanged, and can show them as the team's history.
type Entry struct {
	Format   int       `json:"format"`
	Position int       `json:"position"` // from 1, without gaps
	At       time.Time `json:"at,omitzero"`
	Kind     EntryKind `json:"kind"`

	Member  string          `json:"member,omitempty"`
	Number  int             `json:"number,omitempty"`
	Role    string          `json:"role,omitempty"`
	Status  MemberStatus    `json:"status,omitempty"`
	Target  string          `json:"target,omitempty"`
	Outcome TaskStatus      `json:"outcome,omitempty"`
	Author  *Author         `json:"author,omitempty"`
	Post    *Post           `json:"post,omitempty"`
	Event   *Event          `json:"event,omitempty"`
	Call    *Call           `json:"call,omitempty"`
	Output  json.RawMessage `json:"output,omitempty"`
	Gate    GateOutcome     `json:"gate,omitempty"`
	End     *End            `json:"end,omitempty"`
	Reason  string          `json:"reason,omitempty"`
	Config  *Config         `json:"config,omitempty"`

	// Done is on the last entry of each command, and says which it was.
	Done *Done `json:"done,omitempty"`
}

// Done is a command that was done, or refused, and what came of it.
type Done struct {
	ID     string  `json:"id"`
	Kind   Kind    `json:"kind"`
	Member string  `json:"member,omitempty"`
	By     string  `json:"by,omitempty"` // Command.By
	Result *Result `json:"result"`
}

// member is a Member and what only the rules see of it.
type member struct {
	Member
	posts, calls int      // made so far
	events       []Event  // it has not been told of
	given        []Event  // it was told of since it last paused
	tasks        []string // it holds
	waiting      int      // for decisions on calls it made
	told         int      // the number of posts there were when it was last told anything
}

func (m *member) due() Due { return Due{Member: m.ID, Role: m.Role, Number: m.Number} }

func (m *member) inTeam() bool { return m.Status != MemberRetired && m.Status != MemberLost }

// hasMessage reports whether a person's message waits for the member.
func (m *member) hasMessage() bool { return len(messages(m.events)) > 0 }

// messages are the IDs of the messages among events.
func messages(events []Event) []string {
	var ids []string
	for i := range events {
		if events[i].Kind == EventMessage {
			ids = append(ids, events[i].ID)
		}
	}
	return ids
}

// task is what the rules know of a task post besides its status and holder.
type task struct {
	offered  map[string]bool // members told that it is open, since it last was
	last     string          // the last one of them
	reported bool            // its creator knows that this holder has paused
}

// call is a Call and who made it.
type call struct {
	Call
	member string
}

// proposal is an output whose gate has not come to anything yet.
type proposal struct {
	member string
	output json.RawMessage
	number int
	held   bool
	// of the gate's call that is held
	tool, callKey string
}

// State is a team, as its entries have it. It is not safe for concurrent use.
type State struct {
	cfg      Config
	position int

	members  []*member
	member   map[string]*member
	byRole   map[string]int
	posts    []*Post
	post     map[string]*Post
	open     []string // tasks nobody holds, in order
	tasks    map[string]*task
	calls    map[string]*call
	proposal *proposal
	proposed int // the proposals so far
	end      *End
	resumed  bool
	done     map[string]*Done // by the ID of the command

	pending []Entry  // of the command being applied
	stopped *member  // whom it had to stop
	dropped []string // the messages a member it took out had not answered
	by      string   // the member that gave it, or "" for the host
	at      time.Time
}

// New returns the first entries of a team.
func New(cfg *Config, at time.Time) ([]Entry, error) {
	if err := checkConfig(cfg); err != nil {
		return nil, err
	}
	s := &State{at: at}
	s.emit(&Entry{Kind: EntryCreated, Config: cfg.clone()})
	for _, role := range s.cfg.Start {
		s.addMember(role)
	}
	return s.pending, nil
}

func checkConfig(cfg *Config) error {
	if len(cfg.Start) == 0 {
		return fmt.Errorf("%w: a team needs a member to start", ErrBadCommand)
	}
	for _, role := range cfg.Start {
		if !cfg.hasRole(role) {
			return fmt.Errorf("%w: %q is not a role of the team", ErrBadCommand, role)
		}
	}
	if cfg.Organize != "" && cfg.Organize != OrganizeLead && cfg.Organize != OrganizeSelf {
		return fmt.Errorf("%w: organize is %q, not lead or self", ErrBadCommand, cfg.Organize)
	}
	if cfg.MaxMembers > 0 && len(cfg.Start) > cfg.MaxMembers {
		return fmt.Errorf("%w: %d members start, and the limit is %d", ErrBadCommand, len(cfg.Start), cfg.MaxMembers)
	}
	return nil
}

func (c *Config) clone() *Config {
	own := *c
	own.Roles, own.Start = slices.Clone(c.Roles), slices.Clone(c.Start)
	return &own
}

func (c *Config) hasRole(name string) bool {
	return slices.ContainsFunc(c.Roles, func(r Role) bool { return r.Name == name })
}

// Replay returns the team that entries, all of it, record.
func Replay(entries []Entry) (*State, error) {
	if len(entries) == 0 {
		return nil, ErrNoTeam
	}
	if entries[0].Kind != EntryCreated {
		return nil, fmt.Errorf("team: the history does not begin with the team: %q", entries[0].Kind)
	}
	s := &State{}
	if err := s.Advance(entries...); err != nil {
		return nil, err
	}
	return s, nil
}

// Advance takes the state on by entries another State made. They have to follow the last
// one it has. After an error the state is not to be used.
func (s *State) Advance(entries ...Entry) error {
	for i := range entries {
		e := &entries[i]
		if e.Position != s.position+1 {
			return fmt.Errorf("team: entry %d follows %d", e.Position, s.position)
		}
		if e.Format != EntryFormat {
			return fmt.Errorf("%w: format %d", ErrUnknownEntry, e.Format)
		}
		if err := s.take(e); err != nil {
			return err
		}
	}
	return nil
}

// emit records e as the next entry of the command being applied, and takes it.
func (s *State) emit(e *Entry) {
	e.Format, e.Position, e.At = EntryFormat, s.position+1, s.at
	_ = s.take(e) // of a kind this package has
	s.pending = append(s.pending, *e)
}

// take is what an entry does to the state.
func (s *State) take(e *Entry) error {
	switch e.Kind {
	case EntryCreated:
		*s = State{
			cfg: *e.Config.clone(), pending: s.pending, at: s.at, byRole: map[string]int{},
			member: map[string]*member{}, post: map[string]*Post{},
			tasks: map[string]*task{}, calls: map[string]*call{}, done: map[string]*Done{},
		}
	case EntryAdded, EntryStarted, EntryPaused, EntryInterrupted, EntryHandedBack, EntryLeft,
		EntryEvent, EntryTold:
		s.takeMember(e)
	case EntryPosted, EntryCorrected, EntryWithdrawn, EntryTask, EntryOffered, EntryReported:
		s.takeBoard(e)
	case EntryCall:
		s.takeCall(e)
	case EntryProposed:
		s.proposed++
		s.proposal = &proposal{member: e.Member, output: e.Output, number: s.proposed}
	case EntryGate:
		s.takeGate(e)
	case EntryLimit:
		s.cfg.MaxMembers = e.Number
	case EntryEnded:
		s.end, s.proposal = e.End, nil
	case EntryResumed:
		s.resumed = true
	case EntryRefused: // its result is kept below
	default:
		return fmt.Errorf("%w: %q", ErrUnknownEntry, e.Kind)
	}
	s.position = e.Position
	if e.Done != nil {
		s.done[e.Done.ID] = e.Done
	}
	return nil
}

func (s *State) takeMember(e *Entry) {
	if e.Kind == EntryAdded {
		s.byRole[e.Role]++
		m := &member{Member: Member{ID: e.Member, Role: e.Role, Status: MemberDue}}
		s.members, s.member[m.ID] = append(s.members, m), m
		return
	}
	m := s.member[e.Member]
	switch e.Kind { //nolint:exhaustive // the entries on a member
	case EntryStarted:
		m.Status, m.Number = MemberRunning, e.Number
	case EntryPaused:
		m.Status = MemberPaused
		s.keepUnfinished(m)
		if s.waits(m) {
			m.Status = MemberHeld
		}
	case EntryInterrupted:
		m.Status = MemberDue
		for i := range m.given {
			// It claimed the task, and its conversation may not say so.
			if e := &m.given[i]; e.Kind == EventOpenTask && s.post[e.Post].Holder == m.ID {
				e.Kind = EventAssigned
			}
		}
		m.events = append(slices.DeleteFunc(m.given, s.outdated), m.events...)
		m.given = nil
	case EntryHandedBack:
		m.Status = MemberDue
		s.keepUnfinished(m)
	case EntryLeft:
		m.Status, m.events, m.given = e.Status, nil, nil
	case EntryEvent:
		m.events = append(m.events, *e.Event)
		if m.Status == MemberPaused || m.Status == MemberHeld && (!s.waits(m) || m.hasMessage()) {
			m.Status = MemberDue
		}
	case EntryTold:
		m.given = append(m.given, m.events...)
		m.events, m.told = nil, len(s.posts)
	}
}

// unfinished are the events a member was told of that ask it to do something it has not done:
// run a call that was approved, or go on with a gate that was decided.
func (s *State) unfinished(m *member) []Event {
	var left []Event
	for i := range m.given {
		e := &m.given[i]
		asks := e.Kind == EventDecided && e.Call.Status == CallApproved || e.Kind == EventGate && e.Gate == ""
		if asks && !s.outdated(*e) {
			left = append(left, *e)
		}
	}
	return left
}

// keepUnfinished has a member that stops be told again of what is unfinished. The rest is in
// its conversation.
func (s *State) keepUnfinished(m *member) {
	m.events, m.given = append(s.unfinished(m), m.events...), nil
}

// outdated reports whether an event that a member was told of no longer holds: the member,
// or another, has done something about it.
func (s *State) outdated(e Event) bool {
	switch e.Kind { //nolint:exhaustive // the others tell what happened
	case EventOpenTask:
		return s.post[e.Post].Status != TaskOpen
	case EventAssigned:
		return s.post[e.Post].Status != TaskClaimed
	case EventStopped:
		return e.Reason == "" && s.post[e.Post].Holder != e.Holder
	case EventDecided:
		return e.Call.Status == CallApproved && s.calls[e.Call.ID].Status != CallApproved
	case EventGate:
		return e.Gate == "" && s.proposal == nil
	default:
		return false
	}
}

func (s *State) takeBoard(e *Entry) {
	switch e.Kind { //nolint:exhaustive // the entries on a post
	case EntryPosted:
		post := *e.Post
		s.posts, s.post[post.ID] = append(s.posts, &post), &post
		if m := s.member[post.Author.ID]; m != nil {
			m.posts++
		}
		if post.Type == Task {
			s.tasks[post.ID] = &task{offered: map[string]bool{}}
			s.open = append(s.open, post.ID)
		}
		s.talkedOf(post.Author, post.Cites)
	case EntryCorrected:
		post := s.post[e.Target]
		s.talkedOf(post.Author, e.Post.Cites)
		post.Body, post.Cites = e.Post.Body, e.Post.Cites
		post.Revisions++
	case EntryWithdrawn:
		post := s.post[e.Target]
		post.Withdrawn, post.WithdrawnBy, post.Reason = true, e.Author, e.Reason
	case EntryTask:
		s.takeTask(e)
	case EntryOffered:
		t := s.tasks[e.Target]
		t.offered[e.Member], t.last = true, e.Member
	case EntryReported:
		s.tasks[e.Target].reported = true
	}
}

// talkedOf has the creator of each task that it cites be told again when the holder pauses.
func (s *State) talkedOf(by Author, cites []Cite) {
	for _, cite := range cites {
		if t := s.tasks[cite.ID]; cite.Kind == CitePost && t != nil && s.post[cite.ID].Author == by {
			t.reported = false
			s.forgetStop(cite.ID)
		}
	}
}

// forgetStop drops the news that the holder of a task has paused, if its creator has not been
// told yet: it has dealt with the task since.
func (s *State) forgetStop(task string) {
	if m := s.member[s.post[task].Author.ID]; m != nil {
		m.events = slices.DeleteFunc(m.events, func(e Event) bool {
			return e.Kind == EventStopped && e.Post == task && e.Reason == ""
		})
	}
}

// takeTask is what becomes of a task that changes hands, or ends.
func (s *State) takeTask(e *Entry) {
	same := func(id string) bool { return id == e.Target }
	post, t := s.post[e.Target], s.tasks[e.Target]
	s.open = slices.DeleteFunc(s.open, same)
	if m := s.member[post.Holder]; m != nil {
		m.tasks = slices.DeleteFunc(m.tasks, same)
	}
	post.Status, post.Holder = e.Outcome, e.Member
	s.forgetStop(post.ID)
	if m := s.member[post.Holder]; m != nil {
		m.tasks = append(m.tasks, post.ID)
	}
	if e.Outcome == TaskOpen {
		*t = task{offered: map[string]bool{}}
		s.open = append(s.open, post.ID)
	}
}

func (s *State) takeCall(e *Entry) {
	c, m := s.calls[e.Call.ID], s.member[e.Member]
	if c == nil {
		m.calls++
		c = &call{member: e.Member}
		s.calls[e.Call.ID] = c
	}
	if c.Status == CallHeld {
		m.waiting--
	}
	c.Call = *e.Call
	if c.Status == CallHeld {
		m.waiting++
	}
}

func (s *State) takeGate(e *Entry) {
	switch e.Gate { //nolint:exhaustive // the others end the team
	case GateHeld:
		s.proposal.held = true
		if e.Call != nil {
			s.proposal.tool, s.proposal.callKey = e.Call.Tool, e.Call.CallKey
		}
		s.settled(s.member[s.proposal.member]) // until it is decided
	case GateFailed:
		m := s.member[s.proposal.member]
		s.settled(m)
		m.given = append(m.given, Event{Kind: EventGate, Gate: GateFailed, Output: e.Output})
		s.proposal = nil
	case "": // decided, and to be settled by the member
		s.proposal.held = false
	}
}

// settled takes back what asked a member to go on with the gate of its proposal.
func (*State) settled(m *member) {
	m.given = slices.DeleteFunc(m.given, func(e Event) bool { return e.Kind == EventGate && e.Gate == "" })
}

// waits reports whether a member has a call, or the gate of its proposal, held.
func (s *State) waits(m *member) bool {
	return m.waiting > 0 || s.proposal != nil && s.proposal.member == m.ID && s.proposal.held
}

// Position is that of the last entry the state has.
func (s *State) Position() int { return s.position }

// Ended is how the team ended, or nil.
func (s *State) Ended() *End {
	if s.end == nil {
		return nil
	}
	end := *s.end
	return &end
}

// Members are all that were ever in the team, in the order they joined it.
func (s *State) Members() []Member {
	members := make([]Member, len(s.members))
	for i, m := range s.members {
		members[i] = m.Member
	}
	return members
}

// CanRead returns ErrNotMember unless id is a member of the team now, and ErrStale unless
// number is that of its last start.
func (s *State) CanRead(id string, number int) error {
	m := s.member[id]
	switch {
	case s.end != nil || m == nil || !m.inTeam():
		return ErrNotMember
	case number != m.Number || m.Status != MemberRunning:
		return ErrStale
	}
	return nil
}

// Due is what the host has to see to now. It is the same until it has been done, so a host
// that lost track can ask again.
func (s *State) Due() []Due {
	if s.end != nil {
		if s.resumed {
			return nil
		}
		return []Due{{Run: true}}
	}
	var due []Due
	for _, m := range s.members {
		if m.Status == MemberDue {
			due = append(due, m.due())
		}
	}
	return due
}

// HeldCall is a call that waits for a decision.
type HeldCall struct {
	Member string `json:"member"`
	Call   Call   `json:"call"`
	// Gate marks the gate of Member's proposal. Its Args are the proposal. Its Tool and
	// CallKey are those of the gate's call, when DoGate had them.
	Gate bool `json:"gate,omitempty"`
	// Proposal is the number of that proposal, as Result.Proposal has it.
	Proposal int `json:"proposal,omitempty"`
}

// Held are the calls that wait for a decision, by ID.
func (s *State) Held() []HeldCall {
	var held []HeldCall
	for _, id := range slices.Sorted(maps.Keys(s.calls)) {
		if c := s.calls[id]; c.Status == CallHeld && s.member[c.member].inTeam() {
			held = append(held, HeldCall{Member: c.member, Call: c.Call})
		}
	}
	if p := s.proposal; p != nil && p.held {
		held = append(held, HeldCall{
			Member: p.member, Call: Call{
				Tool: p.tool, CallKey: p.callKey, Status: CallHeld, Args: p.output,
			}, Gate: true, Proposal: p.number,
		})
	}
	return held
}

// Query says which posts to read. The zero value reads all of them.
type Query struct {
	IDs    []string   `json:"ids,omitempty"`
	After  int        `json:"after,omitempty"` // the position
	Types  []PostType `json:"types,omitempty"`
	Author string     `json:"author,omitempty"` // a member's ID
	Text   string     `json:"text,omitempty"`   // in the body, whatever its case
	Limit  int        `json:"limit,omitempty"`
	// Extras are arguments that a host added to a team tool. A board that
	// wants them reads them here.
	Extras map[string]any `json:"extras,omitempty"`
}

func (q *Query) matches(p *Post) bool {
	return p.Position > q.After &&
		(len(q.IDs) == 0 || slices.Contains(q.IDs, p.ID)) &&
		(len(q.Types) == 0 || slices.Contains(q.Types, p.Type)) &&
		(q.Author == "" || q.Author == p.Author.ID) &&
		strings.Contains(strings.ToLower(p.Body), strings.ToLower(q.Text))
}

// Posts are those q asks for, as they are now, in order.
func (s *State) Posts(q *Query) []Post {
	var posts []Post
	for _, p := range s.posts {
		if q.Limit > 0 && len(posts) == q.Limit {
			break
		}
		if q.matches(p) {
			post := *p
			post.Cites = slices.Clone(p.Cites)
			posts = append(posts, post)
		}
	}
	return posts
}
