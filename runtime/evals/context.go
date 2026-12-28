package evals

import (
	"encoding/json"
	"slices"
	"sort"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const (
	roleAssistant = "assistant"
	roleUser      = "user"
)

// BuildEvalContext constructs an EvalContext from a message history snapshot.
// It extracts the last assistant message as CurrentOutput, builds ToolCallRecords
// from assistant tool calls matched with their tool-role results, and pulls
// workflow metadata from message Meta fields.
//
// This is the canonical way to build an EvalContext outside of a live
// conversation. The SDK's Evaluate uses it, as does PromptArena.
func BuildEvalContext(
	messages []types.Message,
	turnIndex int,
	sessionID string,
	promptID string,
	metadata map[string]any,
) *EvalContext {
	// GetContent, not .Content: a multimodal assistant message carries its text
	// in Parts with Content empty, so reading the field directly yields "" and
	// every content-matching eval silently sees nothing to match.
	var currentOutput string
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == roleAssistant {
			currentOutput = messages[i].GetContent()
			break
		}
	}

	return &EvalContext{
		Messages:      messages,
		TurnIndex:     turnIndex,
		CurrentOutput: currentOutput,
		ToolCalls:     ExtractToolCalls(messages),
		ToolsOffered:  ExtractToolsOffered(currentTurnMessages(messages)),
		SessionID:     sessionID,
		PromptID:      promptID,
		Extras:        workflowExtras(messages, metadata),
		Metadata:      metadata,
		PriorResults:  validationsToPriorResults(messages),
	}
}

// BuildGuardrailEvalContext constructs an EvalContext for a guardrail, which
// judges one specific message rather than scanning a transcript.
//
// It differs from BuildEvalContext in two ways. CurrentOutput is the
// caller-supplied currentOutput rather than the last assistant message, because
// an input guardrail judges the user's message, and ContentScope is set to
// ContentScopeCurrent. ToolCalls, ToolsOffered, Extras, Metadata and PriorResults
// are derived from the message history exactly as BuildEvalContext derives them,
// so a handler sees the same data either way.
//
// TurnIndex, SessionID, PromptID and Variables are left unset because they
// cannot be derived from the message history. Handlers that depend on them are
// unsuitable as guardrails.
func BuildGuardrailEvalContext(
	messages []types.Message, currentOutput string, metadata map[string]any,
) *EvalContext {
	return &EvalContext{
		Messages:      messages,
		CurrentOutput: currentOutput,
		ContentScope:  ContentScopeCurrent,
		ToolCalls:     ExtractToolCalls(messages),
		ToolsOffered:  ExtractToolsOffered(currentTurnMessages(messages)),
		Extras:        workflowExtras(messages, metadata),
		Metadata:      metadata,
		PriorResults:  validationsToPriorResults(messages),
	}
}

// SeedBudgetMetadata fills in the spend, token and latency values the budget
// eval handlers read, deriving them from data the caller already holds.
//
// It returns a copy of metadata with total_cost, input_tokens, output_tokens and
// cached_tokens summed from the CostInfo of every message, and latency_ms (as a
// float64) when latencyMs is non-nil. The cost_budget handler reads the cost and
// token keys and latency_budget reads latency_ms. Pass latencyMs as nil where no
// call has completed yet, such as for an input-direction guardrail.
//
// Values already present in metadata win over the derived ones. The input map is
// never mutated.
func SeedBudgetMetadata(
	metadata map[string]any, messages []types.Message, latencyMs *int64,
) map[string]any {
	var totalCost float64
	var inputTokens, outputTokens, cachedTokens int
	for i := range messages {
		cost := messages[i].CostInfo
		if cost == nil {
			continue
		}
		totalCost += cost.TotalCost
		inputTokens += cost.InputTokens
		outputTokens += cost.OutputTokens
		cachedTokens += cost.CachedTokens
	}

	seeded := map[string]any{
		"total_cost":    totalCost,
		"input_tokens":  inputTokens,
		"output_tokens": outputTokens,
		"cached_tokens": cachedTokens,
	}
	if latencyMs != nil {
		seeded["latency_ms"] = float64(*latencyMs)
	}

	out := make(map[string]any, len(seeded)+len(metadata))
	for k, v := range seeded {
		out[k] = v
	}
	// Copied second so anything the caller set overrides the derived value.
	for k, v := range metadata {
		out[k] = v
	}
	return out
}

// workflowMetadataKeys are the workflow fields an engine sets on the metadata
// map for workflow scenarios, rather than on message Meta.
var workflowMetadataKeys = []string{
	"workflow_current_state",
	"workflow_transitions",
	"workflow_complete",
}

// workflowExtras merges workflow state found in the message history with the
// workflow keys an engine may have placed on the metadata map. Shared by
// BuildEvalContext and BuildGuardrailEvalContext so the eval and guardrail
// paths cannot drift on what a workflow handler gets to see.
//
// Indexing a nil metadata map is safe, so no nil check is needed.
func workflowExtras(messages []types.Message, metadata map[string]any) map[string]any {
	extras := ExtractWorkflowExtras(messages)
	for _, key := range workflowMetadataKeys {
		v, ok := metadata[key]
		if !ok {
			continue
		}
		if extras == nil {
			extras = make(map[string]any)
		}
		extras[key] = v
	}
	return extras
}

