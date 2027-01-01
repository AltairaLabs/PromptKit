package sdk

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/pack"
)

// WithLocalAgents runs the agents of the pack in this process: [Open], [Resume],
// [OpenComposition], [OpenWorkflow], [ResumeWorkflow] and [PackTemplate.Open] open each member of
// its agents section, and a prompt that lists one in its tools asks it there. That is so in the
// steps of compositions, for the members of a team and for the agents themselves, which can ask
// one another as deep as [WithLimits] has it (limits.Limits.AgentDepth, and AgentConcurrency for
// how many run at once).
//
// Each call has a conversation of its own, as [OpenMultiAgent] says, and its cost is the
// caller's. The other options are the agents' too, but not [WithResponseFormat] or
// [WithJSONMode]. With [WithA2AToolExecutor], the calls that agents make go to that executor.
//
// [Conversation.Agents] returns the agents, to register their tool handlers on. They close or
// complete with the conversation, once its forks have closed. A realtime conversation cannot have
// them.
func WithLocalAgents() Option {
	return func(c *config) error {
		c.localAgents = true
		return nil
	}
}

// errNoRealtimeAgents refuses WithLocalAgents for a realtime conversation.
var errNoRealtimeAgents = errors.New("WithLocalAgents: a realtime conversation has no agents in this process")

// refuseLocalAgents returns errNoRealtimeAgents when opts have WithLocalAgents.
func refuseLocalAgents(opts []Option) error {
	if cfg, err := peekOptions(opts); err == nil && cfg.localAgents {
		cfg.closeBuilt() // a store the conversation was to take over (pinOwnedStateStore)
		return errNoRealtimeAgents
	}
	return nil // the open reports what the options refuse
}

// packAgents are the agents of a pack that run in this process. What opened them, each
// conversation that can ask them and its forks use them, and the last to let go closes them.
type packAgents struct {
	executor *LocalAgentExecutor

	mu       sync.Mutex
	uses     int
	complete bool // they are to be completed, not only closed
	ended    bool
}

// acquire notes one more use. Nil has no agents.
func (a *packAgents) acquire() *packAgents {
	if a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.uses++
	}
	return a
}

// completes has the agents complete when they end.
func (a *packAgents) completes() {
	if a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.complete = true
	}
}

// release notes one fewer use, and ends the agents after the last. That may run evals, so the
// caller holds no lock that others wait for.
func (a *packAgents) release() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	a.uses--
	last := a.uses == 0
	a.mu.Unlock()
	if last {
		return a.end()
	}
	return nil
}

// opened lets go of what withPackAgents returned, once what they are for is open. When err says
// that it is not, nobody uses them, and they end.
func (a *packAgents) opened(err error) {
	if err != nil {
		_ = a.end()
		return
	}
	_ = a.release()
}

// end closes or completes the agents, whoever uses them, once.
func (a *packAgents) end() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	ended, complete := a.ended, a.complete
	a.ended = true
	a.mu.Unlock()
	if ended {
		return nil
	}
	a.executor.waiting.close()
	endAgent, errs := Agent.Close, []error(nil)
	if complete {
		endAgent = completeAgent
		if a.executor.calls != nil {
			errs = append(errs, a.executor.calls.complete())
		}
	}
	for _, name := range slices.Sorted(maps.Keys(a.executor.members)) {
		errs = append(errs, endAgent(a.executor.members[name]))
	}
	return errors.Join(errs...)
}

// withPackAgents opens the agents of the pack for WithLocalAgents, and returns opts with what
// runs them. The caller has one use of them. It returns no agents when opts do not have it, or
// have them open already.
func withPackAgents(packPath string, opts []Option) ([]Option, *packAgents, error) {
	cfg, err := peekOptions(opts)
	if err != nil || !cfg.localAgents || cfg.localAgentExecutor != nil {
		return opts, nil, err
	}
	p, err := loadAgentsPack(packPath, cfg)
	if err != nil {
		cfg.closeBuilt()
		return nil, nil, err
	}
	agents, err := openPackAgents(packPath, p, cfg, append(slices.Clone(opts), func(c *config) error {
		c.responseFormat = nil // the conversation's, not theirs
		return nil
	}), "")
	if err != nil {
		cfg.closeBuilt() // a store it was to take over (pinOwnedStateStore)
		return nil, nil, err
	}
	return append(slices.Clone(opts), func(c *config) error {
		c.localAgentExecutor, c.ownAgents = agents.executor, agents
		return nil
	}), agents.acquire(), nil
}

