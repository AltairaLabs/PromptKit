package prompt_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/xeipuuv/gojsonschema"

	"github.com/AltairaLabs/PromptKit/runtime/v2/persistence/memory"
	yamlrepo "github.com/AltairaLabs/PromptKit/runtime/v2/persistence/yaml"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt/schema"
)

// compileAuthoredPrompt writes body as the prompt config file for taskType,
// loads it through the YAML prompt repository and a registry, and compiles it
// with PackCompiler.Compile, as a tool compiling a kit does.
func compileAuthoredPrompt(t *testing.T, taskType, body string) *prompt.Pack {
	t.Helper()
	dir := t.TempDir()
	file := filepath.Join(dir, taskType+".yaml")
	require.NoError(t, os.WriteFile(file, []byte(body), 0o600))

	repo := yamlrepo.NewYAMLPromptRepository(dir, map[string]string{taskType: file})
	pack, err := prompt.NewPackCompiler(prompt.NewRegistryWithRepository(repo)).Compile(taskType, "test")
	require.NoError(t, err)
	return pack
}

// emittedPrompt marshals pack as the compiler writes it and returns the
// emitted document's prompt for taskType.
func emittedPrompt(t *testing.T, pack *prompt.Pack, taskType string) (doc []byte, pr map[string]any) {
	t.Helper()
	data, err := prompt.NewPackCompiler(nil).MarshalPack(pack)
	require.NoError(t, err)
	var back struct {
		Prompts map[string]map[string]any `json:"prompts"`
	}
	require.NoError(t, json.Unmarshal(data, &back))
	require.Contains(t, back.Prompts, taskType)
	return data, back.Prompts[taskType]
}

// RFC 0017: a prompt config's `provider` names the requires.providers key that
// runs the prompt, and reaches the compiled pack's prompt unchanged.
func TestAuthoredPromptProviderReachesTheEmittedPack(t *testing.T) {
	pack := compileAuthoredPrompt(t, "draft", `
apiVersion: promptkit.io/v1alpha1
kind: PromptConfig
metadata:
  name: draft
spec:
  task_type: draft
  version: 1.0.0
  description: Drafts a reply
  system_template: You draft replies.
  provider: drafter
`)

	data, pr := emittedPrompt(t, pack, "draft")
	require.Equal(t, "drafter", pr["provider"])

	result, err := schema.ValidateJSONAgainstLoader(data,
		gojsonschema.NewStringLoader(schema.GetEmbeddedSchema()))
	require.NoError(t, err)
	require.True(t, result.Valid, "emitted pack must validate: %v", result.Errors)
}

// A prompt config that names no provider compiles as before: the prompt
// carries no `provider` key, so it runs on the default provider.
func TestPromptWithoutProviderEmitsNoProviderKey(t *testing.T) {
	pack := compileAuthoredPrompt(t, "chat", `
apiVersion: promptkit.io/v1alpha1
kind: PromptConfig
metadata:
  name: chat
spec:
  task_type: chat
  version: 1.0.0
  system_template: You chat.
`)

	_, pr := emittedPrompt(t, pack, "chat")
	require.Equal(t, "You chat.", pr["system_template"], "precondition: the prompt was compiled")
	require.NotContains(t, pr, "provider")
}

// ToConfig carries the prompt's provider back into a Config, so a pack prompt
// converted to a config and compiled again keeps it.
func TestToConfigRoundTripsPromptProvider(t *testing.T) {
	cfg := prompt.ToConfig(&prompt.PackPrompt{
		ID: "draft", Version: "1.0.0", SystemTemplate: "You draft.", Provider: "drafter",
	}, "draft")
	require.Equal(t, "drafter", cfg.Spec.Provider)

	repo := memory.NewPromptRepository()
	repo.RegisterPrompt("draft", cfg)
	pack, err := prompt.NewPackCompiler(prompt.NewRegistryWithRepository(repo)).Compile("draft", "test")
	require.NoError(t, err)
	_, pr := emittedPrompt(t, pack, "draft")
	require.Equal(t, "drafter", pr["provider"])
}

