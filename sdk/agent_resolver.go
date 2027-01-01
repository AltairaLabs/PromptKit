package sdk

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a/agenttools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt/agentcard"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// nsA2A is the namespace prefix for A2A agent tools.
const nsA2A = "a2a"

// toolModeA2A is the tool descriptor mode for tools dispatched over A2A.
const toolModeA2A = "a2a"

// JSON Schema keywords and field names used by the agent tool schemas.
const (
	jsonSchemaKeyType        = "type"
	jsonSchemaKeyProperties  = "properties"
	jsonSchemaKeyDescription = "description"
	jsonSchemaTypeObject     = "object"
	jsonSchemaTypeString     = "string"
	agentToolArgQuery        = "query"
	agentToolResultResponse  = "response"
	agentConversationID      = "conversation_id"
)

// EndpointResolver determines the A2A endpoint URL for a given agent member.
// Implementations can provide static URLs, service-discovery lookups, or
// test-friendly mock endpoints.
type EndpointResolver interface {
	// Resolve returns the base URL (e.g. "http://localhost:9000") for the
	// named agent member. An empty string means the agent has no reachable
	// endpoint and should be skipped.
	Resolve(agentName string) string
}

// StaticEndpointResolver returns the same base URL for every agent.
// This is useful when all agents are behind a single gateway or when
// developing locally against a single A2A server.
type StaticEndpointResolver struct {
	BaseURL string
}

// Resolve returns the static base URL for any agent name.
func (r *StaticEndpointResolver) Resolve(_ string) string {
	return r.BaseURL
}

// MapEndpointResolver maps each agent name to a specific endpoint URL.
// Unknown agents return an empty string and are silently skipped.
type MapEndpointResolver struct {
	Endpoints map[string]string
}

// Resolve returns the endpoint URL for the given agent name, or empty string
// if not found.
func (r *MapEndpointResolver) Resolve(agentName string) string {
	return r.Endpoints[agentName]
}

// AgentToolResolver resolves agent member references in tool lists
// to A2A-compatible tool descriptors.
type AgentToolResolver struct {
	cards    map[string]*a2a.AgentCard
	pack     *prompt.Pack
	resolver EndpointResolver
}

// NewAgentToolResolver creates a resolver from a compiled pack.
// Returns nil if the pack has no agents section.
func NewAgentToolResolver(pack *prompt.Pack) *AgentToolResolver {
	cards := agentcard.GenerateAgentCards(pack)
	if cards == nil {
		return nil
	}
	return &AgentToolResolver{cards: cards, pack: pack}
}

// SetEndpointResolver configures how agent URLs are resolved.
// When nil, descriptors are created without an AgentURL (suitable for
// testing or when endpoints are resolved later).
func (r *AgentToolResolver) SetEndpointResolver(er EndpointResolver) {
	if r == nil {
		return
	}
	r.resolver = er
}

// IsAgentTool checks if a tool name refers to an agent member.
// It accepts both bare member keys ("summarizer") and qualified names ("a2a__summarizer").
func (r *AgentToolResolver) IsAgentTool(toolName string) bool {
	if r == nil {
		return false
	}
	_, _, ok := r.lookupMember(toolName)
	return ok
}

// lookupMember resolves a tool name to an agent member under the runtime's
// one rule for what names a member, agenttools.ResolveMember: the bare member
// key, or that key qualified with the a2a namespace. It returns the member
// key, its card, and whether either spelling matched. IsAgentTool and
// ResolveAgentTools both go through it, so the accepted vocabulary cannot
// drift between them, or from Arena's, again (#1952).
func (r *AgentToolResolver) lookupMember(toolName string) (key string, card *a2a.AgentCard, ok bool) {
	key, ok = agenttools.ResolveMember(toolName, r.isMember)
	if !ok {
		return "", nil, false
	}
	return key, r.cards[key], true
}

// isMember reports whether key is an agent member.
func (r *AgentToolResolver) isMember(key string) bool {
	_, ok := r.cards[key]
	return ok
}

// isUnknownAgentReference reports whether a tool name claims to be a pack
// agent reference but matches no member (agenttools.IsUnknownMemberReference).
func (r *AgentToolResolver) isUnknownAgentReference(toolName string) bool {
	return agenttools.IsUnknownMemberReference(toolName, r.isMember)
}

