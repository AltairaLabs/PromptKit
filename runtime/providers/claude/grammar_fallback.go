package claude

import (
	"errors"
	"net/http"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// grammarTooLargeMessage is the part of the 400 the Messages API returns when
// the grammar it compiles from a request's schemas is over its size limit,
// captured live (issue #3045):
//
//	The compiled grammar is too large, which would cause performance issues.
//	Simplify your tool schemas or reduce the number of strict tools.
//
// Bedrock and Azure carry the same message, so the body is matched wherever it
// sits in the error text.
const grammarTooLargeMessage = "compiled grammar is too large"

// isGrammarTooLarge reports whether err is the API refusing a request because
// its compiled grammar is too large.
func isGrammarTooLarge(err error) bool {
	var httpErr *providers.ProviderHTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusBadRequest &&
		strings.Contains(httpErr.Body, grammarTooLargeMessage)
}

// hasStrictTool reports whether tools, as BuildTooling made them, holds a tool
// that opts into strict tool use.
func hasStrictTool(tools any) bool {
	declared, _ := tools.([]claudeTool)
	for i := range declared {
		if declared[i].Strict {
			return true
		}
	}
	return false
}

// toolSetKey names a tool set: its tools' names, in order.
func toolSetKey(declared []claudeTool) string {
	names := make([]string, len(declared))
	for i := range declared {
		names[i] = declared[i].Name
	}
	return strings.Join(names, ",")
}

// strictRefusedFor reports whether the API has refused declared's strict
// tools as too large a grammar on this provider (withStrictGrammarFallback).
func (p *ToolProvider) strictRefusedFor(declared []claudeTool) bool {
	if p.strictRefused == nil {
		return false
	}
	_, refused := p.strictRefused.Load(toolSetKey(declared))
	return refused
}

// withStrictGrammarFallback runs call, and when the API refuses the request
// because its compiled grammar is too large, runs call once more with every
// tool non-strict. When that succeeds, it records the tool set on the provider
// so later requests with it go out non-strict from the start.
//
// fitStrictTools keeps a request within Anthropic's documented strict limits,
// but the server also caps the size of the grammar compiled from the whole
// request, non-strict tools included, and that cap cannot be computed from the
// schemas: ten small tools can exceed it. Sending every tool non-strict, with
// the caller's schema, is what the API accepts, and tools.SchemaValidator still
// checks the arguments the model returns.
//
// This applies when additional_config.strict_tools is true too: the setting
// asks for strict where the API takes it, and failing every request is worse
// than the warning. The retry is skipped when the request carried no strict
// tool (the retry would send the same request): the tool set was already
// refused, or the output schema took the whole strict budget. A second
// refusal is returned as is and nothing is recorded, so a refusal that strict
// tools did not cause leaves later requests strict. The record is per tool set:
// another conversation on the provider with fewer tools keeps strict.
func (p *ToolProvider) withStrictGrammarFallback(
	tools any, out *claudeOutputConfig, call func() error,
) error {
	declared, _ := tools.([]claudeTool)
	if p.strictRefused == nil || !hasStrictTool(declared) {
		return call()
	}
	err := call()
	if !isGrammarTooLarge(err) || !hasStrictTool(p.fitStrictTools(declared, out)) {
		return err
	}
	// Mark the set for the retry with a token of this attempt, so a failed
	// retry removes only its own mark, never one a concurrent success made.
	key := toolSetKey(declared)
	attempt := new(struct{ byte })
	p.strictRefused.Store(key, attempt)
	if err = call(); err != nil {
		p.strictRefused.CompareAndDelete(key, attempt)
		return err
	}
	logger.Warn("claude: the API refused the request's strict tools because the grammar it compiles "+
		"from the whole request is over the server's size limit; sent them without strict tool use, "+
		"as this provider will for this tool set from now on "+
		"(set additional_config.strict_tools: false to skip the refused first request)",
		"provider", p.ID(), "model", p.model, "tools", key)
	return nil
}

// nonStrictTools returns declared with every tool sent without strict tool use
// and with the caller's schema.
func nonStrictTools(declared []claudeTool) []claudeTool {
	out := make([]claudeTool, len(declared))
	for i, t := range declared {
		out[i] = t
		if t.Strict {
			out[i].Strict = false
			out[i].InputSchema = t.callerSchema
		}
	}
	return out
}