// everyAuthorableFieldPromptYAML sets every prompt config field that has a
// place in the compiled prompt. Add a field here when the compiler learns to
// carry one.
const everyAuthorableFieldPromptYAML = `
apiVersion: promptkit.io/v1alpha1
kind: PromptConfig
metadata:
  name: everything
spec:
  task_type: everything
  version: 1.0.0
  description: Sets every authorable field
  system_template: "You help {{customer}}."
  provider: drafter
  variables:
    - name: customer
      required: true
  allowed_tools: [lookup]
  tool_policy:
    tool_choice: auto
  parameters:
    temperature: 0.2
  evals:
    - id: tone
      type: contains
      trigger: every_turn
      params:
        patterns: ["thanks"]
  validators:
    - type: max_length
      params:
        max_characters: 500
  media:
    enabled: true
    supported_types: [image]
  tested_models:
    - provider: openai
      model: gpt-4
      date: "2026-01-01"
  model_overrides:
    gpt-4:
      system_template_suffix: " Be brief."
  extensions:
    acme:tier: gold
`

// notAuthorablePromptFields are the compiled prompt's fields that no prompt
// config sets, each with the reason. Adding one is a design decision: the
// spec defines the field, and a kit cannot write it.
var notAuthorablePromptFields = map[string]string{
	"Pipeline": "the compiler emits no pipeline block: nothing reads it, and authors took it for " +
		"live config (#2929). A pack that already carries one still loads",
}

// TestEveryCompiledPromptFieldIsAuthorable is the guard for the gap #2175
// (extensions) and #3061 (provider) each closed by hand: a field the spec puts
// on Prompt, and packspec generates, that the hand-written prompt.Spec never
// gained, so no prompt config could set it and createPackPrompt never copied
// it. The pack format had the field; authoring did not.
//
// TestEveryPackStructIsAccountedFor cannot see this: packspec.Prompt is
// generated, so it is exempt, and the gap is between two types rather than in
// one. So compile a config that sets everything through the real loader and
// compiler, and require every field of the compiled prompt to come out set,
// unless notAuthorablePromptFields says why it never can.
func TestEveryCompiledPromptFieldIsAuthorable(t *testing.T) {
	pack := compileAuthoredPrompt(t, "everything", everyAuthorableFieldPromptYAML)
	pr := pack.Prompts["everything"]
	require.NotNil(t, pr)

	rv := reflect.ValueOf(*pr)
	rt := rv.Type()
	fields := map[string]bool{}
	var unset []string
	for i := 0; i < rt.NumField(); i++ {
		name := rt.Field(i).Name
		fields[name] = true
		populated := !rv.Field(i).IsZero()
		reason, notAuthorable := notAuthorablePromptFields[name]
		switch {
		case notAuthorable && populated:
			t.Errorf("stale entry: notAuthorablePromptFields lists %s, but a prompt config sets it "+
				"now — drop the entry (reason was: %s)", name, reason)
		case !notAuthorable && !populated:
			unset = append(unset, name)
		}
	}
	for name := range notAuthorablePromptFields {
		if !fields[name] {
			t.Errorf("stale entry: notAuthorablePromptFields lists %s, which %s no longer has", name, rt)
		}
	}

	sort.Strings(unset)
	if len(unset) > 0 {
		t.Errorf("a prompt config cannot set these fields of the compiled %s: %v\n\n"+
			"The spec defines them, so a pack can carry them, but nothing authored reaches them. "+
			"Either add the field to prompt.Spec, copy it in createPackPrompt and set it in "+
			"everyAuthorableFieldPromptYAML, or list it in notAuthorablePromptFields with the reason "+
			"a kit must not set it.", rt, unset)
	}
}
