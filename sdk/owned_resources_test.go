package sdk

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
)

// ownTTS is an option building a counted TTS service (registerOnceFactories).
func ownTTS() Option {
	return WithTTSProvider(ProviderSpec{ID: "own-tts", Type: "oncetts", Model: "once-model"})
}

func ownClosed() int64 { return onceCounter("closed-tts").Load() }

func ownOpts(extra ...Option) []Option {
	return append([]Option{WithSkipSchemaValidation(), WithProvider(mock.NewProvider("own-agent", "m", false)),
		WithStateStore(statestore.NewMemoryStore())}, extra...)
}

// A fork shares what its parent's options built: the parent closing leaves
// it open for the fork, and the last of them to close closes it, once.
func TestFork_OptionBuiltResourcesCloseWithTheLastOwner(t *testing.T) {
	registerOnceFactories(t)
	for _, parentFirst := range []bool{true, false} {
		name := map[bool]string{true: "parent closes first", false: "fork closes first"}[parentFirst]
		t.Run(name, func(t *testing.T) {
			before := ownClosed()
			conv, err := Open(createTestPackFile(t, onceChatPack), "chat", ownOpts(ownTTS())...)
			require.NoError(t, err)
			fork, err := conv.Fork()
			require.NoError(t, err)
			first, last := conv, fork
			if !parentFirst {
				first, last = fork, conv
			}
			require.NoError(t, first.Close())
			assert.Zero(t, ownClosed()-before, "the other conversation still runs on it")
			_, err = last.Send(context.Background(), "still here")
			require.NoError(t, err, "the conversation left open still runs")
			require.NoError(t, last.Close())
			assert.Equal(t, int64(1), ownClosed()-before, "the last to close closes it once")
			require.NoError(t, first.Close())
			assert.Equal(t, int64(1), ownClosed()-before, "closing again closes nothing")
		})
	}
}

// Each state of a workflow is a conversation of its own, with what its
// options built: a transition closes the state left, and Close the last.
func TestWorkflow_EachStateClosesWhatItsOptionsBuilt(t *testing.T) {
	registerOnceFactories(t)
	before := ownClosed()
	wc, err := OpenWorkflow(createTestPackFile(t, onceWorkflowPack), ownOpts(ownTTS())...)
	require.NoError(t, err)
	_, err = wc.Transition("Go")
	require.NoError(t, err)
	assert.Equal(t, int64(1), ownClosed()-before, "the state left is closed")
	require.NoError(t, wc.Close())
	assert.Equal(t, int64(2), ownClosed()-before, "Close closes the state the workflow ended in")
}

