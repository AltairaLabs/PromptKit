package sdk

import (
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/sandbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/programs"
)

// ProgramOption configures [WithPrograms].
type ProgramOption func(*programs.Config)

// WithPrograms lets the model call tools from a Python program it writes, which runs
// in sb. Only what the program prints goes back into the conversation, so a task that
// needs many calls, or reads large results, costs far fewer tokens. It offers the
// model one tool, program__run.
//
// PromptKit does not run the program itself. sb must isolate what it runs, which
// PromptKit cannot check, have python3, and implement [sandbox.Interactive]. The
// sandbox that runs commands on the host is refused. The caller closes sb.
//
// Name the tools a program may call with [ProgramTools]: there is no default. Its
// calls are held to what the model's own are: the prompt's tools, hooks, the tool
// policy and its limits, and approval, which a program cannot wait for, so a call
// that needs it fails. A tool hook is asked about program__run as well, with the
// code in its arguments, and can deny it.
//
//	box := dockerrun.New(dockerrun.Config{Image: "python:3.12-alpine", Network: "none"})
//	conv, _ := sdk.Open("./ops.pack.json", "assistant",
//	    sdk.WithPrograms(box, sdk.ProgramTools("get_spend", "mcp__crm__*")),
//	)
func WithPrograms(sb sandbox.Sandbox, opts ...ProgramOption) Option {
	return func(c *config) error {
		cfg := programs.Config{Sandbox: sb}
		for _, opt := range opts {
			opt(&cfg)
		}
		capab, err := programs.New(cfg)
		c.programs = capab
		return err
	}
}

// ProgramTools names the tools a program may call: a name, or a prefix ending in
// "*". Capability tools (workflow, memory, skills, agents, media) cannot be among
// them.
func ProgramTools(names ...string) ProgramOption {
	return func(c *programs.Config) { c.Tools = append(c.Tools, names...) }
}

// ProgramTimeout bounds a program, the tools it calls included. The default is
// [programs.DefaultTimeout].
func ProgramTimeout(d time.Duration) ProgramOption {
	return func(c *programs.Config) { c.Timeout = d }
}

// ProgramMaxCalls sets how many tool calls one program may make. The default is
// [programs.DefaultMaxCalls].
func ProgramMaxCalls(n int) ProgramOption {
	return func(c *programs.Config) { c.MaxCalls = n }
}
