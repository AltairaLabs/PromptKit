package sdk

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Exec bindings (RuntimeConfig spec.tools.<name>.exec) are catalog
// configuration (#2956): the conversation offers and runs the bound
// definition, and no registry descriptor is changed, the host's included.

// execBindingPack's chat prompt selects fetch_invoices and slow_tool, both
// local tools.
const execBindingPack = `{
  "id": "exec-bindings", "name": "exec-bindings", "version": "1.0.0",
  "template_engine": {"version": "v1", "syntax": "{{variable}}"},
  "tools": {
    "fetch_invoices": {"name": "fetch_invoices", "description": "Fetch invoices",
      "parameters": {"type": "object", "properties": {}}},
    "slow_tool": {"name": "slow_tool", "description": "Sleeps",
      "parameters": {"type": "object", "properties": {}}}
  },
  "prompts": {
    "chat": {"id": "chat", "name": "Chat", "version": "1.0.0",
      "system_template": "You fetch.", "tools": ["fetch_invoices", "slow_tool"]}
  }
}`

// withExecBindings sets the conversation's exec bindings, as
// WithRuntimeConfig does for spec.tools.<name>.exec.
func withExecBindings(bindings map[string]*tools.ExecConfig) Option {
	return func(c *config) error {
		c.execToolConfigs = bindings
		return nil
	}
}

// offeredTool returns the conversation's offered definition of name, or nil.
func offeredTool(conv *Conversation, name string) *tools.ToolDescriptor {
	for _, d := range conv.Tools().Array {
		if d.Name == name {
			return d
		}
	}
	return nil
}

func openExecBindingConv(t *testing.T, opts ...Option) *Conversation {
	t.Helper()
	conv, err := Open(createTestPackFile(t, execBindingPack), "chat",
		append([]Option{WithProvider(newToolsetScriptProvider()), WithSkipSchemaValidation()}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	return conv
}

// A binding whose key matches no tool warns, naming the key and the tools
// there are, and rebinds nothing (#1949).
func TestExecBinding_UnmatchedKeyWarns(t *testing.T) {
	logs := captureLogs(t)
	conv := openExecBindingConv(t, withExecBindings(map[string]*tools.ExecConfig{
		"fetch_invoice": {Command: "/usr/bin/fetch-invoice"}, // misspelled key
	}))

	out := logs.String()
	assert.Contains(t, out, `level=WARN msg="toolset: exec binding skipped: no tool of that name" name=fetch_invoice`)
	assert.Contains(t, out, "tools=\"[fetch_invoices result__search slow_tool]\"", "the warning lists the tools there are")
	d := offeredTool(conv, "fetch_invoices")
	require.NotNil(t, d)
	assert.Equal(t, "local", d.Mode, "a near-miss key must not rebind a different tool")
}

// A matched binding is offered and run as an exec tool, quietly, and the
// registry's descriptor is not changed.
func TestExecBinding_MatchedToolIsOfferedBound(t *testing.T) {
	logs := captureLogs(t)
	conv := openExecBindingConv(t, withExecBindings(map[string]*tools.ExecConfig{
		"fetch_invoices": {Command: "/usr/bin/fetch-invoices", Args: []string{"--flag"}},
	}))

	assert.NotContains(t, logs.String(), "exec binding skipped")
	d := offeredTool(conv, "fetch_invoices")
	require.NotNil(t, d)
	assert.Equal(t, "exec", d.Mode)
	require.NotNil(t, d.ExecConfig)
	assert.Equal(t, "/usr/bin/fetch-invoices", d.ExecConfig.Command)
	assert.Equal(t, []string{"--flag"}, d.ExecConfig.Args)
	assert.Equal(t, "local", conv.ToolRegistry().Get("fetch_invoices").Mode, "the registry keeps the pack's mode")
}

// A binding on a host registry's tool leaves the host's descriptor as the
// host registered it.
func TestExecBinding_HostRegistryDescriptorIsUnchanged(t *testing.T) {
	host := tools.NewRegistry()
	require.NoError(t, host.Register(hostTool("fetch_invoices", "local")))
	conv := openExecBindingConv(t, WithToolRegistry(host), withExecBindings(map[string]*tools.ExecConfig{
		"fetch_invoices": {Command: "/usr/bin/fetch-invoices", TimeoutMs: 700},
	}))

	d := offeredTool(conv, "fetch_invoices")
	require.NotNil(t, d)
	assert.Equal(t, "exec", d.Mode)
	assert.Equal(t, 700, d.TimeoutMs)
	hostDesc := host.Get("fetch_invoices")
	assert.Equal(t, "local", hostDesc.Mode)
	assert.Nil(t, hostDesc.ExecConfig)
	assert.Equal(t, 0, hostDesc.TimeoutMs)
}

// A binding's timeout_ms cuts off a tool that runs longer, instead of the
// descriptor's 30s default applying.
func TestExecBinding_TimeoutBoundsCalls(t *testing.T) {
	script := filepath.Join(t.TempDir(), "slow-tool.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nsleep 5\necho '{\"result\":\"late\"}'\n"), 0o755))
	prov := newToolsetScriptProvider([]types.MessageToolCall{toolCall("c-slow", "slow_tool")})
	conv, err := Open(createTestPackFile(t, execBindingPack), "chat", WithProvider(prov),
		WithSkipSchemaValidation(), withExecBindings(map[string]*tools.ExecConfig{
			"slow_tool": {Command: script, TimeoutMs: 200},
		}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })

	start := time.Now()
	_, err = conv.Send(context.Background(), "go")
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 3*time.Second, "the call ran past the binding's timeout")
	rounds := prov.recorded()
	require.Len(t, rounds, 2)
	result := rounds[1].results["c-slow"]
	require.NotNil(t, result)
	assert.Contains(t, result.Error, "timed out")
}

// A "server" runtime binding runs on the conversation's server executor.
func TestExecBinding_ServerRuntime(t *testing.T) {
	conv := openExecBindingConv(t, withExecBindings(map[string]*tools.ExecConfig{
		"fetch_invoices": {Command: "./tools/db-query", Runtime: "server"},
	}))

	d := offeredTool(conv, "fetch_invoices")
	require.NotNil(t, d)
	assert.Equal(t, "server", d.Mode)
	entry, ok := conv.toolset().Lookup("fetch_invoices")
	require.True(t, ok)
	assert.Same(t, conv.serverExecutor, entry.Executor, "the conversation's server executor, which Close stops")
}