// An open that is refused closes what its options built: no conversation
// exists to close it. ValidateOptions closes what it built to validate.
func TestRefusedOpen_ClosesWhatTheOptionsBuilt(t *testing.T) {
	registerOnceFactories(t)
	before := ownClosed()
	_, err := Open(filepath.Join(t.TempDir(), "missing.pack.json"), "chat", ownOpts(ownTTS())...)
	require.Error(t, err)
	assert.Equal(t, int64(1), ownClosed()-before, "a pack that does not load")

	_, err = Open(createTestPackFile(t, onceChatPack), "chat", ownOpts(ownTTS(), WithContextWindow(-1),
		WithAutoSummarize(mock.NewProvider("s", "m", false), 1, 1))...)
	require.Error(t, err)
	assert.Equal(t, int64(2), ownClosed()-before, "a constraint between options")

	_, err = Open(createTestPackFile(t, `{"name": "own", "version": "v1", "prompts": {"chat":
		{"system_template": "Hi.", "provider": "judge"}}}`), "chat", ownOpts(ownTTS())...)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `prompt "chat" names provider "judge", which the pack does not declare`)
	assert.Equal(t, int64(3), ownClosed()-before, "a prompt naming a provider the pack does not declare")

	require.NoError(t, ValidateOptions(ownTTS()))
	assert.Equal(t, int64(4), ownClosed()-before, "ValidateOptions")

	// A refusal once the conversation exists: a duplex open whose provider
	// cannot stream input. The host's own provider is the host's.
	llmBefore := onceCounter("closed-llm").Load()
	host := &closeCountingProvider{Provider: mock.NewProvider("own-host", "m", false)}
	_, err = OpenDuplex(createTestPackFile(t, onceChatPack), "chat", WithSkipSchemaValidation(), WithProvider(host),
		WithNamedProvider(ProviderSpec{ID: "own-named", Type: "oncellm", Model: "once-model"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not support duplex streaming")
	assert.Equal(t, int64(1), onceCounter("closed-llm").Load()-llmBefore, "the provider the options built")
	assert.Zero(t, host.closed, "the host's provider")
}

// closeCountingStore is a host's state store that counts its closes.
type closeCountingStore struct {
	*statestore.MemoryStore
	closed int
}

func (s *closeCountingStore) Close() error { s.closed++; return nil }

// A state store the host passes is the host's: no conversation closes it.
func TestClose_LeavesTheHostsStateStoreOpen(t *testing.T) {
	store := &closeCountingStore{MemoryStore: statestore.NewMemoryStore()}
	opts := []Option{WithSkipSchemaValidation(), WithProvider(mock.NewProvider("own-agent", "m", false)),
		WithStateStore(store), WithConversationID("own-host")}
	conv, err := Open(createTestPackFile(t, onceChatPack), "chat", opts...)
	require.NoError(t, err)
	_, err = conv.Send(context.Background(), "hi")
	require.NoError(t, err)
	require.NoError(t, conv.Close())
	resumed, err := Resume("own-host", createTestPackFile(t, onceChatPack), "chat", opts...)
	require.NoError(t, err)
	require.NoError(t, resumed.Close())
	wc, err := OpenWorkflow(createTestPackFile(t, onceWorkflowPack), opts...)
	require.NoError(t, err)
	require.NoError(t, wc.Close())
	assert.Zero(t, store.closed)
}

// A runtime config's redis state store is the conversation's: closing what
// opened it closes its client, so no connection stays open. A Resume that
// finds nothing closes the client it read with.
func TestClose_ClosesTheRuntimeConfigsRedisStateStore(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := writeRuntimeConfig(t, onceRuntimeHeader+"  state_store:\n    type: redis\n    redis:\n      address: "+
		mr.Addr()+"\n")
	chat, wf := createTestPackFile(t, onceChatPack), createTestPackFile(t, onceWorkflowPack)
	opts := []Option{WithSkipSchemaValidation(), WithProvider(mock.NewProvider("own-agent", "m", false)),
		WithRuntimeConfig(rc)}
	openNow := func() int { return mr.CurrentConnectionCount() }
	// allClosed reports whether every connection closed: the server sees a
	// client's close shortly after it.
	allClosed := func(what string) {
		t.Helper()
		assert.Eventually(t, func() bool { return openNow() == 0 }, 2*time.Second, 5*time.Millisecond,
			"%s left %d connections open", what, openNow())
	}

	conv, err := Open(chat, "chat", append(opts, WithConversationID("own-redis"))...)
	require.NoError(t, err)
	_, err = conv.Send(context.Background(), "hi")
	require.NoError(t, err)
	require.Positive(t, openNow(), "the conversation's store is connected")
	require.NoError(t, conv.Close())
	allClosed("Open")

	resumed, err := Resume("own-redis", chat, "chat", opts...)
	require.NoError(t, err)
	require.NoError(t, resumed.Close())
	allClosed("Resume")

	_, err = Resume("own-missing", chat, "chat", opts...)
	require.ErrorIs(t, err, ErrConversationNotFound)
	allClosed("a Resume that finds nothing")

	wc, err := OpenWorkflow(wf, append(opts, WithConversationID("own-wf"))...)
	require.NoError(t, err)
	_, err = wc.Transition("Go")
	require.NoError(t, err)
	_, err = wc.Send(context.Background(), "after the transition")
	require.NoError(t, err, "the entered state runs on the workflow's store")
	require.NoError(t, wc.Close())
	allClosed("OpenWorkflow")

	rwc, err := ResumeWorkflow("own-wf", wf, opts...)
	require.NoError(t, err)
	require.NoError(t, rwc.Close())
	allClosed("ResumeWorkflow")
}

// LoadTemplate reads its options without building a runtime config's state
// store: a file store's root is created by the conversation that uses it, not
// by loading the template.
func TestLoadTemplate_BuildsNoStateStore(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	rc := writeRuntimeConfig(t, onceRuntimeHeader+"  state_store:\n    type: file\n    file:\n      root: "+root+"\n")
	_, err := LoadTemplate(createTestPackFile(t, onceChatPack), WithSkipSchemaValidation(), WithRuntimeConfig(rc))
	require.NoError(t, err)
	_, err = os.Stat(root)
	assert.True(t, os.IsNotExist(err), "no store was built: %v", err)
}

// closeCountingProvider is a host's provider that counts its closes.
type closeCountingProvider struct {
	*mock.Provider
	closed int
}

func (p *closeCountingProvider) Close() error { p.closed++; return nil }
