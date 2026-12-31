// Package pack provides internal pack loading functionality.
package pack

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/inbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"

	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt/schema"

	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
)

// SchemaValidationError represents a schema validation error with details.
type SchemaValidationError struct {
	Errors []string
}

func (e *SchemaValidationError) Error() string {
	if len(e.Errors) == 1 {
		return fmt.Sprintf("pack schema validation failed: %s", e.Errors[0])
	}
	return fmt.Sprintf("pack schema validation failed with %d errors", len(e.Errors))
}

// ValidateAgainstSchema validates pack JSON data against the PromptPack schema.
// It uses the $schema URL from the pack if present, otherwise uses the embedded schema.
// The PROMPTKIT_SCHEMA_SOURCE environment variable can override this behavior:
//   - "local": Always use embedded schema (default, for offline support)
//   - "remote": Always fetch from URL
//   - file path: Load schema from local file
//
// Returns nil if validation passes, or a SchemaValidationError with details.
func ValidateAgainstSchema(data []byte) error {
	// Extract $schema from the pack to support versioned schemas
	packSchemaURL := schema.ExtractSchemaURL(data)

	schemaLoader, err := schema.GetSchemaLoader(packSchemaURL)
	if err != nil {
		return fmt.Errorf("failed to load schema: %w", err)
	}

	result, err := schema.ValidateJSONAgainstLoader(data, schemaLoader)
	if err != nil {
		return fmt.Errorf("schema validation error: %w", err)
	}

	if !result.Valid {
		errors := make([]string, 0, len(result.Errors))
		for _, e := range result.Errors {
			errors = append(errors, fmt.Sprintf("%s: %s", e.Field, e.Description))
		}
		return &SchemaValidationError{Errors: errors}
	}

	return nil
}

// WorkflowValidationError represents a workflow section validation error with details.
type WorkflowValidationError struct {
	Errors   []string
	Warnings []string
}

func (e *WorkflowValidationError) Error() string {
	if len(e.Errors) == 1 {
		return fmt.Sprintf("workflow validation failed: %s", e.Errors[0])
	}
	return fmt.Sprintf("workflow validation failed with %d errors: %s",
		len(e.Errors), e.Errors[0])
}

// ValidateWorkflow validates the workflow section of a pack.
// Returns nil if workflow is nil (the section is optional) or if validation passes.
// Warnings are returned inside the error value when errors are also present.
func validateWorkflowSection(p *Pack) error {
	if p.Workflow == nil {
		return nil
	}

	var errs []string
	if p.Workflow.Version != 1 && p.Workflow.Version != 2 {
		errs = append(errs, fmt.Sprintf("workflow.version must be 1 or 2, got %d", p.Workflow.Version))
	}
	if len(p.Workflow.States) == 0 {
		errs = append(errs, "workflow.states must be non-empty")
		return &WorkflowValidationError{Errors: errs}
	}
	if _, ok := p.Workflow.States[p.Workflow.Entry]; !ok {
		errs = append(errs, fmt.Sprintf(
			"workflow.entry %q does not reference a key in states", p.Workflow.Entry))
	}
	errs = append(errs, validateWorkflowStateRefs(p)...)

	if len(errs) > 0 {
		return &WorkflowValidationError{Errors: errs}
	}
	return nil
}

// validateWorkflowStateRefs checks each state's prompt_task resolves to a prompt
// and each on_event target resolves to a state.
func validateWorkflowStateRefs(p *Pack) []string {
	promptSet := make(map[string]bool, len(p.Prompts))
	for k := range p.Prompts {
		promptSet[k] = true
	}

	// States and events in name order, so the findings, and the first one the
	// error names, are the same on every run.
	var errs []string
	for _, name := range slices.Sorted(maps.Keys(p.Workflow.States)) {
		state := p.Workflow.States[name]
		// Composition-orchestrated states run a sub-pipeline; prompt_task is not required.
		if packspec.Deref(state.Orchestration, "") != "composition" && !promptSet[state.PromptTask] {
			errs = append(errs, fmt.Sprintf(
				"workflow.states[%q].prompt_task %q does not reference a valid prompt",
				name, state.PromptTask))
		}
		for _, event := range slices.Sorted(maps.Keys(state.OnEvent)) {
			target := state.OnEvent[event]
			if _, ok := p.Workflow.States[target]; !ok {
				errs = append(errs, fmt.Sprintf(
					"workflow.states[%q].on_event[%q] target %q does not exist in states",
					name, event, target))
			}
		}
	}
	return errs
}

// AgentsValidationError represents an agents section validation error with details.
type AgentsValidationError struct {
	Errors []string
}

func (e *AgentsValidationError) Error() string {
	if len(e.Errors) == 1 {
		return fmt.Sprintf("agents validation failed: %s", e.Errors[0])
	}
	return fmt.Sprintf("agents validation failed with %d errors: %s",
		len(e.Errors), e.Errors[0])
}

