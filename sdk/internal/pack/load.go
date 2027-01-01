// Package pack provides SDK-side loading and conversion for PromptPacks.
//
// The pack data types are the runtime's canonical types, aliased in alias.go.
// This file adds the behavior the SDK needs on top of them: schema-validated
// loading, and conversion into the runtime prompt.Registry / tool repository
// consumed by the pipeline.
package pack

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/persistence/memory"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// LoadOptions configures pack loading behavior.
type LoadOptions struct {
	// SkipSchemaValidation disables JSON schema validation during load.
	// Default is false (validation enabled).
	SkipSchemaValidation bool

	// NoCompositions loads a pack for a use that runs none of its compositions, so
	// that the files they name beside the pack may be missing.
	NoCompositions bool

	// Durable accepts compositions with durable: true. Without it, or
	// NoCompositions, a pack that has one is refused.
	Durable bool
}

// Load loads a pack from a JSON file.
// By default, the pack is validated against the PromptPack JSON schema.
// Use LoadOptions to customize behavior.
func Load(path string, opts ...LoadOptions) (*Pack, error) {
	// Merge options (last wins)
	var options LoadOptions
	for _, opt := range opts {
		options = opt
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve path: %w", err)
	}

	data, err := os.ReadFile(absPath) //nolint:gosec // Path is resolved to absolute
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("pack not found: %s", absPath)
		}
		return nil, fmt.Errorf("failed to read pack: %w", err)
	}

	// Validate against schema unless skipped
	if !options.SkipSchemaValidation {
		if validationErr := ValidateAgainstSchema(data); validationErr != nil {
			return nil, validationErr
		}
	} else {
		warnDroppedToolPolicyKeys(absPath, data)
	}

	pack, err := parse(data, options.Durable || options.NoCompositions)
	if err != nil {
		return nil, err
	}
	pack.FilePath = absPath
	sum := sha256.Sum256(data)
	pack.Digest = hex.EncodeToString(sum[:])

	// RFC 0019: the schemas of the events its compositions wait for, which are
	// beside the pack.
	if !options.NoCompositions {
		if err := validateStepSchemas(pack); err != nil {
			return nil, err
		}
	}

	return pack, nil
}

// Parse parses pack JSON data.
func Parse(data []byte) (*Pack, error) { return parse(data, false) }

func parse(data []byte, durable bool) (*Pack, error) {
	var pack Pack
	if err := json.Unmarshal(data, &pack); err != nil {
		return nil, fmt.Errorf("failed to parse pack JSON: %w", err)
	}

	// Validate basic structure
	if len(pack.Prompts) == 0 {
		return nil, fmt.Errorf("pack contains no prompts")
	}

	// Validate workflow section if present
	if err := validateWorkflowSection(&pack); err != nil {
		return nil, err
	}

	// Validate agents section if present
	if err := validateAgentsSection(&pack); err != nil {
		return nil, err
	}

	// RFC 0016 governance references. An unresolved reference is an error;
	// an undeclared CURIE prefix only warns.
	if err := validateGovernanceSection(&pack); err != nil {
		return nil, err
	}

	// RFC 0010 compositions: unresolved step and state references, and broken
	// composition rules, refuse the pack here rather than when it first runs.
	if err := validateCompositionSection(&pack, durable); err != nil {
		return nil, err
	}

	return &pack, nil
}

// ToPromptRegistry builds a prompt.Registry from the pack so the SDK uses the
// same PromptAssemblyMiddleware as Arena. Every prompt can reference every
// pack fragment by name (Pack.PromptConfig), as the PromptPack spec defines.
func ToPromptRegistry(p *Pack) *prompt.Registry {
	repo := memory.NewPromptRepository()

	for taskType := range p.Prompts {
		repo.RegisterPrompt(taskType, p.PromptConfig(taskType))
	}

	for name, content := range p.Fragments {
		repo.RegisterFragment(name, &prompt.Fragment{
			Type:    "text",
			Content: content,
		})
	}

	return prompt.NewRegistryWithRepository(repo)
}

// noParameters is the input schema of a tool the pack declares no parameters for: an
// object, of whatever a caller gives it.
const noParameters = `{"type":"object","properties":{}}`

// ToolInputSchema is the JSON Schema of a pack tool's arguments.
func ToolInputSchema(tool *Tool) (json.RawMessage, error) {
	if tool.Parameters == nil {
		return json.RawMessage(noParameters), nil
	}
	return json.Marshal(tool.Parameters)
}

// ToToolRepository builds a memory.ToolRepository from the pack so the SDK uses
// the same tools.Registry as Arena. Pack tools are registered with mode "local"
// as a placeholder; the host binds the real execution mode.
func ToToolRepository(p *Pack) *memory.ToolRepository {
	repo := memory.NewToolRepository()

	for name, tool := range p.Tools {
		paramsJSON, err := ToolInputSchema(tool)
		if err != nil {
			continue
		}

		desc := &tools.ToolDescriptor{
			Name:        name,
			Description: tool.Description,
			InputSchema: paramsJSON,
			Mode:        "local",
			Declaration: packspec.Clone(tool),
		}
		_ = repo.SaveTool(desc)
	}

	return repo
}