// ResolveAgentTools returns tool descriptors for all agent members
// that appear in the given tool names list, under either accepted spelling
// (see IsAgentTool). A member listed under both spellings yields one set of
// descriptors. A name that carries the a2a namespace and matches no member is
// a misconfiguration (a typo, or a renamed member) and is logged at Warn;
// ordinary tool names pass through silently, as they are not agent references.
// A member is one descriptor however many skills its card lists; the skill ID
// is set only when the card has exactly one. Each descriptor has Mode "a2a", an input schema with a required "query"
// field, and (if an EndpointResolver is set) an AgentURL in A2AConfig.
func (r *AgentToolResolver) ResolveAgentTools(toolNames []string) []*tools.ToolDescriptor {
	if r == nil {
		return nil
	}
	var descriptors []*tools.ToolDescriptor
	seen := make(map[string]bool, len(toolNames))
	for _, toolName := range toolNames {
		name, card, ok := r.lookupMember(toolName)
		if !ok {
			if r.isUnknownAgentReference(toolName) {
				logger.Warn("agent tool skipped: no agent member matches the name",
					"name", toolName, "members", r.MemberNames())
			}
			continue
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		if len(card.Skills) == 0 {
			continue
		}
		agentURL := ""
		if r.resolver != nil {
			agentURL = r.resolver.Resolve(name)
		}
		descriptors = append(descriptors, &tools.ToolDescriptor{
			Name:         tools.QualifyToolName(nsA2A, name),
			Description:  memberToolDescription(card),
			InputSchema:  agentInputSchema(nil),
			OutputSchema: agentOutputSchema(nil),
			Mode:         toolModeA2A,
			A2AConfig: &tools.A2AConfig{
				AgentURL: agentURL,
				SkillID:  memberSkillID(card),
			},
			Agent: packspec.Clone(r.memberDef(name)),
		})
	}
	return descriptors
}

// MemberNames returns the names of all agent members known to this resolver.
func (r *AgentToolResolver) MemberNames() []string {
	if r == nil {
		return nil
	}
	names := make([]string, 0, len(r.cards))
	for name := range r.cards {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// agentInputSchema returns the JSON Schema for an agent tool's input.
// Agent tools accept a "query" string that is forwarded as the A2A message, and the
// string properties in more, described.
func agentInputSchema(more map[string]string) json.RawMessage {
	schema := map[string]any{
		jsonSchemaKeyType: jsonSchemaTypeObject,
		jsonSchemaKeyProperties: map[string]any{
			agentToolArgQuery: map[string]any{
				jsonSchemaKeyType:        jsonSchemaTypeString,
				jsonSchemaKeyDescription: "The message to send to the agent",
			},
		},
		"required": []string{agentToolArgQuery},
	}
	addStrings(schema, more)
	data, _ := json.Marshal(schema)
	return data
}

// addStrings adds string properties, described, to an object's schema.
func addStrings(schema map[string]any, more map[string]string) {
	properties, _ := schema[jsonSchemaKeyProperties].(map[string]any)
	for name, description := range more {
		properties[name] = map[string]any{
			jsonSchemaKeyType: jsonSchemaTypeString, jsonSchemaKeyDescription: description,
		}
	}
}

// inThisProcess returns the tools of agents whose calls this process runs: a call can go on
// with the conversation of an earlier one.
func inThisProcess(descriptors []*tools.ToolDescriptor) []*tools.ToolDescriptor {
	out := make([]*tools.ToolDescriptor, len(descriptors))
	for i, d := range descriptors {
		own := *d
		own.InputSchema = agentInputSchema(map[string]string{
			agentConversationID: "Goes on with an earlier conversation with the agent: the " +
				agentConversationID + " of its result. Without it the agent knows nothing of earlier calls.",
		})
		own.OutputSchema = agentOutputSchema(map[string]string{
			agentConversationID: "Names the conversation, to go on with it",
		})
		out[i] = &own
	}
	return out
}

// agentOutputSchema returns the JSON Schema for an agent tool's output, with the string
// properties in more, described.
func agentOutputSchema(more map[string]string) json.RawMessage {
	schema := map[string]any{
		jsonSchemaKeyType: jsonSchemaTypeObject,
		jsonSchemaKeyProperties: map[string]any{
			agentToolResultResponse: map[string]any{
				jsonSchemaKeyType:        jsonSchemaTypeString,
				jsonSchemaKeyDescription: "The agent's response text",
			},
		},
	}
	addStrings(schema, more)
	data, _ := json.Marshal(schema)
	return data
}

// memberDef returns the pack's definition of an agent member, or nil.
func (r *AgentToolResolver) memberDef(name string) *packspec.AgentDef {
	if r.pack == nil || r.pack.Agents == nil {
		return nil
	}
	return r.pack.Agents.Members[name]
}

// memberSkillID is the skill a member's calls name: the card's only skill. A
// card with several leaves it empty and the remote agent routes, so the member
// stays one tool whatever its card lists (#2961).
func memberSkillID(card *a2a.AgentCard) string {
	if len(card.Skills) == 1 {
		return card.Skills[0].ID
	}
	return ""
}

// memberToolDescription is the one skill's description, or, for a card with
// several skills, a line for each so the model sees everything the member does.
func memberToolDescription(card *a2a.AgentCard) string {
	if len(card.Skills) == 1 {
		return card.Skills[0].Description
	}
	var b strings.Builder
	if card.Description != "" {
		b.WriteString(card.Description)
		b.WriteString("\n")
	}
	b.WriteString("Skills:")
	for i := range card.Skills {
		sk := &card.Skills[i]
		label := sk.Name
		if label == "" {
			label = sk.ID
		}
		b.WriteString("\n- " + label)
		if sk.Description != "" {
			b.WriteString(": " + sk.Description)
		}
	}
	return b.String()
}
