package sdk

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/sandbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/sandbox/direct"
	"github.com/AltairaLabs/PromptKit/runtime/v2/programs"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// programBox stands in for a sandbox that isolates: the tests wrote the programs.
type programBox struct{ *direct.Sandbox }

const programsPack = `{"id": "p", "version": "1.0.0",
	"tools": {
		"get_spend": {"name": "get_spend", "description": "Spend", "parameters": {"type": "object", "properties": {"id": {"type": "string"}}}},
		"refund": {"name": "refund", "description": "Refund", "parameters": {"type": "object", "properties": {}}}},
	"prompts": {"chat": {"id": "chat", "name": "Chat", "version": "1.0.0", "system_template": "Help.", "tools": ["get_spend", "refund"]}}}`

// denySpendOf refuses get_spend for one customer.
type denySpendOf struct {
	hooks.ToolHook
	id string
}

func (denySpendOf) Name() string { return "deny" }
func (h denySpendOf) BeforeExecution(_ context.Context, req hooks.ToolRequest) hooks.Decision {
	var args struct{ ID string }
	_ = json.Unmarshal(req.Args, &args)
	if args.ID == h.id {
		return hooks.Deny("private")
	}
	return hooks.Allow
}
func (denySpendOf) AfterExecution(context.Context, hooks.ToolRequest, hooks.ToolResponse) hooks.Decision {
	return hooks.Allow
}

// A program calls the application's tools under its hooks, and the model is given
// what the program printed and nothing else.
func TestPrograms(t *testing.T) {
	require.NoError(t, sandbox.ReplaceFactory("test_program_box", func(name string, _ map[string]any) (sandbox.Sandbox, error) {
		return programBox{direct.New(name)}, nil
	}))
	file := filepath.Join(t.TempDir(), "runtime.yaml")
	require.NoError(t, os.WriteFile(file, []byte(`apiVersion: promptkit.altairalabs.ai/v1alpha1
kind: RuntimeConfig
spec:
  sandboxes: {box: {mode: test_program_box}}
  programs: {sandbox: box, tools: [get_spend], timeout_ms: 30000, max_calls: 3}
`), 0o600))
	code, _ := json.Marshal(map[string]string{"code": `
for id in ("a", "b", "c", "d"):
    try:
        print(id, get_spend(id=id)["spend"])
    except ToolError as e:
        print(id, e)
try:
    call_tool("refund")
except ToolError as e:
    print(e)
`})
	for name, opt := range map[string]Option{
		"option":         WithPrograms(programBox{direct.New("")}, ProgramTools("get_spend"), ProgramMaxCalls(3)),
		"runtime config": WithRuntimeConfig(file),
	} {
		w := newConvWire(t, convWireReply{ToolName: programs.ToolName, ToolArgs: string(code)}, convWireReply{Text: "Done."})
		bus := events.NewEventBus()
		var calls []string
		bus.SubscribeAll(func(e *events.Event) {
			if d, ok := e.Data.(*events.ToolCallEventData); ok && e.Type == events.EventToolCallCompleted {
				calls = append(calls, d.ToolName+" for "+map[bool]string{true: "the model", false: "a program"}[d.ParentCallID == ""])
			}
		})
		conv := openConvPack(t, w, programsPack, opt, WithEventBus(bus), WithToolHook(denySpendOf{id: "b"}))
		var ran []any
		conv.OnTool("get_spend", func(args map[string]any) (any, error) {
			ran = append(ran, args["id"])
			return map[string]int{"spend": 10 * len(ran)}, nil
		})
		conv.OnTool("refund", func(map[string]any) (any, error) {
			t.Error("a program may not call it")
			return nil, nil
		})

		resp, err := conv.Send(t.Context(), "Who spent what?")

		require.NoError(t, err, name)
		assert.Equal(t, "Done.", resp.Text(), name)
		assert.Equal(t, []any{"a", "c"}, ran, name)
		msgs := resp.TurnMessages()
		require.Len(t, msgs, 4, "%s: question, program, its result, answer", name)
		var result struct{ Output, Error string }
		require.NoError(t, json.Unmarshal([]byte(msgs[2].ToolResult.GetTextContent()), &result), name)
		assert.Empty(t, result.Error, name)
		assert.Equal(t, "a 10\nb Tool get_spend blocked by hook: private\nc 20\n"+
			"d a program may make no more than 3 calls\na program may not call refund\n", result.Output, name)
		require.NoError(t, conv.Close())
		bus.Close()
		assert.Equal(t, []string{"get_spend for a program", "get_spend for a program", "program__run for the model"}, calls, name)
	}
}

