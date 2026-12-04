package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/variables"
)

// WithJSONInput binds a structured value to the prompt's template variables for
// the turn a single Send or Stream call starts. It is the input half of the
// "function-style" pattern: pass a JSON object in, run one turn, and (paired
// with WithResponseFormat) get JSON back.
//
// v may be any JSON-marshalable value — a map[string]any, a struct, or a
// json.RawMessage. The marshaled value is bound to template variables as
// follows:
//
//   - {{input}} is always bound to the whole value as compact JSON.
//   - If the value is a JSON object, each top-level field is also bound to
//     {{field}}: JSON strings pass through verbatim; numbers, booleans, objects
//     and arrays are bound as their compact JSON encoding. A real top-level
//     field named "input" shadows the synthetic whole-object variable.
//
// Bound variables override open-time WithVariables defaults (the live request
// wins). If the caller passes an empty message, the input JSON is also used as
// the user-turn message; a non-empty message is left untouched and only the
// variables are added.
//
// The variables stay bound through every round of the turn, the rounds a
// Resume, ResumeStream or Continue of it runs included, and the next Send or
// Stream replaces them with its own (none without this option). A
// variables.Provider reads them on each of those rounds with
// variables.RequestVars on the context it is given. Like the
// tools of WithClientTools, they are held by the conversation in memory: a
// turn resumed on a conversation reopened from the state store renders with
// that conversation's own variables.
//
//	resp, _ := conv.Send(ctx, "", sdk.WithJSONInput(map[string]any{"topic": "x"}))
func WithJSONInput(v any) SendOption {
	return func(c *sendConfig) error {
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("WithJSONInput: marshal input: %w", err)
		}
		c.jsonInputRaw = raw
		c.jsonInputVars = bindJSONInputVars(raw)
		return nil
	}
}

// bindJSONInputVars maps a marshaled JSON value to flat string template
// variables per the WithJSONInput contract.
func bindJSONInputVars(raw json.RawMessage) map[string]string {
	vars := make(map[string]string)

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err == nil {
		for k, v := range obj {
			vars[k] = jsonValueToString(v)
		}
	}

	// The whole object is exposed as {{input}} unless a real top-level field
	// named "input" already claimed that name.
	if _, exists := vars["input"]; !exists {
		vars["input"] = string(raw)
	}

	return vars
}

// jsonValueToString renders a single JSON value as a template-variable string:
// JSON strings are unquoted; everything else keeps its compact JSON encoding.
func jsonValueToString(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return string(raw)
}

// turnVars are the variables the current turn binds (WithJSONInput). They are
// turn state, as the turn's client tools are (turnTools): every round of the
// turn renders them, the rounds a Resume, ResumeStream or Continue runs
// included, and the next Send or Stream replaces them with its own.
type turnVars struct {
	mu   sync.RWMutex
	vars map[string]string
}

// setTurnVars makes vars the turn's bound variables, replacing the previous
// turn's; nil binds none.
func (c *Conversation) setTurnVars(vars map[string]string) {
	c.turnVars.mu.Lock()
	defer c.turnVars.mu.Unlock()
	c.turnVars.vars = vars
}

// turnVarsSnapshot returns a copy of the turn's bound variables, or nil.
func (c *Conversation) turnVarsSnapshot() map[string]string {
	c.turnVars.mu.RLock()
	defer c.turnVars.mu.RUnlock()
	if len(c.turnVars.vars) == 0 {
		return nil
	}
	out := make(map[string]string, len(c.turnVars.vars))
	for k, v := range c.turnVars.vars {
		out[k] = v
	}
	return out
}

// withTurnRequestVars returns ctx carrying the turn's bound variables as
// request variables (variables.RequestVars), for a host's variables.Provider
// to read on every round of the turn. Returns ctx unchanged when there are
// none.
func (c *Conversation) withTurnRequestVars(ctx context.Context) context.Context {
	return variables.WithRequestVars(ctx, c.turnVarsSnapshot())
}

// turnVarProvider resolves the turn's bound variables (see WithJSONInput)
// into the rendered variable set. It is registered once at pipeline-build
// time and runs on every round, so each round of a turn observes that turn's
// variables. It is ordered last among providers so the turn's values win.
type turnVarProvider struct {
	conv *Conversation
}

// Name identifies the provider in logs and merge ordering.
func (turnVarProvider) Name() string { return "turn-input" }

// Provide returns the turn's bound variables, or nil when none.
func (p turnVarProvider) Provide(context.Context) (map[string]string, error) {
	return p.conv.turnVarsSnapshot(), nil
}

// Compile-time assertion that turnVarProvider implements variables.Provider.
var _ variables.Provider = turnVarProvider{}

// withTurnVars returns a provider list with the turn's bound variables
// appended last, so they win over user-configured providers and open-time
// WithVariables. The input slice is not mutated.
func (c *Conversation) withTurnVars(existing []variables.Provider) []variables.Provider {
	out := make([]variables.Provider, 0, len(existing)+1)
	out = append(out, existing...)
	out = append(out, turnVarProvider{conv: c})
	return out
}
