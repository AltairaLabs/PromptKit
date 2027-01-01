// Package team has the rules of a composition's team step (RFC 0022): who may do what,
// what is on the board, who is woken by it, and when the team has ended.
//
// The rules are a state machine. State.Apply takes a Command and returns the entries that
// record it, or a refusal. It starts nothing, reads no clock and calls no model, so a host
// can run it where it stores its boards, without the rest of PromptKit.
//
// A Board is what the members of a team share. A host plugs in its own, or uses NewBoard.
// Package teamtest checks one against the rules.
package team

import (
	"encoding/json"
	"errors"
	"time"
)

// The errors of a Board, and of a State. A command that breaks a rule of the team is not
// an error: see Result.Refused.
var (
	// ErrStale is returned to a member that has been started again since: what it was
	// told, and what it does, no longer counts.
	ErrStale = errors.New("team: the member has been started again elsewhere")
	// ErrEnded is returned for a command to a team that has ended.
	ErrEnded = errors.New("team: the team has ended")
	// ErrNoTeam is returned for a team that was not created.
	ErrNoTeam = errors.New("team: no such team")
	// ErrNotMember is returned for a read by one that is not in the team, or not any more.
	ErrNotMember = errors.New("team: only current members can read the board")
	// ErrUnknownEntry is returned for an entry of a kind or format this version does not
	// know. A later version wrote it, and leaving it out would give another team.
	ErrUnknownEntry = errors.New("team: an entry this version does not know")
	// ErrBadCommand is returned for a command that no caller should send, such as one
	// without an ID.
	ErrBadCommand = errors.New("team: malformed command")
)

// Who may organize a team (Config.Organize).
const (
	OrganizeLead = "lead" // the first member started. The default
	OrganizeSelf = "self" // every member
)

// Config is what a team is created with. Its members get their IDs from their role and the
// order they join in: "lead-1", "worker-1", "worker-2".
type Config struct {
	// Goal is what the team is to achieve: the step's resolved goal.
	Goal json.RawMessage `json:"goal,omitempty"`
	// Roles are those a member may have, and Start those of the first members.
	Roles []Role   `json:"roles"`
	Start []string `json:"start"`
	// Organize says who may add and retire members, assign tasks and propose the output.
	Organize string `json:"organize,omitempty"`
	// Gated reports that a proposal has to pass a gate before it ends the team.
	Gated bool `json:"gated,omitempty"`
	// Pack identifies the pack that every member has to run.
	Pack string `json:"pack,omitempty"`
	// MaxMembers is how many members may be started in all, those of Start included. A board of
	// the host's own, one that wraps NewBoard's among them, is given 0 unless the host set
	// limits.Limits.TeamMembers. 0 is no limit here: such a board has to keep one of its own.
	MaxMembers int `json:"max_members,omitempty"`
}

// Role is one a member of the team may have: a prompt of the pack.
type Role struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// PostType is what a post holds.
type PostType string

// The types of a post.
const (
	Fact     PostType = "fact"     // something observed, with evidence
	Finding  PostType = "finding"  // a conclusion, from other posts
	Task     PostType = "task"     // work to do
	Question PostType = "question" // answered by a post that cites it
	Notice   PostType = "notice"   // a change to the team, written by the runtime
)

// AuthorKind is what wrote a post. The runtime sets it, so that a post cannot claim it.
type AuthorKind string

// What can write a post.
const (
	ByMember  AuthorKind = "member"
	ByRuntime AuthorKind = "runtime" // writes notices
	ByHost    AuthorKind = "host"    // withdraws posts, and writes none
)

// Author is who wrote a post, or withdrew one. ID is a member's.
type Author struct {
	Kind AuthorKind `json:"kind"`
	ID   string     `json:"id,omitempty"`
}

// CiteKind is what a citation names.
type CiteKind string

// What a post can cite.
const (
	CitePost   CiteKind = "post"
	CiteCall   CiteKind = "call"   // a tool call a member made
	CiteFile   CiteKind = "file"   // recorded as given
	CiteSource CiteKind = "source" // recorded as given
)

// Cite is what a post rests on.
type Cite struct {
	Kind CiteKind `json:"kind"`
	ID   string   `json:"id"`
}

// TaskStatus is what has become of a task.
type TaskStatus string

// The statuses of a task.
const (
	TaskOpen    TaskStatus = "open"
	TaskClaimed TaskStatus = "claimed"
	TaskDone    TaskStatus = "done"
	TaskDropped TaskStatus = "dropped"
)

// Post is one entry of the board, as it is now.
type Post struct {
	ID       string    `json:"id"`
	Position int       `json:"position"` // from 1, without gaps
	Author   Author    `json:"author"`
	At       time.Time `json:"at,omitzero"`
	Type     PostType  `json:"type"`
	Body     string    `json:"body"`
	Cites    []Cite    `json:"cites,omitempty"`
	// Revisions counts the times its author corrected it. The history has the earlier texts.
	Revisions int `json:"revisions,omitempty"`
	// Withdrawn reports that it no longer stands, WithdrawnBy who said so, and Reason why.
	Withdrawn   bool    `json:"withdrawn,omitempty"`
	WithdrawnBy *Author `json:"withdrawn_by,omitempty"`
	Reason      string  `json:"reason,omitempty"`
	// Status and Holder are a task's.
	Status TaskStatus `json:"status,omitempty"`
	Holder string     `json:"holder,omitempty"`
}

// MemberStatus is what a member is doing.
type MemberStatus string