// ValidateAgents validates the agents section of a pack.
// Returns nil if agents is nil (the section is optional) or if validation passes.
func validateAgentsSection(p *Pack) error {
	if p.Agents == nil {
		return nil
	}

	var errs []string

	errs = append(errs, validateAgentsStructure(p.Agents, p.Prompts)...)
	errs = append(errs, validateAgentsModes(p.Agents.Members)...)
	errs = append(errs, validateAgentsState(p)...)

	if len(errs) > 0 {
		return &AgentsValidationError{Errors: errs}
	}
	return nil
}

// validateAgentsState checks RFC 0011 rules: a state-backed agent member's
// state must reference a key in the pack's workflow.states, which must exist.
func validateAgentsState(p *Pack) []string {
	var errs []string
	for _, key := range slices.Sorted(maps.Keys(p.Agents.Members)) {
		def := p.Agents.Members[key]
		if def.State == "" {
			continue
		}
		if p.Workflow == nil {
			errs = append(errs, fmt.Sprintf(
				"agents.members[%q] sets state %q but requires a top-level workflow", key, def.State))
			continue
		}
		if _, ok := p.Workflow.States[def.State]; !ok {
			errs = append(errs, fmt.Sprintf(
				"agents.members[%q] state %q does not reference a valid workflow state", key, def.State))
		}
	}
	return errs
}

// validateAgentsStructure checks members, entry, and prompt references.
func validateAgentsStructure(agents *AgentsConfig, prompts map[string]*Prompt) []string {
	var errs []string

	if len(agents.Members) == 0 {
		errs = append(errs, "agents.members must be non-empty")
	}

	if agents.Entry == "" {
		errs = append(errs, "agents.entry is required")
	}

	if agents.Entry != "" && len(agents.Members) > 0 {
		if _, ok := agents.Members[agents.Entry]; !ok {
			errs = append(errs, fmt.Sprintf(
				"agents.entry %q does not reference a key in agents.members", agents.Entry))
		}
	}

	for _, key := range slices.Sorted(maps.Keys(agents.Members)) {
		if _, ok := prompts[key]; !ok {
			errs = append(errs, fmt.Sprintf(
				"agents.members key %q does not reference a valid prompt", key))
		}
	}

	return errs
}

// validateAgentsModes checks input/output MIME type formats for all members.
func validateAgentsModes(members map[string]*AgentDef) []string {
	var errs []string
	for _, key := range slices.Sorted(maps.Keys(members)) {
		def := members[key]
		for _, mode := range def.InputModes {
			if !isValidMIMEFormat(mode) {
				errs = append(errs, fmt.Sprintf(
					"agents.members[%q].input_modes: %q is not a valid MIME type", key, mode))
			}
		}
		for _, mode := range def.OutputModes {
			if !isValidMIMEFormat(mode) {
				errs = append(errs, fmt.Sprintf(
					"agents.members[%q].output_modes: %q is not a valid MIME type", key, mode))
			}
		}
	}
	return errs
}

// isValidMIMEFormat checks if a string looks like a valid MIME type (type/subtype).
// It performs a lightweight format check, not a full registry lookup.
func isValidMIMEFormat(s string) bool {
	if s == "" {
		return false
	}
	// Must contain exactly one slash separating non-empty type and subtype
	slashIdx := -1
	for i, c := range s {
		if c == '/' {
			if slashIdx >= 0 {
				return false // multiple slashes
			}
			slashIdx = i
		}
	}
	if slashIdx <= 0 || slashIdx >= len(s)-1 {
		return false
	}
	return true
}

// GovernanceValidationError reports RFC 0016 governance references that do
// not resolve. Warnings found alongside the errors are carried too.
type GovernanceValidationError struct {
	Errors   []string
	Warnings []string
}

func (e *GovernanceValidationError) Error() string {
	if len(e.Errors) == 1 {
		return fmt.Sprintf("governance validation failed: %s", e.Errors[0])
	}
	return fmt.Sprintf("governance validation failed with %d errors: %s",
		len(e.Errors), e.Errors[0])
}

// validateGovernanceSection runs the RFC 0016 reference checks. Errors fail
// the load; warnings are logged, because the spec says an undeclared prefix
// must never make a pack invalid.
func validateGovernanceSection(p *Pack) error {
	res := p.ValidateGovernance()
	for _, w := range res.Warnings {
		logger.Warn("pack governance", "warning", w)
	}
	if len(res.Errors) > 0 {
		return &GovernanceValidationError{Errors: res.Errors, Warnings: res.Warnings}
	}
	return nil
}

