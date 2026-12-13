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

// withStrictGrammarFallback runs call, and when the API refuses the request
// because its compiled grammar is too large, records on the provider that its
// tools go out without strict tool use and runs call once more.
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
// than the warning. The retry is skipped when no tool was strict (the request
// would be the same), and when the provider had already dropped strict before
// call ran; a second refusal is returned as is.
func (p *ToolProvider) withStrictGrammarFallback(tools any, call func() error) error {
	if p.strictRefused == nil || p.strictRefused.Load() || !hasStrictTool(tools) {
		return call()
	}
	err := call()
	if !isGrammarTooLarge(err) {
		return err
	}
	if !p.strictRefused.Swap(true) {
		logger.Warn("claude: the API refused the request's strict tools because the grammar it compiles "+
			"from the whole request is over the server's size limit; retrying with every tool sent without "+
			"strict tool use, and sending them that way from now on "+
			"(set additional_config.strict_tools: false to skip the refused first request)",
			"provider", p.ID(), "model", p.model)
	}
	return call()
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
