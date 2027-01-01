package teamhost

import (
	"context"
	"errors"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
)

// Host runs the members of teams on instances of its own. The step that is the team holds no
// process while they work: it waits, as a step does that a steps.Executor runs elsewhere, and
// the run is resumed once the team has ended.
//
// An instance runs one start of a member with a Job. What it needs comes from the job, the
// board, the stored conversation and the pack, never from an instance that ran the member
// before. So any instance that has the pack will do.
//
// The id that the methods have is the team's on its board, Team.Request.Key.
//
// Wake, Stop and Ended are signals. One may be lost, repeated or come late: what is due is what
// team.Board.Due says, and a host looks there from time to time. An error of theirs is logged,
// and changes nothing. A host whose board signals by itself has nothing to do in them.
//
// Since no process holds the team, these are the host's:
//   - how many members of a team run at once. Due returns all that are due.
//   - a member whose instance is gone. The host tells the board (team.DoGone), and the member is
//     due again.
//   - the time a step has. The host resumes the run at Team.Request.Deadline, if there is one,
//     and the step ends the team then.
//   - decisions. The calls that wait for one are in team.Board.Held, and team.DoDecide decides.
//   - messages for a member. The host gives them to the board with team.DoMessage.
//   - a run that is given up. The host ends its team with team.DoEnd.
type Host interface {
	// Start is given a team that was created, and the members that are due. It keeps t, which
	// every Job of the team has. It is called again when the run is resumed before the team has
	// ended, with the same Key: the t it has stays as it is.
	//
	// With an error the run pauses, and Start is called when it is resumed.
	Start(ctx context.Context, t *Team, due []team.Due) error
	// Wake says that members are due.
	Wake(ctx context.Context, id string, due []team.Due) error
	// Stop says that these starts of members are to run no more: cancel their RunTeamMember.
	Stop(ctx context.Context, id string, members []team.Member) error
	// Ended says that the team has ended: the run can be resumed.
	Ended(ctx context.Context, id string) error
}

// Team is what an instance needs to know of a team beside its board. It can be stored as JSON.
type Team struct {
	// Request is the attempt at the step that is the team. Its Caller is not in the JSON: a
	// host that stores it sets Caller before it runs a Job.
	Request *steps.Request `json:"request"`
	// Pack is the digest of the pack. An instance with another pack refuses the Job
	// (ErrPackChanged).
	Pack string `json:"pack,omitempty"`
	// Variables are those that the prompts of the roles are filled with, beside the goal.
	Variables map[string]string `json:"variables,omitempty"`
}

// Job is one start of a member.
type Job struct {
	Team *Team `json:"team"`
	// Member is the member as team.Board.Due had it. A Job that has run already does nothing.
	Member team.Due `json:"member"`
}

// ErrPackChanged is returned for a Job of a team that another pack started. The member stays
// due: give the Job to an instance that has the pack. When none has it any more, end the team
// (team.DoEnd), or the member is due for ever.
var ErrPackChanged = errors.New("teamhost: the team was started with another pack")