// CompositionValidationError reports RFC 0010 composition findings that make a
// pack unusable: a step or state reference that does not resolve, or a broken
// composition rule. Warnings are the non-blocking findings reported with them.
type CompositionValidationError struct {
	Errors   []string
	Warnings []string
}

func (e *CompositionValidationError) Error() string {
	if len(e.Errors) == 1 {
		return fmt.Sprintf("composition validation failed: %s", e.Errors[0])
	}
	return fmt.Sprintf("composition validation failed with %d errors: %s", len(e.Errors), e.Errors[0])
}

// Supports is what the SDK can do for a composition beyond running its steps. durable
// is the host's word that runs survive a restart.
func Supports(durable bool) composition.RuntimeSupport {
	return composition.RuntimeSupport{Events: true, Timeouts: true, Gates: true, Teams: true, Durable: durable}
}

// validateCompositionSection runs the RFC 0010 composition checks: each
// composition's rules and references, and each workflow state's composition
// reference. An error refuses the pack. Warnings, such as a tool the host may
// supply, are not logged here (OpenComposition loads a pack twice);
// sdk.ValidatePack reports them.
func validateCompositionSection(p *Pack, durable bool) error {
	if len(p.Compositions) == 0 && p.Workflow == nil {
		return nil
	}
	res := p.ValidateCompositionsForRuntime(Supports(durable), true)
	if res.HasErrors() {
		return &CompositionValidationError{Errors: res.Errors, Warnings: res.Warnings}
	}
	return nil
}

// validateStepSchemas refuses a pack with a step that relies on a schema it cannot have,
// in any of its compositions: an await_event step whose payload_schema cannot be read or
// compiled, and an exit gate that reads what is not in its step's output_schema.
func validateStepSchemas(p *Pack) error {
	resolve := SchemaResolver(p)
	for _, name := range slices.Sorted(maps.Keys(p.Compositions)) {
		if comp := p.Compositions[name]; comp != nil {
			if err := checkStepSchemas(comp.Steps, resolve); err != nil {
				return fmt.Errorf("composition %q: %w", name, err)
			}
		}
	}
	return nil
}

// SchemaResolver reads the schemas a pack's compositions name, beside the pack. It is
// nil for a pack that was not read from a file.
func SchemaResolver(p *Pack) func(path string) (json.RawMessage, error) {
	if p == nil || p.FilePath == "" {
		return nil
	}
	return stage.NewFileSchemaResolver(filepath.Dir(p.FilePath))
}

// checkStepSchemas checks the steps of within, nested ones included.
func checkStepSchemas(within []*composition.Step, resolve func(string) (json.RawMessage, error)) error {
	for _, step := range within {
		if step.Kind == composition.KindAwaitEvent {
			if _, err := inbox.StepWait(step, resolve); err != nil {
				return fmt.Errorf("step %q: %w", step.ID, err)
			}
		}
		if err := checkGateSchema(step, resolve); err != nil {
			return fmt.Errorf("step %q: %w", step.ID, err)
		}
		if err := checkStepSchemas(composition.NestedSteps(step), resolve); err != nil {
			return err
		}
	}
	return nil
}

// checkGateSchema checks that each ${candidate.X} of a step's exit gate is in its
// output_schema (RFC 0021 rule 3).
func checkGateSchema(step *composition.Step, resolve func(string) (json.RawMessage, error)) error {
	if step.OutputSchema == "" || resolve == nil {
		return nil
	}
	paths := engine.CandidatePaths(composition.GateOf(step))
	if len(paths) == 0 {
		return nil
	}
	raw, err := resolve(step.OutputSchema)
	if err != nil {
		return fmt.Errorf("output_schema %q: %w", step.OutputSchema, err)
	}
	var shape any
	if err := json.Unmarshal(raw, &shape); err != nil {
		return fmt.Errorf("output_schema %q: %w", step.OutputSchema, err)
	}
	for _, path := range paths {
		if !schemaHas(shape, path) {
			return fmt.Errorf("%s reads ${candidate.%s}, which is not in output_schema %q",
				composition.GateField(step), strings.Join(path, "."), step.OutputSchema)
		}
	}
	return nil
}

// schemaHas reports whether a value of schema can have something at path. A schema that
// describes its value in other ways than by properties may: it is not looked into.
func schemaHas(shape any, path []string) bool {
	if allowed, plain := shape.(bool); plain {
		return allowed
	}
	fields, ok := shape.(map[string]any)
	if !ok {
		return false
	}
	if len(path) == 0 {
		return true
	}
	properties, _ := fields["properties"].(map[string]any)
	if next, listed := properties[path[0]]; listed {
		return schemaHas(next, path[1:])
	}
	for _, other := range []string{"$ref", "allOf", "anyOf", "oneOf"} {
		if fields[other] != nil {
			return true
		}
	}
	return false
}