// denyImports refuses programs that import something.
type denyImports struct{ hooks.ToolHook }

func (denyImports) Name() string { return "deny-imports" }
func (denyImports) BeforeExecution(_ context.Context, req hooks.ToolRequest) hooks.Decision {
	if req.Name == programs.ToolName && strings.Contains(string(req.Args), "import") {
		return hooks.Deny("no imports")
	}
	return hooks.Allow
}
func (denyImports) AfterExecution(context.Context, hooks.ToolRequest, hooks.ToolResponse) hooks.Decision {
	return hooks.Allow
}

// A tool hook sees the code before it runs, and can deny it.
func TestPrograms_HookDeniesAProgram(t *testing.T) {
	for code, want := range map[string]string{
		"import os": "Tool program__run blocked by hook: no imports", "print(1)": "{\n  \"output\": \"1\\n\"\n}",
	} {
		w := newConvWire(t, convWireReply{ToolName: programs.ToolName, ToolArgs: `{"code":"` + code + `"}`}, convWireReply{Text: "Done."})
		conv := openConvPack(t, w, programsPack, WithPrograms(programBox{direct.New("")}, ProgramTools("get_spend")), WithToolHook(denyImports{}))
		resp, err := conv.Send(t.Context(), "Go.")
		require.NoError(t, err)
		assert.Equal(t, want, resp.TurnMessages()[2].ToolResult.GetTextContent())
	}
}

func TestPrograms_RefusedAtOpen(t *testing.T) {
	path := createTestPackFile(t, programsPack)
	_, err := Open(path, "chat", WithSkipSchemaValidation(), WithPrograms(direct.New(""), ProgramTools("get_spend")))
	require.ErrorContains(t, err, "runs commands on this host")
	_, err = Open(path, "chat", WithSkipSchemaValidation(), WithPrograms(programBox{direct.New("")}, ProgramTools("get_spend"), ProgramTimeout(-1)))
	require.ErrorContains(t, err, "cannot be negative")
}

// A program cannot wait for approval. Its call fails, and leaves nothing that
// someone could still approve.
func TestPrograms_CallThatNeedsApproval(t *testing.T) {
	w := newConvWire(t, convWireReply{ToolName: programs.ToolName, ToolArgs: `{"code":"try:\n  refund()\nexcept ToolError as e:\n  print(e)"}`}, convWireReply{Text: "Done."})
	conv := openConvPack(t, w, programsPack, WithPrograms(programBox{direct.New("")}, ProgramTools("refund")))
	conv.OnToolAsync("refund", func(map[string]any) sdktools.PendingResult {
		return sdktools.PendingResult{Reason: "money", Message: "Refund?"}
	}, func(map[string]any) (any, error) {
		t.Error("ran without approval")
		return nil, nil
	})
	resp, err := conv.Send(t.Context(), "Refund me.")
	require.NoError(t, err)
	assert.Equal(t, "Done.", resp.Text())
	assert.Empty(t, resp.PendingTools())
	assert.Contains(t, resp.TurnMessages()[2].ToolResult.GetTextContent(), "tool refund cannot be called by another tool: it needs approval")
	pending, err := conv.PendingTools(t.Context())
	require.NoError(t, err)
	assert.Empty(t, pending)
}
