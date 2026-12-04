package sdk

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/sandbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
)

// sandboxOptionTestBox is a sandbox a test factory makes, named by it.
type sandboxOptionTestBox struct{ name string }

func (b *sandboxOptionTestBox) Name() string { return b.name }
func (b *sandboxOptionTestBox) Spawn(context.Context, sandbox.Request) (sandbox.Response, error) {
	return sandbox.Response{}, nil
}

// A WithSandboxFactory option registers its factory once, however many times
// the entry point applies it: Resume applies the options to find the state
// store and again to open the conversation, and a second Open with the same
// options applies them again. A different factory for a mode already
// registered is still refused.
func TestWithSandboxFactory_AnOptionRegistersItsFactoryOnce(t *testing.T) {
	const mode = "sdk_test_sandbox_option_once"
	factory := func(name string, _ map[string]any) (sandbox.Sandbox, error) {
		return &sandboxOptionTestBox{name: "first:" + name}, nil
	}
	store := statestore.NewMemoryStore()
	opts := []Option{
		WithProvider(mock.NewProvider("mock", "mock-model", false)),
		WithSkipSchemaValidation(),
		WithStateStore(store),
		WithSandboxFactory(mode, factory),
	}
	pack := createTestPackFile(t, convChatPack)

	conv, err := Open(pack, "chat", append(opts, WithConversationID("sandboxed"))...)
	require.NoError(t, err)
	_, err = conv.Send(context.Background(), "hello")
	require.NoError(t, err)
	require.NoError(t, conv.Close())

	resumed, err := Resume("sandboxed", pack, "chat", opts...)
	require.NoError(t, err, "Resume applies the options twice; the factory option registers once")
	t.Cleanup(func() { _ = resumed.Close() })

	registered, err := sandbox.LookupFactory(mode)
	require.NoError(t, err)
	box, err := registered("box", nil)
	require.NoError(t, err)
	assert.Equal(t, "first:box", box.Name(), "the mode runs the option's factory")

	_, err = Open(pack, "chat", WithProvider(mock.NewProvider("mock", "mock-model", false)),
		WithSkipSchemaValidation(),
		WithSandboxFactory(mode, func(string, map[string]any) (sandbox.Sandbox, error) {
			return &sandboxOptionTestBox{name: "second"}, nil
		}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), `sandbox: mode "sdk_test_sandbox_option_once" is already registered`,
		"another factory for a registered mode is refused")
}
