package skills

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// DeactivateMode is what skill__deactivate does: RuntimeConfig's
// spec.skills.deactivate. See [Executor.DeactivateIn].
type DeactivateMode string

const (
	// DeactivateRevoke is the default: it takes the skill out of the active set:
	// its tools stop being callable. The tools array and the history stay as
	// they are until the next state change, so the prompt cache is kept.
	DeactivateRevoke DeactivateMode = "revoke"
	// DeactivateNoop succeeds and changes nothing, as Claude Code does.
	DeactivateNoop DeactivateMode = "noop"
	// DeactivateRevokeAndForget revokes the skill and strips its
	// instructions from what the model is sent: from the history, and a
	// preloaded skill's from the system prompt. The prompt cache is lost
	// from that point.
	DeactivateRevokeAndForget DeactivateMode = "revoke_and_forget"
)

// ParseDeactivateMode returns the mode s names. Empty is DeactivateRevoke.
func ParseDeactivateMode(s string) (DeactivateMode, error) {
	switch m := DeactivateMode(s); m {
	case "":
		return DeactivateRevoke, nil
	case DeactivateRevoke, DeactivateNoop, DeactivateRevokeAndForget:
		return m, nil
	}
	return "", fmt.Errorf(`skills.deactivate: unknown mode %q (want "revoke", "noop" or "revoke_and_forget")`, s)
}

// DeactivateMode returns what the executor's skill__deactivate does.
func (e *Executor) DeactivateMode() DeactivateMode { return e.deactivate }

// EnterState puts set in a new workflow state whose skills filter is filter
// ("" admits every skill): the state change [ActiveSet.SetFilter] makes,
// whose returned names it returns, and then every preloaded skill the filter
// admits is activated, so a preloaded skill is active from the start of every
// state that allows it, even one deactivated in an earlier state. A preloaded
// skill that cannot be activated, such as over the max-active limit, is
// logged and left out.
//
// A session calls it with "" when it starts outside a workflow.
func (e *Executor) EnterState(set *ActiveSet, filter string) (dropped []string) {
	if set == nil {
		set = e.own
	}
	set.mu.Lock()
	defer set.mu.Unlock()
	// One lock across the filter change and the preloads, so no activation
	// lands between them.
	dropped = set.setFilterLocked(filter)
	for _, name := range e.preloaded() {
		if _, ok := set.active[name]; ok {
			continue
		}
		skill, err := e.registry.Load(name)
		if err != nil {
			logger.Warn("skills: preload failed", "skill", name, "error", err)
			continue
		}
		relPath := e.relPath(skill)
		if !matchesFilter(relPath, set.filter) {
			continue
		}
		if err := e.checkMaxActive(set, name); err != nil {
			logger.Warn("skills: preload failed", "skill", name, "error", err)
			continue
		}
		set.add(name, skill, relPath)
	}
	return dropped
}

// preloaded returns the names of the skills marked preload, sorted, so which
// skills lose a max-active race is the same on every process start.
func (e *Executor) preloaded() []string {
	e.preloadOnce.Do(func() {
		for _, sk := range e.registry.PreloadedSkills() {
			e.preload = append(e.preload, sk.Name)
		}
	})
	return e.preload
}

// PreloadedInstructions renders the instructions of the preloaded skills in
// set, for the state's system prompt; empty when there are none. A preloaded
// skill is there from the start of each state that allows it
// ([Executor.EnterState]). Deactivating it leaves them in place until the
// state changes, so the system prompt does not change within a state, except
// under DeactivateRevokeAndForget, which removes them.
//
// It only reads set: it never activates a skill.
func (e *Executor) PreloadedInstructions(set *ActiveSet) string {
	if set == nil {
		return ""
	}
	names := e.preloaded()
	set.mu.RLock()
	defer set.mu.RUnlock()
	var sections []string
	for _, name := range names {
		instructions, ok := set.promptInstructions(name)
		if !ok || instructions == "" {
			continue
		}
		sections = append(sections, "## Skill: "+name+"\n\n"+instructions)
	}
	return strings.Join(sections, "\n\n")
}

// WithoutForgottenInstructions returns msgs with the instructions of each
// skill activation that a later, successful deactivation of the same skill
// revoked replaced by a note saying so: what DeactivateRevokeAndForget sends
// the model in place of the history. An activation after a skill's last
// deactivation keeps its instructions. msgs is not modified; the result
// shares every message it leaves as it is.
func WithoutForgottenInstructions(msgs []types.Message) []types.Message {
	calls := skillCallNames(msgs)
	forgotten := map[string]bool{}
	var out []types.Message
	for i := len(msgs) - 1; i >= 0; i-- {
		res := msgs[i].ToolResult
		if res == nil || res.Error != "" {
			continue
		}
		skill, ok := calls[res.ID]
		if !ok {
			continue
		}
		switch res.Name {
		case SkillDeactivateTool:
			forgotten[skill] = true
		case SkillActivateTool:
			if !forgotten[skill] {
				continue
			}
			if out == nil {
				out = append([]types.Message(nil), msgs...)
			}
			text := fmt.Sprintf("Skill %q was deactivated; its instructions were removed.", skill)
			stripped := types.NewTextToolResult(res.ID, res.Name, text)
			stripped.LatencyMs = res.LatencyMs
			out[i].ToolResult = &stripped
			// Content carries the result's text too, for what reads it
			// (replay, token counts), so it is replaced with it.
			out[i].Content = text
		}
	}
	if out == nil {
		return msgs
	}
	return out
}

// skillCallNames returns, by tool call ID, the skill named by each
// skill__activate and skill__deactivate call in msgs.
func skillCallNames(msgs []types.Message) map[string]string {
	out := map[string]string{}
	for i := range msgs {
		for _, call := range msgs[i].ToolCalls {
			if call.Name != SkillActivateTool && call.Name != SkillDeactivateTool {
				continue
			}
			var args struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(call.Args, &args) == nil && args.Name != "" {
				out[call.ID] = args.Name
			}
		}
	}
	return out
}
