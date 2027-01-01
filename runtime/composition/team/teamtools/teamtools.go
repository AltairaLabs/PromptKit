// Package teamtools gives the members of a team (RFC 0022) their tools, as a
// capability.Capability on a team.Board.
//
// A host changes them as it does those of the memory capability:
//   - the Board is the host's, or team.NewBoard;
//   - a Board that implements ToolProvider adds tools of its own for every member;
//   - a descriptor override changes how a tool is described, and may add arguments to it,
//     which the Board gets as team.Command.Extras and team.Query.Extras;
//   - any other capability can have tools for members: it offers them to a step that has a
//     capability.StepView.Member.
package teamtools

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// The names of the tools, which RFC 0022 fixes. No other tool may start with Prefix.
const (
	Prefix = composition.TeamToolPrefix

	PostTool   = Prefix + "post"
	ReadTool   = Prefix + "read"
	SearchTool = Prefix + "search"
	ReviseTool = Prefix + "revise"
	ClaimTool  = Prefix + "claim"
	// WaitTool only says that its member wants to wait: what runs the member pauses it.
	WaitTool = Prefix + "wait"

	// These are for the members that organize the team.
	CloseTool  = Prefix + "close"
	AssignTool = Prefix + "assign"
	AddTool    = Prefix + "add"
	RetireTool = Prefix + "retire"
	FinishTool = Prefix + "finish"
)

// ExecutorMode is the Mode of the tools, and the name of their executor.
const ExecutorMode = "team"

// DefaultLimit is how many posts a read or a search returns that does not say.
const DefaultLimit = 50

// organizing are the tools of the members that organize the team.
var organizing = []string{CloseTool, AssignTool, AddTool, RetireTool, FinishTool}

// ToolProvider is a Board that has tools of its own, which every member of its teams is
// offered. RegisterTools runs once, on a registry made for it. The executors it registers
// serve all teams: tools.CallOrigin.Member says who calls. A name may not start with Prefix.
type ToolProvider interface {
	RegisterTools(registry *tools.Registry)
}

// CapabilityConfig configures the capability.
type CapabilityConfig struct {
	// Board has the teams. It may be nil for a catalog that only lists the tools.
	Board team.Board
	// Tools adds the tools of a Board that is wrapped in another. Nil: those of Board, if
	// it is a ToolProvider.
	Tools ToolProvider
}

// Capability offers a member of a team its tools. It is offered nowhere else. One serves
// every team on its Board.
type Capability struct {
	cfg CapabilityConfig

	once  sync.Once
	own   []*tools.ToolDescriptor // the team's, then the board's
	execs []tools.Executor        // the board's
	err   error
}

var _ capability.Capability = (*Capability)(nil)

// NewCapability returns the capability for cfg.
func NewCapability(cfg CapabilityConfig) *Capability { return &Capability{cfg: cfg} }

// Name implements capability.Capability.
func (c *Capability) Name() string { return ExecutorMode }

// Tools implements capability.Capability. It fails when a tool of the board has a name that
// is kept for the team's.
func (c *Capability) Tools(capability.CatalogConfig) ([]*tools.ToolDescriptor, error) {
	c.once.Do(c.build)
	return c.own, c.err
}

func (c *Capability) build() {
	c.own = descriptors()
	provider := c.cfg.Tools
	if provider == nil {
		provider, _ = c.cfg.Board.(ToolProvider)
	}
	if provider == nil {
		return
	}
	scratch := tools.NewRegistry()
	provider.RegisterTools(scratch)
	for _, name := range scratch.List() {
		if strings.HasPrefix(name, Prefix) {
			c.err = fmt.Errorf("the board's tool %q: the prefix %s is kept for the tools of RFC 0022", name, Prefix)
			return
		}
		d := scratch.Get(name)
		c.own = append(c.own, d)
		if exec, found := scratch.LookupExecutor(d.Mode); found && !slices.ContainsFunc(c.execs, func(e tools.Executor) bool {
			return e.Name() == exec.Name()
		}) {
			c.execs = append(c.execs, exec)
		}
	}
}

// Offer implements capability.Capability: only a member of a team has these tools.
func (c *Capability) Offer(capability.SessionView) []*tools.ToolDescriptor { return nil }