// MetaToolsOffered is the message-meta key carrying the tool names a turn handed
// the provider. The provider stage stamps it onto the assistant message it
// produces, so the set is still readable when evals run later against stored
// messages.
const MetaToolsOffered = types.MetaToolsOffered

// currentTurnMessages narrows a history to the turn in progress: everything
// from the last user message onward.
//
// ToolsOffered means what THIS turn handed the provider, but Messages is the
// history up to the current turn, so extracting over all of it answers a
// different question - one where a tools_offered check with absent:true can
// never fail after the tool has been offered once anywhere in the
// conversation (#2037). Only the offered set is narrowed; EvalContext.Messages
// stays whole, because the session-scoped handlers need it.
//
// A turn may open with several user messages (duplex accumulates them before
// the end-of-turn boundary), and cutting at the last one drops the earlier
// ones. That is harmless here: a user message never carries an offered set.
// Returns the whole history when no user message is present, which is the
// honest answer for a transcript whose turn boundaries cannot be seen.
func currentTurnMessages(messages []types.Message) []types.Message {
	return messages[max(lastUserIndex(messages), 0):]
}

// ExtractToolsOffered returns the union of the tool sets recorded under
// MetaToolsOffered on the messages, sorted and deduplicated, or nil when there
// are none.
//
// A turn can hand the provider a different set on each tool round, so the union
// is what the turn offered. Per-round detail is in the per-message meta.
func ExtractToolsOffered(messages []types.Message) []string {
	seen := map[string]bool{}
	for i := range messages {
		if messages[i].Meta == nil {
			continue
		}
		for _, name := range toStringSlice(messages[i].Meta[MetaToolsOffered]) {
			seen[name] = true
		}
	}
	if len(seen) == 0 {
		return nil
	}
	offered := make([]string, 0, len(seen))
	for name := range seen {
		offered = append(offered, name)
	}
	sort.Strings(offered)
	return offered
}

// toStringSlice coerces a meta value to a string slice. Meta survives a JSON
// round-trip through the state store, which turns []string into []any, so both
// shapes have to be handled or the set silently vanishes on replay.
func toStringSlice(v any) []string {
	switch vals := v.(type) {
	case []string:
		return vals
	case []any:
		out := make([]string, 0, len(vals))
		for _, item := range vals {
			if name, ok := item.(string); ok {
				out = append(out, name)
			}
		}
		return out
	default:
		return nil
	}
}

// ExtractToolCalls builds ToolCallRecords from a message history by matching
// assistant tool calls with their corresponding tool-role result messages. Each
// record's TurnIndex is the index of the assistant message in messages, and its
// Outputs are the outputs the call's result presented. A call is followed by those
// its tool made to other tools (types.NestedToolCall). The calls a composition's
// steps made count as its reply's.
func ExtractToolCalls(messages []types.Message) []ToolCallRecord {
	results := pairToolResults(messages)
	call := 0

	var toolCalls []ToolCallRecord
	for i := range messages {
		if messages[i].Role != "assistant" {
			continue
		}
		for _, tc := range messages[i].ToolCalls {
			result := results[call]
			call++
			if result == nil && askedAgain(messages, i, tc.ID) {
				continue
			}
			toolCalls = append(toolCalls, buildToolCallRecord(tc, i, result))
			toolCalls = append(toolCalls, nestedCallRecords(i, result)...)
		}
		toolCalls = append(toolCalls, nestedCallRecords(i, &messages[i])...)
	}
	return toolCalls
}

// askedAgain reports whether a paused composition's message at index at makes the
// call id, and a later pause of the run makes it again: each pause lists every call
// the run still waits on (types.MetaCompositionRun).
func askedAgain(messages []types.Message, at int, id string) bool {
	if messages[at].Meta[types.MetaCompositionRun] == nil {
		return false
	}
	return slices.ContainsFunc(messages[at+1:], func(m types.Message) bool {
		return m.Meta[types.MetaCompositionRun] != nil &&
			slices.ContainsFunc(m.ToolCalls, func(tc types.MessageToolCall) bool { return tc.ID == id })
	})
}

// ExtractWorkflowExtras pulls workflow metadata from message Meta fields.
// Returns nil if no workflow metadata is found.
func ExtractWorkflowExtras(messages []types.Message) map[string]any {
	extras := make(map[string]any)
	for i := range messages {
		if messages[i].Meta == nil {
			continue
		}
		if state, ok := messages[i].Meta["_workflow_state"]; ok {
			extras["workflow_state"] = state
		}
		if state, ok := messages[i].Meta["_workflow_current_state"]; ok {
			extras["workflow_current_state"] = state
		}
		if transitions, ok := messages[i].Meta["_workflow_transitions"]; ok {
			extras["workflow_transitions"] = transitions
		}
		if complete, ok := messages[i].Meta["_workflow_complete"]; ok {
			extras["workflow_complete"] = complete
		}
	}
	if len(extras) == 0 {
		return nil
	}
	return extras
}

