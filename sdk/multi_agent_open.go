package sdk

import (
	"context"
	"fmt"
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
	members, err := openMembers(packPath, p, cfg.conversationID, opts)
	if err != nil {
		return nil, err
	}

	localExec := NewLocalAgentExecutor(members)
	if cfg.sharedAgentConversations {
		localExec.ShareConversations()
	} else {
		localExec.calls.remember()
	}
	entry, err := openEntryAgent(packPath, p.Agents.Entry, p.Agents.Members[p.Agents.Entry], localExec, opts)
	if err != nil {
		closeAll(members)
		return nil, fmt.Errorf("failed to open entry agent %q: %w", p.Agents.Entry, err)
	}

	return &MultiAgentSession{entry: entry, members: members, calls: localExec.calls, agents: localExec}, nil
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
	absPath, err := resolvePackPath(packPath)
	if err != nil {
		return nil, packLoadError(packPath, fmt.Errorf("failed to resolve pack path: %w", err))
	}

	baseCfg, err := peekOptions(opts)
	if err != nil {
		return nil, err
	}

	p, err := pack.Load(absPath, baseCfg.packLoadOptions())
	if err != nil {
		return nil, packLoadError(absPath, err)
	}

	if p.Agents == nil || len(p.Agents.Members) == 0 {
		return nil, fmt.Errorf("pack has no agents section")
	}
	if p.Agents.Entry == "" {
		return nil, fmt.Errorf("pack agents section has no entry defined")
	}

	return p, nil
}

// openMembers opens agents for all non-entry members. Under the ID of the session's
// conversation, if it was given one, each has its own: "<id>/<name>-0". Those of calls are
// numbered from 1 (agentCalls).
func openMembers(
	packPath string,
	p *pack.Pack,
	id string,
	opts []Option,
) (map[string]Agent, error) {
	members := make(map[string]Agent)
	for name, def := range p.Agents.Members {
		if name == p.Agents.Entry {
			continue
		}
		own := opts
		if id != "" {
			own = append(slices.Clone(opts), WithConversationID(id+"/"+name+"-0"))
		}
		agent, err := openAgent(packPath, name, def, own)
		if err != nil {
			closeAll(members)
			return nil, fmt.Errorf("failed to open member agent %q: %w", name, err)
		}
		members[name] = agent
	}
	return members, nil
}

// openEntryAgent opens the entry agent with a local agent executor that routes
// agent-to-agent tool calls to the members.
func openEntryAgent(
	packPath, entryName string,
	def *pack.AgentDef,
	localExec *LocalAgentExecutor,
	opts []Option,
) (Agent, error) {
	entryOpts := make([]Option, len(opts))
	copy(entryOpts, opts)
	entryOpts = append(entryOpts, withLocalAgentExecutor(localExec))
	return openAgent(packPath, entryName, def, entryOpts)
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

// closeAll closes all agents in the map, ignoring errors.
func closeAll(agents map[string]Agent) {
	for _, c := range agents {
		_ = c.Close()
	}
}
