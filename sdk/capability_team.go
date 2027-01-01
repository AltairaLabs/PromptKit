package sdk

import (
	"context"
	"errors"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamtools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/pack"
	intpipeline "github.com/AltairaLabs/PromptKit/sdk/v2/internal/pipeline"
)

// TeamCapability is what the team steps of a pack's compositions run on (RFC 0022): the board
// that a team's members share, and the tools they use on it. It is there for every pack that
// has such a step. [WithTeam] replaces it.
type TeamCapability struct {
	cfg intpipeline.TeamConfig
}

// NewTeamCapability returns a TeamCapability on board. With nil, each team has a board in
// memory, for as long as it runs; one that waits for an approval is stored with the
// conversation.
func NewTeamCapability(board team.Board) *TeamCapability {
	return &TeamCapability{cfg: intpipeline.TeamConfig{Board: board}}
}

// Name returns the capability identifier.
func (*TeamCapability) Name() string { return teamtools.ExecutorMode }

// Init implements Capability.
func (*TeamCapability) Init(_ CapabilityContext) error { return nil }

// RegisterTools registers nothing: only the members of a team are offered its tools.
func (*TeamCapability) RegisterTools(_ *tools.Registry) { /* see above */ }

// Close implements Capability. The board is the host's to close.
func (*TeamCapability) Close() error { return nil }

func (c *TeamCapability) runtimeCapability() capability.Capability {
	return teamtools.NewCapability(teamtools.CapabilityConfig{Board: c.cfg.Board})
}

// TeamOption configures [WithTeam].
type TeamOption func(*TeamCapability)

// WithTeam has the teams of the pack's compositions work on board, which several
// conversations and processes may share. The host's own tools and rules for teams come with
// opts. A nil board gives each team one in memory.
//
// How many members a team can have, and how many run at once, are limits
// ([WithLimits]: limits.Limits.TeamMembers and TeamConcurrency).
//
// The members' own tools, team__post and the others, can be changed as any tool can, with
// [WithToolDescriptorOverride]. Arguments added that way reach the board
// (team.Command.Extras).
func WithTeam(board team.Board, opts ...TeamOption) Option {
	return func(c *config) error {
		t := NewTeamCapability(board)
		for _, opt := range opts {
			opt(t)
		}
		if board == nil && t.cfg.Conversations != nil {
			return errors.New("WithTeamConversations: WithTeam needs a board that outlasts the run")
		}
		if t.cfg.Host != nil && t.cfg.Conversations == nil {
			return errors.New("WithTeamHost: WithTeam needs WithTeamConversations too")
		}
		if t.cfg.Ledger != nil && t.cfg.Host == nil {
			return errors.New("WithTeamLedger: WithTeam needs WithTeamHost too")
		}
		c.capabilities = append(c.capabilities, t)
		return nil
	}
}

// WithTeamPrompt sets what the system prompt of each member ends with, after its role's own:
// how teams work here. Without it, that is [stage.DefaultTeamPrompt]. An empty text adds
// nothing.
func WithTeamPrompt(prompt func(m *capability.TeamMember) string) TeamOption {
	return func(t *TeamCapability) { t.cfg.Prompt = prompt }
}

// WithTeamTools offers tools of the host to every member of a team, whatever its prompt
// lists: tools that the host registered, or that another capability of its own has, such as
// one to raise a concern with a person. An executor finds who calls in
// tools.CallOrigin.Member. A pack with a tool of the same name is refused.
func WithTeamTools(names ...string) TeamOption {
	return func(t *TeamCapability) { t.cfg.Tools = append(t.cfg.Tools, names...) }
}

// WithTeamReplies has reply given what a member says as it pauses or ends its team, with the
// IDs of the messages it answers (stage.CompositionExecutorDeps.TeamReply). An error fails
// the step.
func WithTeamReplies(reply func(ctx context.Context, r *stage.TeamReply) error) TeamOption {
	return func(t *TeamCapability) { t.cfg.Reply = reply }
}

