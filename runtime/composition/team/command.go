package team

import (
	"encoding/json"
	"time"
)

// Kind is what a Command does.
type Kind string

// What a member does. Member and Number say who, in which of its starts.
const (
	// DoStart is a member that begins to run: Number is the one before, 0 the first time.
	// Result.Number is its own from now on, and Result.Delivery what it has to know. It is
	// refused for a member with nothing to do, so that waking one twice does no harm.
	DoStart Kind = "start"
	// DoPause is a member that waits to be woken, with its conversation stored: what it was
	// told is not told again. Until then it is, to a start that follows one that was cut
	// off. If something came for it meanwhile, it
	// has not paused: Result.Delivery has it, and the member goes on.
	DoPause Kind = "pause"
	// DoHandBack is a member whose instance gives it up between two calls, with its
	// conversation stored. It is due again, and is told what is new, and what it was asked to
	// do and has not, such as to run a call that was approved.
	DoHandBack Kind = "hand_back"
	// DoPost writes Post. Only a member that organizes the team writes a task.
	DoPost Kind = "post"
	// DoCorrect replaces the text, and with Cites the citations, of Target by Post.
	DoCorrect Kind = "correct"
	// DoWithdraw withdraws the post Target, for Reason.
	DoWithdraw Kind = "withdraw"
	// DoClaim takes the open task Target.
	DoClaim Kind = "claim"
	// DoClose ends the task Target, which the member created, as Outcome. Once its creator has left
	// the team, a member that organizes it can. Who holds the task never does.
	DoClose Kind = "close"
	// DoAssign gives the member Target the open task Task, or a new one with Post.Body.
	DoAssign Kind = "assign"
	// DoAdd starts Count members, or 1, of Role, and gives each in turn a task from Tasks.
	// Result.Members are those there was room for.
	DoAdd Kind = "add"
	// DoRetire ends the part of the member Target.
	DoRetire Kind = "retire"
	// DoCalls records Calls, tool calls of the member. One without an ID is new, and gets
	// one in Result.Calls. It is recorded before it runs, and again when it has returned,
	// was denied, or is held.
	DoCalls Kind = "calls"
	// DoFinish proposes Output. With Result.Gate the runtime now runs the gate and sends
	// DoGate, and otherwise the team has ended.
	DoFinish Kind = "finish"
	// DoGate is what the gate of the member's proposal came to, as Gate. Output is what it
	// returned.
	DoGate Kind = "gate"
)

// What a host does. Member, where it is set, is whom it does it to.
const (
	// DoHostWithdraw withdraws the post Target, for Reason, as a person asked whom the host
	// lets do it.
	DoHostWithdraw Kind = "host_withdraw"
	// DoMessage passes Member the Message of a person. It wakes the member, also one that
	// waits for a decision, which waits for that again when it next pauses. It is not a post.
	DoMessage Kind = "message"
	// DoDecide decides the held call Target, or, when Target is empty, the held gate, by
	// Decision.
	DoDecide Kind = "decide"
	// DoGone reports that Number, a start of Member, was cut off and runs no more. The member is started
	// again, or, with Lost, is out of the team. A report on an earlier start does nothing.
	DoGone Kind = "gone"
	// DoLimit sets Config.MaxMembers to Count.
	DoLimit Kind = "limit"
	// DoEnd ends the team as End, for a limit that was reached or a cancel.
	DoEnd Kind = "end"
	// DoResumed records that the composition has gone on from the team's end. Keep that end
	// until the host has stored the run: one that is cut off before asks for it again.
	DoResumed Kind = "resumed"
)

// ByHost reports whether a command is one that only a host may send. A host that takes
// commands from its members' instances refuses these. So is any kind this version does not
// know.
func (k Kind) ByHost() bool { return memberCommands[k] == nil }

// GateOutcome is what a gate came to.
type GateOutcome string

// What a gate can come to.
const (
	GatePassed GateOutcome = "passed"
	GateFailed GateOutcome = "failed" // the member is told why, and goes on
	GateHeld   GateOutcome = "held"   // for a decision, DoDecide
	GateError  GateOutcome = "error"  // it did not run: the team has failed
	GateDenied GateOutcome = "denied" // the host refused it: the team has failed
)

