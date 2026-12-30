package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
)

// scopeCandidateKey is what a gate's references call the output its step would end with.
const scopeCandidateKey = "candidate"

// scopeGateKey is what a gate's pass calls the gate itself: ${gate.output.X}.
const scopeGateKey = "gate"

// ErrGateNotRun fails a step that has an exit gate where nothing runs it: in an engine of
// New or NewWithRecorder, whose StepExecutor is not given the gate.
var ErrGateNotRun = errors.New("the step has an exit gate, which this executor does not run (RFC 0021)")

// Gate is the exit gate of an agent step (RFC 0021), with the values its references
// read, so that whatever runs the step's loop can run its gate, in another process too.
type Gate struct {
	// ExitGate is the gate as the pack has it. Tool names the tool to call.
	*composition.ExitGate
	// Scope has the values the gate's references read: the composition's input, the
	// outputs of steps and a foreach's element.
	Scope map[string]any `json:"scope,omitempty"`
}

// newGate is step's gate in scope, or nil when it has none.
func newGate(step *composition.Step, scope Scope) *Gate {
	if step.Termination == nil || step.Termination.Gate == nil {
		return nil
	}
	g := &Gate{ExitGate: step.Termination.Gate, Scope: map[string]any{}}
	for _, root := range composition.GateReferences(g.ExitGate) {
		if value, ok := scope[root]; ok {
			g.Scope[root] = value
		}
	}
	return g
}

// Args are the arguments to call the gate's tool with, when the step would end with
// candidate, a JSON value.
func (g *Gate) Args(candidate json.RawMessage) (json.RawMessage, error) {
	scope, err := g.scope(candidate, nil)
	if err != nil {
		return nil, err
	}
	args, err := resolveInput(g.ExitGate.Args, scope)
	if err != nil {
		return nil, fmt.Errorf("gate args: %w", err)
	}
	return plainJSON(args)
}

// Passed reports whether the step may end with candidate, by the output the gate's tool
// had. A pass that compares a value there is none of is an error, not a gate that failed:
// a broken check is no feedback for a model.
func (g *Gate) Passed(candidate, output json.RawMessage) (bool, error) {
	scope, err := g.scope(candidate, output)
	if err != nil {
		return false, err
	}
	passed, err := (&predicateEval{scope: scope, strict: true}).eval(g.Pass)
	if err != nil {
		return false, fmt.Errorf("gate pass: %w", err)
	}
	return passed, nil
}

func (g *Gate) scope(candidate, output json.RawMessage) (Scope, error) {
	scope := Scope{}
	for name, value := range g.Scope {
		scope[name] = value
	}
	var value any
	if err := json.Unmarshal(candidate, &value); err != nil {
		return nil, fmt.Errorf("reading the gate's candidate: %w", err)
	}
	scope[scopeCandidateKey] = value
	if output != nil {
		decoded, err := decodeOutput(output)
		if err != nil {
			return nil, fmt.Errorf("reading the gate's output: %w", err)
		}
		scope[scopeGateKey] = map[string]any{scopeOutputKey: decoded}
	}
	return scope, nil
}

// CandidatePaths are the paths of a gate's references into the candidate, each as its
// segments: "${candidate.a.b}" is [a b], and "${candidate}" is empty.
func CandidatePaths(g *composition.ExitGate) [][]string {
	var paths [][]string
	for _, path := range composition.GatePaths(g) {
		inside := path[1:]
		known := slices.ContainsFunc(paths, func(p []string) bool { return slices.Equal(p, inside) })
		if path[0] == scopeCandidateKey && !known {
			paths = append(paths, inside)
		}
	}
	return paths
}