// The statuses of a member.
const (
	// MemberDue is one that has a reason to run and has not been started.
	MemberDue     MemberStatus = "due"
	MemberRunning MemberStatus = "running"
	// MemberPaused is one that waits for something to wake it.
	MemberPaused MemberStatus = "paused"
	// MemberHeld is one that waits for the decision on a call it made.
	MemberHeld    MemberStatus = "held"
	MemberRetired MemberStatus = "retired"
	MemberLost    MemberStatus = "lost"
)

// Member is a member of the team, as it is now. Number counts the times it was started.
type Member struct {
	ID     string       `json:"id"`
	Role   string       `json:"role"`
	Status MemberStatus `json:"status"`
	Number int          `json:"number"`
}

// CallStatus is what has become of a tool call.
type CallStatus string

// The statuses of a tool call.
const (
	CallStarted  CallStatus = "started"  // it is about to run, or runs
	CallReturned CallStatus = "returned" // with a result, or an error: it is evidence
	CallDenied   CallStatus = "denied"
	CallHeld     CallStatus = "held"
	CallApproved CallStatus = "approved" // its member is to run it now
	CallUnknown  CallStatus = "unknown"  // it was cut off, and may have run
)

// Call is a tool call that a member made. Calls to the team tools are not among them.
type Call struct {
	ID     string     `json:"id,omitempty"` // the team's, "worker-1/call-3"
	Tool   string     `json:"tool,omitempty"`
	Status CallStatus `json:"status"`
	// Args are kept for a held call, which has to run once it is approved. Other members
	// are not shown them.
	Args json.RawMessage `json:"args,omitempty"`
	// CallKey is a held call's tools.CallOrigin.CallKey. A host that raised an approval as
	// the call was made can match it with the call on the board by this.
	CallKey string `json:"call_key,omitempty"`
}

// EventKind is why a member has something waiting.
type EventKind string

// The kinds of Event.
const (
	EventAssigned  EventKind = "assigned"  // Post is a task it now holds
	EventOpenTask  EventKind = "open_task" // Post is a task nobody holds
	EventCited     EventKind = "cited"     // Post cites one of its own
	EventRevised   EventKind = "revised"   // Post, which its own rest on, was corrected
	EventWithdrawn EventKind = "withdrawn" // Post, its own or one they rest on, was withdrawn
	EventClosed    EventKind = "closed"    // Post, a task it made or gave out, ended as Outcome
	// EventUnclosed is a task, Post, that is not closed while nobody can go on. The member holds it,
	// or made it or gave it out, and Holder has done nothing about it.
	EventUnclosed EventKind = "unclosed"
	EventDecided  EventKind = "decided" // Call was approved, denied or answered
	EventUnknown  EventKind = "unknown" // Call was cut off: it may have run
	// EventGate is about the gate of its proposal. With Gate it did not pass, as Output says.
	// Otherwise it was decided, as Call says, or cut off: the member is to go on with it.
	EventGate EventKind = "gate"
	// EventMessage is a person's Message, which the host passed on to this member alone.
	EventMessage EventKind = "message"
)

// Event is something a member has to be told.
type Event struct {
	Kind    EventKind  `json:"kind"`
	Post    string     `json:"post,omitempty"`
	Outcome TaskStatus `json:"outcome,omitempty"`
	// Holder is who holds the task of an EventUnclosed, when that is not the member itself.
	Holder string `json:"holder,omitempty"`
	// Call is the call that was decided or cut off. An approved one has its Args.
	Call *Call `json:"call,omitempty"`
	// Output answers the call, or the gate, that a person or client answered itself.
	Output json.RawMessage `json:"output,omitempty"`
	Gate   GateOutcome     `json:"gate,omitempty"`
	Reason string          `json:"reason,omitempty"`
	// Message is as the host gave it, and ID that of the DoMessage command. A member that was
	// cut off is given it again, with the same ID.
	Message json.RawMessage `json:"message,omitempty"`
	ID      string          `json:"id,omitempty"`
}

// EndKind is how a team ended.
type EndKind string

// How a team can end.
const (
	EndAccepted EndKind = "accepted" // with an output
	EndStalled  EndKind = "stalled"  // nobody could go on
	EndFailed   EndKind = "failed"
	EndDenied   EndKind = "denied" // the call of its gate was refused: another try cannot help
	EndBudget   EndKind = "budget_exhausted"
	EndCanceled EndKind = "canceled"
)

// End is how the team ended.
type End struct {
	Kind   EndKind         `json:"kind"`
	Output json.RawMessage `json:"output,omitempty"`
	Reason string          `json:"reason,omitempty"`
	// Cause is what kind of error ended it, when that decides what the step does next.
	Cause *Cause `json:"cause,omitempty"`
}

// Cause is what an error was, beside its words, for whoever takes up the team's end: it can be
// another process than the one that had the error.
type Cause struct {
	// Final is an error that another attempt at the step would only repeat.
	Final bool `json:"final,omitempty"`
	// Budget is a limit that was reached, and Limit its name.
	Budget bool   `json:"budget,omitempty"`
	Limit  string `json:"limit,omitempty"`
}

// Due is something a host has to see to: start Member, or, with Run, have the composition
// go on, because the team has ended.
type Due struct {
	Member string `json:"member,omitempty"`
	Role   string `json:"role,omitempty"`
	// Number is the member's last start, as DoStart has it.
	Number int  `json:"number,omitempty"`
	Run    bool `json:"run,omitempty"`
}
