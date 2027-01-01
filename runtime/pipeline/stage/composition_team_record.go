package stage

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamtools"
)

// TeamRecord is what a team step came to (CompositionRecorder), whether or not it succeeded.
//
// It has what the process that runs the step knows, and what the board has. For a team whose
// members a teamhost.Host runs, or that went on after a crash, that is not Proposals, AddedBy and
// Reason.
type TeamRecord struct {
	// Members are all that were in the team, in the order they joined it.
	Members []TeamMemberRecord `json:"members,omitempty"`
	// Posts are the board, tasks and the runtime's notices included, in order.
	Posts []teamtools.Post `json:"posts,omitempty"`
	// Proposals are the outputs that were put to the gate, or accepted without one.
	Proposals []TeamProposal `json:"proposals,omitempty"`
	// End is how the team ended, and nil while it waits for a decision on a call.
	End *team.End `json:"end,omitempty"`

	seen map[string]bool // the IDs of commands
}

// TeamMemberRecord is one member of a team.
type TeamMemberRecord struct {
	ID   string `json:"id"`
	Role string `json:"role"` // the prompt it ran
	// AddedBy is the member that added it, and empty for those the team started with.
	AddedBy string `json:"added_by,omitempty"`
	// Ended is MemberRetired or MemberLost for one that left before the team ended, and
	// Reason why it was lost.
	Ended  team.MemberStatus `json:"ended,omitempty"`
	Reason string            `json:"reason,omitempty"`
}

// TeamProposal is an output that a member proposed.
type TeamProposal struct {
	Member string          `json:"member"`
	Output json.RawMessage `json:"output"`
	// Gate is what the gate said of it, GateHeld while its call waits for a decision, and
	// empty without a gate.
	Gate       team.GateOutcome `json:"gate,omitempty"`
	GateOutput json.RawMessage  `json:"gate_output,omitempty"`
	Reason     string           `json:"reason,omitempty"`
}

// member returns the record of a member, which it makes if there is none.
func (t *TeamRecord) member(id, role string) *TeamMemberRecord {
	i := slices.IndexFunc(t.Members, func(m TeamMemberRecord) bool { return m.ID == id })
	if i < 0 {
		i = len(t.Members)
		t.Members = append(t.Members, TeamMemberRecord{ID: id, Role: role})
	}
	return &t.Members[i]
}

// note keeps what a command that was done changes in the record.
func (t *TeamRecord) note(cmd *team.Command, res *team.Result) {
	if res.Refused != "" || t.seen[cmd.ID] {
		return
	}
	if t.seen == nil {
		t.seen = map[string]bool{}
	}
	t.seen[cmd.ID] = true // a board may tell of a command more than once
	switch cmd.Kind {     //nolint:exhaustive // the others are on the board, or change nothing here
	case team.DoAdd:
		for _, id := range res.Members {
			t.member(id, cmd.Role).AddedBy = cmd.Member
		}
	case team.DoRetire:
		t.member(cmd.Target, "").Ended = team.MemberRetired
	case team.DoGone:
		if cmd.Lost {
			m := t.member(cmd.Member, "")
			m.Ended, m.Reason = team.MemberLost, cmd.Reason
		}
	case team.DoFinish:
		t.Proposals = append(t.Proposals, TeamProposal{Member: cmd.Member, Output: cmd.Output})
	case team.DoDecide:
		if n := len(t.Proposals); n > 0 && cmd.Target == "" && cmd.Decision.Denied {
			t.Proposals[n-1].Gate, t.Proposals[n-1].Reason = team.GateDenied, cmd.Decision.Reason
		}
	case team.DoGate:
		if n := len(t.Proposals); n > 0 {
			p := &t.Proposals[n-1]
			p.Gate, p.Reason = cmd.Gate, cmd.Reason
			p.GateOutput = cmd.Output
		}
	}
}

// readRecord completes the record of the team with its board, as it ends as end.
func (r *teamRun) readRecord(ctx context.Context, end *team.End) {
	members, _ := r.board.Members(context.WithoutCancel(ctx), r.id) // those another process knew of
	posts, err := r.board.Read(context.WithoutCancel(ctx), r.id, team.Reader{Host: true}, &team.Query{})
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil { // a record without its posts is still one
		r.record.Posts = teamtools.Posts(posts)
	}
	for i := range members {
		m := r.record.member(members[i].ID, members[i].Role)
		if s := members[i].Status; m.Ended == "" && (s == team.MemberRetired || s == team.MemberLost) {
			m.Ended = s
		}
	}
	r.record.End = end
}

// keepRecord hands the record to the recorder, however runTeam came out.
func (r *teamRun) keepRecord(ctx context.Context) {
	if r.record.End == nil {
		end, _ := r.board.Ended(context.WithoutCancel(ctx), r.id) // nil when it cannot say, or waits
		r.readRecord(ctx, end)
	}
	step := r.attempt.Step.ID
	r.runs.mu.Lock()
	if r.runs.Teams == nil {
		r.runs.Teams = map[string]TeamRecord{}
	}
	r.runs.Teams[step] = r.record
	r.runs.mu.Unlock()
	r.deps.recorder.recordTeam(step, &r.record)
}
