// Package programs lets the model call tools from a program it writes, instead of
// one by one. The program runs in a sandbox the application supplies, and only what
// it prints goes back into the conversation, so a task that needs many calls or
// reads large results costs far fewer tokens.
//
// PromptKit does not run the program itself, and cannot tell whether a sandbox
// isolates it: that is the application's responsibility. New refuses the one it
// knows does not, sandbox/direct, which runs commands on the host.
//
// A program's calls go through the tool loop that runs the model's own
// (tools.ToolCall.CallTool), so what the model may call, hooks, limits and events
// apply to them.
package programs

import (
	"context"
	_ "embed" // the runner
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/sandbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/sandbox/direct"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

const (
	// ToolName is the tool the model runs a program with.
	ToolName = tools.ProgramToolName
	// ExecutorMode is the Mode of ToolName, and its executor's name.
	ExecutorMode = "program"

	// DefaultTimeout bounds a program, the tools it calls included.
	DefaultTimeout = time.Minute
	// DefaultMaxCalls is how many tool calls a program may make.
	DefaultMaxCalls = 100

	// maxOutput is how many characters a program may print: beyond it the rest is
	// cut, and the result says so.
	maxOutput = 50_000
)

// runner is what the sandbox runs: it runs the model's program and passes its
// calls on.
//
//go:embed runner.py
var runner string

// Config configures New.
type Config struct {
	// Sandbox runs the programs. It must implement sandbox.Interactive, have
	// python3 (3.9 or later), and isolate what it runs. Its owner closes it.
	Sandbox sandbox.Sandbox
	// Tools are the tools a program may call, as allowed_tools names them: a name,
	// or a prefix ending in "*". It is required. Capability tools (workflow,
	// memory, skills, agents, media, programs) cannot be among them.
	Tools []string
	// Timeout bounds a program, starting the sandbox and the tools it calls
	// included. Zero is DefaultTimeout.
	Timeout time.Duration
	// MaxCalls is how many tool calls a program may make. Zero is
	// DefaultMaxCalls. The turn's own limits apply as well.
	MaxCalls int
}

// Capability is the capability.Capability that offers ToolName, at every state. It
// holds only its configuration, so one serves every session.
type Capability struct {
	cfg     Config
	sandbox sandbox.Interactive
	tool    *tools.ToolDescriptor
}

var _ capability.Capability = (*Capability)(nil)

// New returns the capability for cfg, or an error saying why programs cannot run
// with it.
func New(cfg Config) (*Capability, error) {
	if cfg.Sandbox == nil {
		return nil, errors.New("programs: a sandbox is required")
	}
	if _, host := cfg.Sandbox.(*direct.Sandbox); host {
		return nil, fmt.Errorf("programs: sandbox %q runs commands on this host, unprotected: "+
			"use one that isolates them", cfg.Sandbox.Name())
	}
	sb, ok := cfg.Sandbox.(sandbox.Interactive)
	if !ok {
		return nil, fmt.Errorf("programs: sandbox %q cannot exchange data with a program while it runs: "+
			"it does not implement sandbox.Interactive", cfg.Sandbox.Name())
	}
	if len(cfg.Tools) == 0 {
		return nil, errors.New("programs: name the tools a program may call")
	}
	for _, name := range cfg.Tools {
		if name == "" || name == "*" || tools.IsImplicitTool(name) {
			return nil, fmt.Errorf("programs: %q cannot be called by a program: "+
				"name tools of the application, the pack or an MCP server", name)
		}
	}
	if cfg.Timeout < 0 || cfg.MaxCalls < 0 {
		return nil, errors.New("programs: the timeout and the number of calls cannot be negative")
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.MaxCalls == 0 {
		cfg.MaxCalls = DefaultMaxCalls
	}
	cfg.Tools = slices.Clone(cfg.Tools)
	return &Capability{cfg: cfg, sandbox: sb, tool: descriptor(cfg)}, nil
}

// stopMargin is how much longer than a program its tool call may take, for the
// sandbox to stop it and clean up.
const stopMargin = 30 * time.Second

func descriptor(cfg Config) *tools.ToolDescriptor {
	return &tools.ToolDescriptor{
		Name: ToolName,
		Mode: ExecutorMode,
		Description: "Run a Python program that can call other tools as functions, with keyword arguments: " +
			"tool_name(argument=\"value\"). It can call: " + strings.Join(cfg.Tools, ", ") + ". " +
			"For a name Python does not allow, use call_tool(\"tool-name\", argument=\"value\"). " +
			"A call returns what the tool returns, already parsed: an object is a dict, a list is a list, " +
			"and text is a string. It raises ToolError if it fails. " +
			"Go by what a tool's description says it returns: do not write a program just to look at a result. " +
			"You get back only what the program prints. Use a program to make many calls, or to filter, count or " +
			"combine large results, and print just what you need. For one small lookup, call the tool itself. " +
			"The standard library is available, calls can be made from threads, and nothing is kept between programs.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{` +
			`"code":{"type":"string","description":"The Python source of the program."}},"required":["code"]}`),
		OutputSchema: json.RawMessage(`{"type":"object","properties":{"output":{"type":"string"},` +
			`"truncated":{"type":"boolean"},"error":{"type":"string"}},"required":["output"]}`),
		TimeoutMs: int((cfg.Timeout + stopMargin).Milliseconds()),
	}
}

// Name implements capability.Capability.
func (c *Capability) Name() string { return "programs" }

// Tools implements capability.Capability.
func (c *Capability) Tools(capability.CatalogConfig) ([]*tools.ToolDescriptor, error) {
	return c.own(), nil
}

func (c *Capability) own() []*tools.ToolDescriptor { return []*tools.ToolDescriptor{c.tool} }

// Offer implements capability.Capability: programs are offered at every state.
func (c *Capability) Offer(s capability.SessionView) []*tools.ToolDescriptor {
	return capability.Named(s.Templates, c.own(), []string{ToolName})
}

// OfferInStep implements capability.Capability: to a step whose tools list names
// ToolName.
func (c *Capability) OfferInStep(s capability.StepView) []*tools.ToolDescriptor {
	if !slices.Contains(s.StepTools, ToolName) {
		return nil
	}
	return capability.Named(s.Templates, c.own(), []string{ToolName})
}

// Bind implements capability.Capability.
func (c *Capability) Bind(capability.SessionView) ([]tools.Executor, error) {
	return []tools.Executor{&executor{c}}, nil
}

// mayCall reports whether a program may call the tool called name.
func (c *Capability) mayCall(name string) bool {
	return !tools.IsImplicitTool(name) && name != tools.ResultSearchToolName &&
		slices.ContainsFunc(c.cfg.Tools, func(p string) bool { return tools.MatchToolPattern(p, name) })
}

var errNeedsCall = errors.New("programs: a program runs only as a tool call of a conversation")

// executor runs ToolName.
type executor struct{ *Capability }

var _ tools.CallExecutor = (*executor)(nil)

// Name implements tools.Executor.
func (e *executor) Name() string { return ExecutorMode }

// Execute implements tools.Executor. A program's calls need the call it runs for
// (ExecuteCall).
func (e *executor) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, errNeedsCall
}