// pairToolResults returns the result of each tool call in messages, in the order of
// the calls, and nil for a call without one. An ID is unique only within a reply, as
// some providers number a reply's calls and some servers send no ID at all, so a
// result answers the earliest of the latest calls with its ID that has none yet.
func pairToolResults(messages []types.Message) []*types.Message {
	var results []*types.Message
	open := map[string][]int{} // by ID, the calls waiting for a result
	for i := range messages {
		m := &messages[i]
		if m.Role == roleAssistant {
			for _, tc := range m.ToolCalls {
				delete(open, tc.ID) // an earlier reply's
			}
			for _, tc := range m.ToolCalls {
				open[tc.ID] = append(open[tc.ID], len(results))
				results = append(results, nil)
			}
		}
		if m.Role != "tool" || m.ToolResult == nil {
			continue
		}
		if waiting := open[m.ToolResult.ID]; len(waiting) > 0 {
			results[waiting[0]] = m
			open[m.ToolResult.ID] = waiting[1:]
		}
	}
	return results
}

// buildToolCallRecord creates a ToolCallRecord from a tool call and its result.
// resultMsg is nil for a call without one.
func buildToolCallRecord(tc types.MessageToolCall, turnIndex int, resultMsg *types.Message) ToolCallRecord {
	record := ToolCallRecord{
		TurnIndex: turnIndex,
		ToolName:  tc.Name,
	}
	if len(tc.Args) > 0 {
		record.Arguments = parseJSONArgs(tc.Args)
	}
	if resultMsg != nil {
		if text, ok := resultMsg.Meta[types.MetaCompacted].(string); ok {
			record.Compacted = &text
		}
		if resultMsg.ToolResult != nil && len(resultMsg.ToolResult.Parts) > 0 {
			record.Result = resultMsg.ToolResult.Parts
		} else {
			record.Result = resultMsg.Content
		}
		if resultMsg.ToolResult != nil && resultMsg.ToolResult.Error != "" {
			record.Error = resultMsg.ToolResult.Error
			record.ErrorType = resultMsg.ToolResult.ErrorType
		}
		if resultMsg.ToolResult != nil {
			record.Outputs = resultMsg.ToolResult.Outputs
		}
	}
	return record
}

// nestedCallRecords is the records of the nested calls msg carries.
func nestedCallRecords(turnIndex int, msg *types.Message) []ToolCallRecord {
	if msg == nil {
		return nil
	}
	var records []ToolCallRecord
	for _, call := range msg.NestedToolCalls() {
		records = append(records, ToolCallRecord{
			TurnIndex: turnIndex, ToolName: call.Name, Arguments: parseJSONArgs(call.Args),
			Result: call.Result, Error: call.Error, ErrorType: call.ErrorType,
		})
	}
	return records
}

// parseJSONArgs parses JSON bytes into a map, returning nil on failure.
func parseJSONArgs(data []byte) map[string]any {
	var args map[string]any
	if err := json.Unmarshal(data, &args); err != nil {
		return nil
	}
	return args
}

// validationsToPriorResults converts ValidationResult entries from the last
// assistant message into EvalResult entries. This seeds PriorResults so that
// evals like guardrail_triggered can inspect pipeline-level guardrail outcomes
// without coupling to message.Validations directly.
//
// Details are carried across. The guardrail recorder stamps the firing's
// "direction" ("input" or "output") into ValidationResult.Details, and dropping
// the map here left that distinction unreadable on the eval side — the assertion
// could see that a guardrail of some type fired but not which side it judged,
// which is the distinction PRE_LLM_GUARDRAILS_DESIGN §4.5 exists to serve
// (#1718). Everything else a guardrail put in its decision metadata rides along
// for the same reason: PriorResults is the only channel between the two.
//
// A validator's id becomes the result's EvalID, so an assertion can name one of
// two validators of the same type.
func validationsToPriorResults(messages []types.Message) []EvalResult {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != roleAssistant {
			continue
		}
		if len(messages[i].Validations) == 0 {
			return nil
		}
		results := make([]EvalResult, len(messages[i].Validations))
		for j, v := range messages[i].Validations {
			score := 1.0
			if !v.Passed {
				score = 0.0
			}
			results[j] = EvalResult{
				Type:    v.ValidatorType,
				EvalID:  v.ValidatorID,
				Score:   &score,
				Details: copyDetails(v.Details),
			}
		}
		return results
	}
	return nil
}

// copyDetails shallow-copies a validation's details map.
//
// PriorResults is handed to arbitrary eval handlers, including third-party
// ones; aliasing the map would let any of them mutate the recorded message's
// Validations. Returns nil for an empty map so a validation without details
// produces an EvalResult that still marshals without a "details" key.
func copyDetails(details map[string]any) map[string]any {
	if len(details) == 0 {
		return nil
	}
	out := make(map[string]any, len(details))
	for k, v := range details {
		out[k] = v
	}
	return out
}