// WithTeamMessages has message look up what a person's message to a member says, for a host
// that gives its board only where it keeps the message
// (stage.CompositionExecutorDeps.TeamMessage).
func WithTeamMessages(
	message func(ctx context.Context, m *stage.TeamMessage) ([]types.ContentPart, error),
) TeamOption {
	return func(t *TeamCapability) { t.cfg.Message = message }
}

// WithTeamConversations has store keep the conversation of each member after each of its
// turns, with what it said until the host has it ([WithTeamReplies]). On a board that outlasts
// the process, a run sent again under its ID ([WithCompositionRunID]) then goes on with members
// that know what they did. First report those that ran as gone to the board (team.DoGone).
//
// It needs a board of the host's own. Once a team has run with it, keep it for as long as that
// team may wait: the conversation does not have what the store has.
//
// Without it their conversations are in this process, and stored with the conversation while
// the team waits for an approval.
func WithTeamConversations(store teamhost.Conversations) TeamOption {
	return func(t *TeamCapability) { t.cfg.Conversations = store }
}

// WithTeamHost has host run the members of the teams on instances of its own, each with
// [Conversation.RunTeamMember]. The team's step then holds no process: it is among
// [Response.PendingSteps], and [Conversation.Resume] goes on once the team has ended.
//
// It needs a board and [WithTeamConversations], and every instance opens the same composition
// of the same pack with those, or with others that share their storage.
//
// Calls that wait for a decision are on the board (team.Board.Held), where the host decides them
// (team.DoDecide). They are not among [Response.PendingTools]. The host gives the board messages
// for a member, too: [ForTeamMember] does not reach such a team.
//
// Without [WithTeamLedger], what the members cost is in the result of each RunTeamMember, and not
// in the run's.
func WithTeamHost(host teamhost.Host) TeamOption {
	return func(t *TeamCapability) { t.cfg.Host = host }
}

// WithTeamLedger has ledger keep what the teams of [WithTeamHost] cost, on every instance. The run
// then has the cost of its teams, and pipeline.ToolPolicy.MaxCostUSD bounds the run with the
// members of all its teams, wherever they run. Calls already under way elsewhere can take it
// further over, and steps beside a team count its cost once it has ended.
func WithTeamLedger(ledger teamhost.Ledger) TeamOption {
	return func(t *TeamCapability) { t.cfg.Ledger = ledger }
}

// RunTeamMember runs one start of a member of a team, for the host that [WithTeamHost] has:
// until the member waits, leaves, or ends the team (stage.CompositionStage.RunTeamMember). The
// conversation is one that [OpenComposition] opened for this, on any instance. It can run
// several members at once, and keeps nothing of them.
func (c *Conversation) RunTeamMember(ctx context.Context, job *teamhost.Job) (*stage.TeamMemberResult, error) {
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		return nil, ErrConversationClosed
	}
	if c.compositionStage == nil {
		return nil, errors.New("RunTeamMember: the conversation runs no composition (OpenComposition)")
	}
	return c.compositionStage.RunTeamMember(c.withConversationState(ctx), job)
}

// ForTeamMember has a message reach the member with an ID, "worker-2", of a team that waits
// for an approval (RFC 0022). The member answers, and the approval is still waited for.
// Without it the message is for the team's lead. When several teams wait, name the step too,
// as in "find_cause/worker-2" (PendingTool.Step and Member). It has no effect when no team waits: the
// message then starts a new run.
func ForTeamMember(id string) SendOption {
	return func(c *sendConfig) error {
		c.teamMember = id
		return nil
	}
}

// teamCapability returns the conversation's TeamCapability, or nil.
func (c *Conversation) teamCapability() *TeamCapability {
	for _, one := range c.capabilities {
		if t, ok := one.(*TeamCapability); ok {
			return t
		}
	}
	return nil
}

// teamConfig is what the conversation's teams run on.
func (c *Conversation) teamConfig() *intpipeline.TeamConfig {
	if t := c.teamCapability(); t != nil {
		return &t.cfg
	}
	return nil
}

// hasTeam reports whether any composition of a pack has a step that is a team.
func hasTeam(p *pack.Pack) bool {
	found := false
	for _, comp := range p.Compositions {
		composition.EachStep(comp, func(s *composition.Step) { found = found || s.Kind == composition.KindTeam })
	}
	return found
}