// openPackAgents opens the members of a pack's agents section but for one. They can ask one
// another, unless the host has an executor for such calls (WithA2AToolExecutor).
func openPackAgents(packPath string, p *pack.Pack, cfg *config, opts []Option, but string) (*packAgents, error) {
	agents := &packAgents{executor: NewLocalAgentExecutor(map[string]Agent{})}
	executor := agents.executor
	executor.limit(Limits{})
	if cfg.limits != nil {
		executor.limit(*cfg.limits)
	}
	if cfg.sharedAgentConversations {
		executor.ShareConversations()
	} else {
		executor.calls.remember()
	}
	opts = append(slices.Clone(opts), func(c *config) error {
		c.localAgents, c.ownAgents = false, nil
		c.activeComposition, c.compositionName = nil, "" // the conversation's, not theirs
		if c.stateStorePinned {
			c.stateStoreCloser = nil // the conversation closes it
		}
		if c.a2aToolExecutor == nil {
			c.localAgentExecutor = executor
		}
		return nil
	})
	for _, name := range slices.Sorted(maps.Keys(p.Agents.Members)) {
		if name == but {
			continue
		}
		own := opts
		if id := cfg.conversationID; id != "" {
			// Those of calls are numbered from 1 (agentCalls).
			own = append(slices.Clone(opts), WithConversationID(id+"/"+name+"-0"))
		}
		agent, err := openAgent(packPath, name, p.Agents.Members[name], own)
		if err != nil {
			_ = agents.end()
			return nil, fmt.Errorf("failed to open member agent %q: %w", name, err)
		}
		executor.members[name] = agent
	}
	return agents, nil
}

// Agents returns the pack's agents that run in this process for the conversation
// ([WithLocalAgents]), by name, or nil. Each is a [Conversation], or a [WorkflowConversation]
// for one that is a state of the workflow. Register tool handlers on them before the
// conversation's first turn: the conversation of each call has those.
func (c *Conversation) Agents() map[string]Agent {
	if executor := c.agentExecutor(); executor != nil {
		return maps.Clone(executor.members)
	}
	return nil
}

// nestedCalls knows which agents are in the middle of a turn for which, and has no more run at
// once than there are slots.
type nestedCalls struct {
	depth int             // 0 for no limit
	slots []chan struct{} // by depth: one that waits for another holds none that one needs

	mu     sync.Mutex
	chains map[string][]string // the agents that asked one another, by the last one's conversation
}

// chain is who asks: the agents above the conversation id, and it. It is empty for a
// conversation that is no agent's.
func (n *nestedCalls) chain(id string) []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.chains[id]
}

// queue waits until one more call of the agents in by can run, or ctx ends.
func (n *nestedCalls) queue(ctx context.Context, by []string) (leave func(), err error) {
	if len(by) >= len(n.slots) {
		return func() {}, nil // no limit, or too deep, which begin refuses
	}
	slot := n.slots[len(by)]
	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// enter notes that the agent name, whose conversation is id, runs for the agents in by, until
// leave is called.
func (n *nestedCalls) enter(by []string, name, id string) (leave func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.chains == nil {
		n.chains = map[string][]string{}
	}
	n.chains[id] = append(slices.Clone(by), name)
	return func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		delete(n.chains, id)
	}
}

// allows returns why the agents in by cannot ask another, or nil.
func (n *nestedCalls) allows(by []string) error {
	if n.depth > 0 && len(by) >= n.depth {
		return fmt.Errorf("agents can ask one another %d deep here, and no deeper", n.depth)
	}
	return nil
}