// OfferInStep implements capability.Capability: to a member, those it may use, whatever its
// prompt lists.
func (c *Capability) OfferInStep(s capability.StepView) []*tools.ToolDescriptor {
	if s.Member == nil {
		return nil
	}
	own, err := c.Tools(capability.CatalogConfig{})
	if err != nil {
		return nil
	}
	names := capability.Names(own)
	if !s.Member.Organizes {
		names = slices.DeleteFunc(names, func(name string) bool { return slices.Contains(organizing, name) })
	}
	offered := capability.Named(s.Templates, own, names)
	for i, d := range offered {
		switch {
		case d.Name == FinishTool && len(s.Member.OutputSchema) > 0:
			offered[i] = withOutput(d, s.Member.OutputSchema)
		case d.Name == PostTool && !s.Member.Organizes:
			offered[i] = withoutTasks(d)
		}
	}
	return offered
}

// Bind implements capability.Capability.
func (c *Capability) Bind(capability.SessionView) ([]tools.Executor, error) {
	if _, err := c.Tools(capability.CatalogConfig{}); err != nil {
		return nil, err
	}
	return append([]tools.Executor{&executor{board: c.cfg.Board}}, c.execs...), nil
}

// withoutTasks is d, team__post, for a member that may not create a task. A host that took the
// types out of the schema has it as it is.
func withoutTasks(d *tools.ToolDescriptor) *tools.ToolDescriptor {
	var input map[string]any
	_ = json.Unmarshal(d.InputSchema, &input) // or it has no types
	properties, _ := input[keyProperties].(map[string]any)
	kind, _ := properties[argType].(map[string]any)
	types, ok := kind["enum"].([]any)
	if !ok {
		return d
	}
	kind["enum"] = slices.DeleteFunc(types, func(t any) bool { return t == string(team.Task) })
	own := *d
	own.InputSchema, _ = json.Marshal(input) // it was JSON
	return &own
}

// withOutput is d, team__finish, with schema as that of its argument output: the model sees
// what the output has to be, and an output that is not is refused before it is proposed. A
// host that took the argument out of the schema has it as it is.
func withOutput(d *tools.ToolDescriptor, schema json.RawMessage) *tools.ToolDescriptor {
	var input, output map[string]any
	if json.Unmarshal(d.InputSchema, &input) != nil || json.Unmarshal(schema, &output) != nil {
		return d
	}
	properties, _ := input[keyProperties].(map[string]any)
	if _, has := properties[argOutput]; !has {
		return d
	}
	moveRefs(output)
	for _, defs := range []string{keyDefs, keyDefinitions} { // where models know to look for them
		if _, taken := input[defs]; !taken && output[defs] != nil {
			input[defs] = output[defs]
			delete(output, defs)
		}
	}
	properties[argOutput] = output
	raw, err := json.Marshal(input)
	if err != nil {
		return d
	}
	narrowed := *d
	narrowed.InputSchema = raw
	return &narrowed
}

// Where a schema keeps the schemas it names.
const (
	keyDefs        = "$defs"
	keyDefinitions = "definitions"
)

// moveRefs has the references inside a schema point to where withOutput puts it.
func moveRefs(schema any) {
	switch s := schema.(type) {
	case []any:
		for _, one := range s {
			moveRefs(one)
		}
	case map[string]any:
		for key, value := range s {
			if ref, ok := value.(string); ok && key == "$ref" {
				s[key] = moved(ref)
				continue
			}
			moveRefsOf(key, value)
		}
	}
}

// moveRefsOf does it for the value of one keyword.
func moveRefsOf(keyword string, value any) {
	switch keyword {
	case "const", "enum", "default", "examples": // values, not schemas
	case keyProperties, "patternProperties", keyDefs, keyDefinitions, "dependentSchemas":
		named, _ := value.(map[string]any) // by names that say nothing
		for _, one := range named {
			moveRefs(one)
		}
	default:
		moveRefs(value)
	}
}

// moved is where a reference points to now.
func moved(ref string) string {
	inside := strings.HasPrefix(ref, "#")
	if !inside || strings.HasPrefix(ref, "#/"+keyDefs+"/") || strings.HasPrefix(ref, "#/"+keyDefinitions+"/") {
		return ref
	}
	return "#/" + keyProperties + "/" + argOutput + ref[1:]
}
