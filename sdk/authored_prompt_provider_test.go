package sdk

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	yamlrepo "github.com/AltairaLabs/PromptKit/runtime/v2/persistence/yaml"
	rtprompt "github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
)

// RFC 0017 from an authored prompt config (#3061): a prompt config's
// `provider` survives compilation, and the compiled pack runs that prompt, and
// a workflow state using it, on the provider the host bound to the key.

const authoredChatPromptConfig = `
apiVersion: promptkit.io/v1alpha1
kind: PromptConfig
metadata:
  name: chat
spec:
  task_type: chat
  version: 1.0.0
  system_template: You chat.
`

func authoredDraftPromptConfig(providerKey string) string {
	return `
apiVersion: promptkit.io/v1alpha1
kind: PromptConfig
metadata:
  name: draft
spec:
  task_type: draft
  version: 1.0.0
  system_template: You draft.
  provider: ` + providerKey + `
`
}

const authoredPackRequires = `{"providers": [
	{"key": "default", "role": "llm", "required": true},
	{"key": "drafter", "role": "llm", "required": true}
]}`

const authoredPackWorkflow = `{
	"version": 1,
	"entry": "intake",
	"states": {
		"intake":   {"prompt_task": "chat", "on_event": {"Next": "drafting"}},
		"drafting": {"prompt_task": "draft", "terminal": true}
	}
}`

// compileAuthoredPack compiles the chat and draft prompt configs from YAML
// files with the runtime's pack compiler, adds the requires block and the
// workflow a kit would, and writes the pack the compiler emits.
func compileAuthoredPack(t *testing.T, draftConfig string) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{}
	for task, body := range map[string]string{"chat": authoredChatPromptConfig, "draft": draftConfig} {
		files[task] = filepath.Join(dir, task+".yaml")
		require.NoError(t, os.WriteFile(files[task], []byte(body), 0o600))
	}
	registry := rtprompt.NewRegistryWithRepository(yamlrepo.NewYAMLPromptRepository(dir, files))

	pack, err := rtprompt.NewPackCompiler(registry).CompileFromRegistry("authored-provider", "test")
	require.NoError(t, err)
	pack.Requires = &rtprompt.Requires{}
	require.NoError(t, json.Unmarshal([]byte(authoredPackRequires), pack.Requires))
	require.NoError(t, json.Unmarshal([]byte(authoredPackWorkflow), &pack.Workflow))

	data, err := rtprompt.NewPackCompiler(nil).MarshalPack(pack)
	require.NoError(t, err)
	return createTestPackFile(t, string(data))
}

// boundDrafter binds key "drafter" to a mock LLM through WithNamedProvider,
// the way a host binds a requires key.
func boundDrafter() Option {
	return WithNamedProvider(ProviderSpec{
		ID: "drafter", Type: "mock", Model: "drafter-model",
		AdditionalConfig: map[string]any{"repository": mock.NewInMemoryMockRepository("answer from drafter")},
	})
}

func TestAuthoredPromptProvider_OpenRunsOnTheBoundProvider(t *testing.T) {
	packPath := compileAuthoredPack(t, authoredDraftPromptConfig("drafter"))

	agent := newRefProvider("agent")
	conv, err := Open(packPath, "draft", WithProvider(agent), boundDrafter())
	require.NoError(t, err)
	defer conv.Close()

	resp, err := conv.Send(context.Background(), "hello")
	require.NoError(t, err)
	assert.Equal(t, "answer from drafter", resp.Text())
	assert.Zero(t, agent.callCount(), "the default provider must not run a prompt that names drafter")
}

func TestAuthoredPromptProvider_WorkflowStateRunsOnItsPromptsProvider(t *testing.T) {
	packPath := compileAuthoredPack(t, authoredDraftPromptConfig("drafter"))

	agent := newRefProvider("agent")
	wc, err := OpenWorkflow(packPath, WithProvider(agent), boundDrafter())
	require.NoError(t, err)
	defer wc.Close()
	ctx := context.Background()

	resp, err := wc.Send(ctx, "first")
	require.NoError(t, err)
	assert.Equal(t, "answer from agent", resp.Text(), "intake's prompt names no provider")

	_, err = wc.Transition("Next")
	require.NoError(t, err)
	resp, err = wc.Send(ctx, "second")
	require.NoError(t, err)
	assert.Equal(t, "answer from drafter", resp.Text(), "drafting's prompt names drafter")
	assert.Equal(t, 1, agent.callCount(), "only intake ran on the default provider")
}

func TestAuthoredPromptProvider_UndeclaredKeyFailsOpen(t *testing.T) {
	packPath := compileAuthoredPack(t, authoredDraftPromptConfig("drafterr"))

	_, err := Open(packPath, "draft", WithProvider(newRefProvider("agent")), boundDrafter())
	require.ErrorIs(t, err, errProviderKeys)
	assert.Contains(t, err.Error(),
		`prompt "draft" names provider "drafterr", which the pack does not declare in requires`)
}