// Command is one thing done to a team.
type Command struct {
	// ID names the command. Sent again with the same ID, as after a reply that was lost,
	// it is done once and has the same Result, also when that was to refuse it.
	ID string    `json:"id"`
	At time.Time `json:"at,omitzero"`

	Kind   Kind   `json:"kind"`
	Member string `json:"member,omitempty"`
	Number int    `json:"number,omitempty"`
	// By is whom the host acts for, in its own terms. It is kept in the history only.
	By string `json:"by,omitempty"`

	// What each Kind reads is in its comment.
	Target   string          `json:"target,omitempty"`
	Task     string          `json:"task,omitempty"`
	Post     *NewPost        `json:"post,omitempty"`
	Outcome  TaskStatus      `json:"outcome,omitempty"`
	Role     string          `json:"role,omitempty"`
	Count    int             `json:"count,omitempty"`
	Tasks    []string        `json:"tasks,omitempty"`
	Calls    []Call          `json:"calls,omitempty"`
	Output   json.RawMessage `json:"output,omitempty"`
	Gate     GateOutcome     `json:"gate,omitempty"`
	Decision *Decision       `json:"decision,omitempty"`
	Lost     bool            `json:"lost,omitempty"`
	// Message is any JSON: the text itself, or where the host keeps it.
	Message json.RawMessage `json:"message,omitempty"`
	End     *End            `json:"end,omitempty"`
	Reason  string          `json:"reason,omitempty"`
	// Cause is that of a DoGone that is Lost, and of a DoGate. If it ends the team, End has it.
	Cause *Cause `json:"cause,omitempty"`
	// Extras are arguments that a host added to a team tool. The rules ignore them, and they
	// are not stored: a board that wants them reads them here.
	Extras map[string]any `json:"extras,omitempty"`
}

// NewPost is a post to write.
type NewPost struct {
	Type  PostType `json:"type,omitempty"`
	Body  string   `json:"body"`
	Cites []Cite   `json:"cites,omitempty"`
}

// Decision is what became of a held call. With Denied it does not run. With Output it was
// answered, and does not have to. Otherwise it was approved, and its member runs it.
type Decision struct {
	Denied bool            `json:"denied,omitempty"`
	Reason string          `json:"reason,omitempty"`
	Output json.RawMessage `json:"output,omitempty"`
}

// Runs reports whether the decision is that the member is to run the call.
func (d *Decision) Runs() bool { return d != nil && !d.Denied && len(d.Output) == 0 }

// Result is what came of a Command.
type Result struct {
	// Refused says which rule the command broke, in words its member can act on. Nothing
	// was done then, and nothing is when the same command comes again.
	Refused string `json:"refused,omitempty"`
	// Post, Members and Calls are the IDs the command made.
	Post    string   `json:"post,omitempty"`
	Members []string `json:"members,omitempty"`
	Calls   []string `json:"calls,omitempty"`
	// Number is the member's own, after DoStart.
	Number int `json:"number,omitempty"`
	// Delivery is what a member is told after DoStart, and after a DoPause that did not
	// pause it.
	Delivery *Delivery `json:"delivery,omitempty"`
	// Gate asks for the gate to be run on the proposal.
	Gate bool `json:"gate,omitempty"`
	// Proposal is the number of the proposal the gate is for: 1 for the team's first. It
	// names the call of the gate, so that one that is made again is known for a repeat.
	Proposal int `json:"proposal,omitempty"`
	// Wake are the members that are now due, and Stop those that run and should not.
	Wake []Due    `json:"wake,omitempty"`
	Stop []Member `json:"stop,omitempty"`
	// Unanswered are the IDs of the messages that nobody will answer now, because this
	// command ended the team, or the part of the member they were for: those it had not been
	// given, and those it was given in the start that this cuts off. It may have answered
	// one of the latter all the same, before it was told of something else. Those of the
	// member that gave the command are not among them, unless it had not been given them: it
	// is not cut off.
	Unanswered []string `json:"unanswered,omitempty"`
	// End is how the team ended, when this command ended it.
	End *End `json:"end,omitempty"`
}

// Delivery is what a member is told when it begins to run, or would have paused.
type Delivery struct {
	Events []Event `json:"events,omitempty"`
	// Tasks are those the member holds.
	Tasks []string `json:"tasks,omitempty"`
	// After is the position of the last post there was when it was last told anything.
	After int `json:"after"`
	// Team is what the team was created with, and Members who is in it now.
	Team    *Config  `json:"team,omitempty"`
	Members []Member `json:"members,omitempty"`
	// Proposal is the output the member proposed whose gate has not come to anything yet.
	Proposal *Proposal `json:"proposal,omitempty"`
}

// Proposal is an output that a member proposed.
type Proposal struct {
	Number int             `json:"number"` // Result.Proposal
	Output json.RawMessage `json:"output"`
}
