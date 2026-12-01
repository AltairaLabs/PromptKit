// Package agenttools holds the A2A tool rules both the SDK and Arena apply:
// which names in a prompt's tools list refer to a pack agent member (RFC 0007,
// #1952), and the a2a capability that decides which A2A tools a session is
// offered.
//
// It is a subpackage of runtime/a2a because runtime/prompt/agentcard imports
// runtime/a2a; keeping these rules here lets the SDK's agent resolver call
// them without a cycle.
package agenttools

import (
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// Namespace is the tool namespace of every A2A tool.
const Namespace = "a2a"

// ToolMode is the Mode of a tool dispatched over A2A, and the Name its
// executor registers under.
const ToolMode = "a2a"

// ResolveMember returns the agent member a tool name refers to. It is the one
// rule for what names a member: the bare member key ("summarizer"), or that
// key qualified with the a2a namespace ("a2a__summarizer"). isMember reports
// whether a key is a member. ok is false for any other name.
func ResolveMember(toolName string, isMember func(string) bool) (member string, ok bool) {
	if toolName != "" && isMember(toolName) {
		return toolName, true
	}
	if ns, local := tools.ParseToolName(toolName); ns == Namespace && local != "" && isMember(local) {
		return local, true
	}
	return "", false
}

// IsUnknownMemberReference reports whether a tool name claims to be an agent
// member reference (the a2a namespace over a single segment) but matches no
// member: a typo, or a renamed member. A bridge tool, a2a__{agent}__{skill},
// is not a member reference and is never reported.
func IsUnknownMemberReference(toolName string, isMember func(string) bool) bool {
	ns, local := tools.ParseToolName(toolName)
	if ns != Namespace || strings.Contains(local, tools.NamespaceSep) {
		return false
	}
	return !isMember(local)
}
