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
// They tell what came of the commands of members that RunTeamMember runs, and Stop also of a
// step that timed out. After a command of its own (team.DoDecide, team.DoMessage, team.DoGone,
// team.DoEnd) the host acts on the Wake, Stop and End of its team.Result itself.
//
// Since no process holds the team, these are the host's:
//   - how many members of a team run at once. Due returns all that are due.
//   - an instance that shuts down. Close the HandBack of its jobs, and cancel what
//     still runs when it has to go.
//   - a member whose instance is gone. The host tells the board (team.DoGone), and the member is
//     due again. The command has the number of the start that is gone: Job.Member.Number+1, or
//     the one in team.Board.Members. With an earlier one it does nothing.
//   - the time a step has. The host resumes the run at Team.Request.Deadline, if there is one,
//     and the step ends the team then. A team that ended after the Deadline, and before the run
//     was resumed, counts as ended in time.
//   - decisions. The calls that wait for one are in team.Board.Held, and team.DoDecide decides.
//     A decision that comes before the board has the call is refused, and stays refused under
//     that command ID: try again with another.
//   - messages for a member. The host gives them to the board with team.DoMessage.
//     One that nobody answers any more can be reported twice: in team.Result.Unanswered, and as
//     a reply without text when the run is resumed.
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
	// Ended says that the team has ended: the run can be resumed. It comes once the member that
	// ended it has handed over what it said.
	Ended(ctx context.Context, id string) error
}

// Team is what an instance needs to know of a team beside its board. It can be stored as JSON.
type Team struct {
	// Request is the attempt at the step that is the team. Its Caller is not in the JSON: a
	// host that stores it sets Caller before it runs a Job.
	Request *steps.Request `json:"request"`
	// Composition names the composition of the pack that the step is in: an instance runs a Job
	// with that one, and refuses it with another (ErrOtherComposition).
	Composition string `json:"composition,omitempty"`
	// Pack is the digest of the pack. An instance with another pack refuses the Job
	// (ErrPackChanged).
	Pack string `json:"pack,omitempty"`
	// Variables are those that the prompts of the roles are filled with, beside the goal.
	Variables map[string]string `json:"variables,omitempty"`
	// SpentUSD is what the run had cost when the team was started, without its teams. It counts
	// toward ToolPolicy.MaxCostUSD with what the Ledger has for the run.
	SpentUSD float64 `json:"spent_usd,omitempty"`
	// TurnIndex is the turn of the conversation that the step runs in.
	TurnIndex int `json:"turn_index,omitempty"`
}

// Job is one start of a member.
type Job struct {
	Team *Team `json:"team"`
	// Member is the member as team.Board.Due had it. A Job that has run already, or runs, does
	// nothing. That is no proof that its start came to an end: when its instance died, report
	// that first (team.DoGone), and run the member with what is due then.
	Member team.Due `json:"member"`
	// HandBack, when set, is closed when the instance is to give the member up: as it shuts down,
	// or to pause a team, whose members then wait for as long as the host gives out no jobs of
	// theirs. The member finishes
	// the tool calls of the round it is in, is stored, and is due again with nothing lost: any
	// instance goes on with it. One that has just been given news, or whose gate runs, first takes
	// one more round. A member that has not started stays due (ErrHandedBack).
	//
	// The ctx of RunTeamMember still cuts the member off.
	HandBack <-chan struct{} `json:"-"`
}

// ErrHandedBack is returned for a Job whose HandBack was closed before it began. The member
// stays due, and nothing tells the host again: keep the Job.
var ErrHandedBack = errors.New("teamhost: the instance takes no more members")

// ErrOtherComposition is returned for a Job of a team of another composition than the one that
// the instance has opened. The member stays due: open Team.Composition for it.
var ErrOtherComposition = errors.New("teamhost: the team is one of another composition")

// ErrPackChanged is returned for a Job of a team that another pack started. The member stays
// due: give the Job to an instance that has the pack. When none has it any more, end the team
// (team.DoEnd), or the member is due for ever.
var ErrPackChanged = errors.New("teamhost: the team was started with another pack")
