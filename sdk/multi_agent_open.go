package sdk

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/pack"
)

// OpenMultiAgent loads a multi-agent pack and creates conversations for all
// members and the entry agent. Agent-to-agent tool calls from the entry
// conversation are routed in-process via LocalAgentExecutor.
//
// The pack must have an agents section with entry and members defined.
// Options are applied to all conversations (entry and members). Remote-agent
// tools (WithA2ATools, WithA2AAgent) keep calling their remote agents from the
// entry conversation; only its member tools route in process.
func OpenMultiAgent(packPath string, opts ...Option) (*MultiAgentSession, error) {
	p, err := loadMultiAgentPack(packPath, opts)
	if err != nil {
		return nil, err
	}

	cfg, err := peekOptions(opts)
	if err != nil {
		return nil, err
	}
	name := p.Agents.Entry
	agents, err := openPackAgents(packPath, p, cfg, opts, name)
	if err != nil {
		return nil, err
	}
	executor := agents.executor
	entry, err := openAgent(packPath, name, p.Agents.Members[name],
		append(slices.Clone(opts), withLocalAgentExecutor(executor)))
	if err != nil {
		_ = agents.end()
		return nil, fmt.Errorf("failed to open entry agent %q: %w", name, err)
	}
	session := &MultiAgentSession{
		entry: entry, members: maps.Clone(executor.members), calls: executor.calls, agents: executor,
	}
	// A member can ask it too.
	executor.members[name], executor.entry = entry, name
	return session, nil
}

// Send sends a message through the entry agent.
func (s *MultiAgentSession) Send(
	ctx context.Context,
	message any,
	opts ...SendOption,
) (*Response, error) {
	return s.entry.Send(ctx, message, opts...)
}

// loadMultiAgentPack resolves, loads, and validates a multi-agent pack. It
// reads the options with peekOptions: each agent's open applies them.
func loadMultiAgentPack(packPath string, opts []Option) (*pack.Pack, error) {
	cfg, err := peekOptions(opts)
	if err != nil {
		return nil, err
	}
	p, err := loadAgentsPack(packPath, cfg)
	if err != nil {
		return nil, err
	}
	if p.Agents.Entry == "" {
		return nil, fmt.Errorf("pack agents section has no entry defined")
	}
	return p, nil
}

// loadAgentsPack loads a pack that has agents.
func loadAgentsPack(packPath string, cfg *config) (*pack.Pack, error) {
	absPath, err := resolvePackPath(packPath)
	if err != nil {
		return nil, packLoadError(packPath, fmt.Errorf("failed to resolve pack path: %w", err))
	}
	p, err := pack.Load(absPath, cfg.packLoadOptions())
	if err != nil {
		return nil, packLoadError(absPath, err)
	}
	if p.Agents == nil || len(p.Agents.Members) == 0 {
		return nil, fmt.Errorf("pack has no agents section")
	}
	return p, nil
}

// openAgent opens a single agent. A state-backed agent (RFC 0011) is the pack
// workflow entered at the agent's state; otherwise it is a single-prompt
// conversation on the member-key prompt (RFC 0007).
func openAgent(packPath, name string, def *pack.AgentDef, opts []Option) (Agent, error) {
	if def != nil && def.State != "" {
		return openWorkflowAtState(packPath, def.State, opts...)
	}
	return Open(packPath, name, opts...)
}
