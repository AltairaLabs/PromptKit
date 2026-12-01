package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// ArtifactToolName is the qualified name of the workflow set_artifact tool.
const ArtifactToolName = "workflow__set_artifact"

// ArtifactExecutorMode is the executor name for Mode-based routing.
const ArtifactExecutorMode = "workflow-artifact"

// ErrArtifactNotDeclared is returned, wrapped, when workflow__set_artifact
// names an artifact the current state does not declare. A state writes only
// its own artifacts, never another state's.
var ErrArtifactNotDeclared = errors.New("artifact not declared by the current state")

// ArtifactExecutor implements tools.Executor for workflow__set_artifact.
// Unlike TransitionExecutor, artifact mutations are safe to apply immediately
// since they only modify the context map without closing/reopening conversations.
type ArtifactExecutor struct {
	sm *StateMachine
}

// NewArtifactExecutor creates an ArtifactExecutor for the given state machine.
func NewArtifactExecutor(sm *StateMachine) *ArtifactExecutor {
	return &ArtifactExecutor{sm: sm}
}

// Name implements tools.Executor.
func (e *ArtifactExecutor) Name() string { return ArtifactExecutorMode }

// Execute implements tools.Executor. Sets the artifact value on the state machine.
func (e *ArtifactExecutor) Execute(
	_ context.Context, _ *tools.ToolDescriptor, args json.RawMessage,
) (json.RawMessage, error) {
	var a struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return nil, fmt.Errorf("failed to parse set_artifact args: %w", err)
	}
	if a.Name == "" {
		return nil, fmt.Errorf("artifact name is required")
	}

	if err := e.sm.SetDeclaredArtifact(a.Name, a.Value); err != nil {
		return nil, err
	}

	return json.Marshal(map[string]string{
		"status":   "artifact_set",
		"artifact": a.Name,
	})
}

// RegisterArtifactTool registers the workflow__set_artifact tool in the given
// registry. Only registers if the spec declares artifacts on any state.
//
// Deprecated: a session's workflow tools come from its toolset: add
// workflow.NewCapability to the runtime/toolset catalog; Compute offers
// workflow__set_artifact narrowed to the state's own artifacts.
func RegisterArtifactTool(registry *tools.Registry, spec *Spec) {
	if registry == nil || spec == nil {
		return
	}
	// Check if any state declares artifacts
	hasArtifacts := false
	for _, state := range spec.States {
		if len(state.Artifacts) > 0 {
			hasArtifacts = true
			break
		}
	}
	if !hasArtifacts {
		return
	}

	desc := BuildArtifactToolDescriptor(spec)
	desc.Mode = ArtifactExecutorMode
	_ = registry.Register(desc)
}

// BuildArtifactToolDescriptor creates a tools.ToolDescriptor for the
// workflow__set_artifact tool, with artifact names as an enum constraint.
func BuildArtifactToolDescriptor(spec *Spec) *tools.ToolDescriptor {
	// Collect all artifact names across all states
	names := collectArtifactNames(spec)

	schema := map[string]any{
		schemaKeyType: schemaTypeObject,
		schemaKeyProperties: map[string]any{
			argName: map[string]any{
				schemaKeyType:        schemaTypeString,
				schemaKeyEnum:        names,
				schemaKeyDescription: "The artifact name to set.",
			},
			argValue: map[string]any{
				schemaKeyType:        schemaTypeString,
				schemaKeyDescription: "The artifact value.",
			},
		},
		schemaKeyRequired: []string{argName, argValue},
	}
	schemaJSON, _ := json.Marshal(schema)

	return &tools.ToolDescriptor{
		Name:        ArtifactToolName,
		Namespace:   toolNamespace,
		Description: "Set a workflow artifact value. Artifacts persist across state transitions.",
		InputSchema: schemaJSON,
	}
}

// collectArtifactNames returns a deduplicated sorted list of artifact names.
func collectArtifactNames(spec *Spec) []string {
	seen := map[string]bool{}
	for _, state := range spec.States {
		for name := range state.Artifacts {
			seen[name] = true
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
