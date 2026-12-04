package sdk

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/sandbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/selection"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/stt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tts"
)

// onceBuilt counts what the counting factories below built, by kind.
var onceBuilt sync.Map // kind → *atomic.Int64

func onceCounter(kind string) *atomic.Int64 {
	v, _ := onceBuilt.LoadOrStore(kind, &atomic.Int64{})
	return v.(*atomic.Int64)
}

// The counting factories' resources count their closes under "closed-" and
// their kind.
type (
	onceTTS       struct{ tts.Service }
	onceSTT       struct{ stt.Service }
	onceInference struct{ inference.Provider }
	onceRerank    struct{ providers.RerankProvider }
	onceSandbox   struct{ sandbox.Sandbox }
	onceEmbedder  struct{ *countingEmbedder }
	onceLLM       struct{ *mock.Provider }
)

func (onceTTS) Close() error       { onceCounter("closed-tts").Add(1); return nil }
func (onceSTT) Close() error       { onceCounter("closed-stt").Add(1); return nil }
func (onceInference) Close() error { onceCounter("closed-inference").Add(1); return nil }
func (onceRerank) Close() error    { onceCounter("closed-rerank").Add(1); return nil }
func (onceSandbox) Close() error   { onceCounter("closed-sandbox").Add(1); return nil }
func (onceEmbedder) Close() error  { onceCounter("closed-embedding").Add(1); return nil }
func (onceLLM) Close() error       { onceCounter("closed-llm").Add(1); return nil }

// onceSelector counts the Init calls it gets.
type onceSelector struct{ selection.Selector }

func (onceSelector) Init(selection.SelectorContext) error {
	onceCounter("selector-init").Add(1)
	return nil
}

const onceSandboxMode = "once_counting_sandbox"

var onceRegister sync.Once

// registerOnceFactories registers a counting factory for every kind of
// resource an option builds.
func registerOnceFactories(t *testing.T) {
	t.Helper()
	onceRegister.Do(func() {
		providers.RegisterProviderFactory("oncellm", func(spec providers.ProviderSpec) (providers.Provider, error) {
			onceCounter("llm").Add(1)
			return onceLLM{mock.NewProvider(spec.ID, "once-model", false)}, nil
		})
		tts.RegisterFactory("oncetts", func(base.CapabilitySpec) (tts.Service, error) {
			onceCounter("tts").Add(1)
			return onceTTS{}, nil
		})
		stt.RegisterFactory("oncestt", func(base.CapabilitySpec) (stt.Service, error) {
			onceCounter("stt").Add(1)
			return onceSTT{}, nil
		})
		inference.RegisterFactory("onceinf", func(base.CapabilitySpec) (inference.Provider, error) {
			onceCounter("inference").Add(1)
			return onceInference{}, nil
		})
		providers.RegisterEmbeddingProviderFactory("onceemb",
			func(providers.EmbeddingProviderSpec) (providers.EmbeddingProvider, error) {
				onceCounter("embedding").Add(1)
				return onceEmbedder{&countingEmbedder{}}, nil
			})
		providers.RegisterRerankProviderFactory("oncererank",
			func(providers.RerankProviderSpec) (providers.RerankProvider, error) {
				onceCounter("rerank").Add(1)
				return onceRerank{}, nil
			})
		require.NoError(t, sandbox.RegisterFactory(onceSandboxMode, func(string, map[string]any) (sandbox.Sandbox, error) {
			onceCounter("sandbox").Add(1)
			return onceSandbox{}, nil
		}))
	})
}

const onceRuntimeHeader = "apiVersion: promptkit.altairalabs.ai/v1alpha1\nkind: RuntimeConfig\n" +
	"metadata:\n  name: once\nspec:\n"

// onceOption is an option that builds a resource each time it is applied,
// and the counter kind that counts it.
type onceOption struct {
	name string
	kind string
	opts func(t *testing.T) []Option
}

func onceOptions() []onceOption {
	spec := func(typ string) ProviderSpec { return ProviderSpec{ID: "once-" + typ, Type: typ, Model: "once-model"} }
	one := func(o Option) func(*testing.T) []Option { return func(*testing.T) []Option { return []Option{o} } }
	return []onceOption{
		{"WithNamedProvider", "llm", one(WithNamedProvider(spec("oncellm")))},
		{"WithLLMProvider", "llm", one(WithLLMProvider(spec("oncellm")))},
		{"WithImageProvider", "llm", one(WithImageProvider(spec("oncellm")))},
		{"WithTTSProvider", "tts", one(WithTTSProvider(spec("oncetts")))},
		{"WithSTTProvider", "stt", one(WithSTTProvider(spec("oncestt")))},
		{"WithEmbeddingProvider", "embedding", func(*testing.T) []Option {
			return []Option{WithEmbeddingProvider(spec("onceemb")), WithContextWindow(1000)}
		}},
		{"WithRerankProvider", "rerank", one(WithRerankProvider(spec("oncererank")))},
		{"WithInferenceProvider", "inference", one(WithInferenceProvider(spec("onceinf")))},
		{"WithRuntimeConfig provider", "llm", func(t *testing.T) []Option {
			return []Option{WithRuntimeConfig(writeRuntimeConfig(t, onceRuntimeHeader+
				"  providers:\n    - id: once-rc\n      type: oncellm\n      model: once-model\n      role: llm\n"))}
		}},
		{"WithProviderFile", "llm", func(t *testing.T) []Option {
			path := filepath.Join(t.TempDir(), "once.provider.yaml")
			require.NoError(t, os.WriteFile(path, []byte("apiVersion: promptkit.altairalabs.ai/v1alpha1\n"+
				"kind: Provider\nmetadata:\n  name: once\nspec:\n  id: once-file\n  type: oncellm\n  model: once-model\n"),
				0o600))
			return []Option{WithProviderFile(path)}
		}},
		{"WithRuntimeConfig sandbox", "sandbox", func(t *testing.T) []Option {
			return []Option{WithRuntimeConfig(writeRuntimeConfig(t, onceRuntimeHeader+
				"  sandboxes:\n    box:\n      mode: "+onceSandboxMode+"\n"))}
		}},
		{"WithRuntimeConfig selector init", "selector-init", func(t *testing.T) []Option {
			return []Option{WithSelector("once", onceSelector{}),
				WithRuntimeConfig(writeRuntimeConfig(t, onceRuntimeHeader+"  selectors:\n    once: null\n  tool_selector: once\n"))}
		}},
	}
}

const onceChatPack = `{"name": "once", "version": "v1",
	"prompts": {"chat": {"system_template": "You are a helpful assistant."}}}`

const onceCompositionPack = `{"name": "once-flow", "version": "v1",
	"prompts": {"main": {"system_template": "You are a helpful assistant."}},
	"compositions": {"flow": {"version": 1, "output": "s",
		"steps": [{"id": "s", "kind": "prompt", "prompt_task": "main", "input": "${input}"}]}}}`

const onceWorkflowPack = `{"name": "once-wf", "version": "v1",
	"prompts": {"start": {"system_template": "Start."}, "next": {"system_template": "Next."}},
	"workflow": {"version": 1, "entry": "start", "states": {
		"start": {"prompt_task": "start", "on_event": {"Go": "next"}},
		"next": {"prompt_task": "next", "terminal": true}}}}`

const onceAgentsPack = `{"name": "once-agents", "version": "v1",
	"prompts": {"lead": {"system_template": "You lead."}, "helper": {"system_template": "You help."}},
	"agents": {"entry": "lead", "members": {"lead": {}, "helper": {}}}}`

// onceEntry opens a conversation (or a session of them) through one entry
// point with opts, and says how many conversations it opened.
type onceEntry struct {
	name  string
	convs int64
	open  func(t *testing.T, opts []Option) func() error
}

func onceBase(store statestore.Store) []Option {
	return []Option{WithSkipSchemaValidation(), WithProvider(mock.NewProvider("once-agent", "m", false)),
		WithStateStore(store)}
}

// onceSaved persists a conversation id in store with one exchange.
func onceSaved(t *testing.T, path, id string, store statestore.Store) {
	t.Helper()
	conv, err := Open(path, "chat", append(onceBase(store), WithConversationID(id))...)
	require.NoError(t, err)
	_, err = conv.Send(context.Background(), "hi")
	require.NoError(t, err)
	require.NoError(t, conv.Close())
}

func onceEntries() []onceEntry {
	ingest := WithIngestion(IngestionFunc(func(b *stage.PipelineBuilder) (string, error) {
		b.AddStage(newTurnEmitterStage("once_turns"))
		return "once_turns", nil
	}))
	return []onceEntry{
		{"Open", 1, func(t *testing.T, opts []Option) func() error {
			conv, err := Open(createTestPackFile(t, onceChatPack), "chat", opts...)
			require.NoError(t, err)
			return conv.Close
		}},
		{"Resume", 1, func(t *testing.T, opts []Option) func() error {
			conv, err := Resume("once-resume", createTestPackFile(t, onceChatPack), "chat", opts...)
			require.NoError(t, err)
			return conv.Close
		}},
		{"ResumeDuplex", 1, func(t *testing.T, opts []Option) func() error {
			conv, err := ResumeDuplex("once-resume", createTestPackFile(t, onceChatPack), "chat",
				append(opts, ingest)...)
			require.NoError(t, err)
			return conv.Close
		}},
		{"OpenComposition", 1, func(t *testing.T, opts []Option) func() error {
			conv, err := OpenComposition(createTestPackFile(t, onceCompositionPack), "flow", opts...)
			require.NoError(t, err)
			return conv.Close
		}},
		{"OpenWorkflow", 1, func(t *testing.T, opts []Option) func() error {
			wc, err := OpenWorkflow(createTestPackFile(t, onceWorkflowPack), opts...)
			require.NoError(t, err)
			return wc.Close
		}},
		{"ResumeWorkflow", 1, func(t *testing.T, opts []Option) func() error {
			wc, err := ResumeWorkflow("once-wf", createTestPackFile(t, onceWorkflowPack), opts...)
			require.NoError(t, err)
			return wc.Close
		}},
		{"OpenMultiAgent", 2, func(t *testing.T, opts []Option) func() error {
			sess, err := OpenMultiAgent(createTestPackFile(t, onceAgentsPack), opts...)
			require.NoError(t, err)
			return func() error { sess.Close(); return nil }
		}},
	}
}

// An option that builds a resource (a provider, a sandbox) builds it once for
// each conversation an entry point opens: Resume, ResumeDuplex,
// OpenComposition, OpenWorkflow, ResumeWorkflow and OpenMultiAgent read what
// they need before the open without building a second one that nothing uses
// or closes. A selector is initialized once for each conversation too. Closing
// what the entry point opened closes each resource built once.
func TestOptions_BuildOnceForEachConversationAnEntryPointOpens(t *testing.T) {
	registerOnceFactories(t)
	for _, entry := range onceEntries() {
		for _, opt := range onceOptions() {
			t.Run(entry.name+"/"+opt.name, func(t *testing.T) {
				store := statestore.NewMemoryStore()
				onceSaved(t, createTestPackFile(t, onceChatPack), "once-resume", store)
				wfSetup, err := OpenWorkflow(createTestPackFile(t, onceWorkflowPack),
					append(onceBase(store), WithConversationID("once-wf"))...)
				require.NoError(t, err)
				_, err = wfSetup.Transition("Go")
				require.NoError(t, err)
				require.NoError(t, wfSetup.Close())

				counter, closed := onceCounter(opt.kind), onceCounter("closed-"+opt.kind)
				before, closedBefore := counter.Load(), closed.Load()
				closeFn := entry.open(t, append(onceBase(store), opt.opts(t)...))
				built := counter.Load() - before
				assert.Zero(t, closed.Load()-closedBefore, "nothing is closed while it is open")
				require.NoError(t, closeFn())
				assert.Equal(t, entry.convs, built, "built once for each conversation opened")
				if opt.kind != "selector-init" {
					assert.Equal(t, built, closed.Load()-closedBefore, "closing closes each resource once")
				}
			})
		}
	}
}

// A runtime config's state store is built once for a resumed conversation:
// Resume reads the conversation from a store, and the options it opens the
// conversation with name that store, however often they are applied, so the
// conversation runs on it rather than on a second client of its own. The
// resumed conversation holds its history.
func TestResume_RuntimeConfigStateStoreIsTheStoreTheConversationUses(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := writeRuntimeConfig(t, onceRuntimeHeader+"  state_store:\n    type: redis\n    redis:\n      address: "+
		mr.Addr()+"\n")
	path := createTestPackFile(t, onceChatPack)
	opts := []Option{WithSkipSchemaValidation(), WithProvider(mock.NewProvider("once-agent", "m", false)),
		WithRuntimeConfig(rc)}

	conv, err := Open(path, "chat", append(opts, WithConversationID("once-redis"))...)
	require.NoError(t, err)
	_, err = conv.Send(context.Background(), "remember me")
	require.NoError(t, err)
	require.NoError(t, conv.Close())

	var stores []statestore.Store
	captureOpen := func(_ context.Context, path, prompt string, opts ...Option) (*Conversation, error) {
		for range 2 {
			cfg, err := peekOptions(opts)
			require.NoError(t, err)
			stores = append(stores, cfg.stateStore)
		}
		return Open(path, prompt, opts...)
	}
	resumed, err := resumeWith(context.Background(), captureOpen, "once-redis", path, "chat", opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resumed.Close() })
	require.Len(t, stores, 2)
	assert.NotNil(t, stores[0])
	assert.Same(t, stores[0], stores[1], "the open's options name the store Resume read")
	assert.Same(t, stores[0], resumed.config.stateStore, "the conversation runs on that store")

	var texts []string
	for _, m := range resumed.Messages(context.Background()) {
		texts = append(texts, m.Role+":"+m.GetContent())
	}
	require.NotEmpty(t, texts)
	assert.Equal(t, "user:remember me", texts[0], "the resumed conversation holds its history")
}

// A workflow on a runtime config's memory state store runs every state on that
// one store, as on a store given with WithStateStore: the state a transition
// enters holds the conversation so far. Each state's open used to build a new,
// empty store from the runtime config.
func TestOpenWorkflow_RuntimeConfigStateStoreSpansTheStates(t *testing.T) {
	rc := writeRuntimeConfig(t, onceRuntimeHeader+"  state_store:\n    type: memory\n")
	for name, store := range map[string]Option{
		"runtime config": WithRuntimeConfig(rc), "WithStateStore": WithStateStore(statestore.NewMemoryStore()),
	} {
		t.Run(name, func(t *testing.T) {
			wc, err := OpenWorkflow(createTestPackFile(t, onceWorkflowPack), WithSkipSchemaValidation(),
				WithProvider(mock.NewProvider("once-agent", "m", false)), store, WithConversationID("once-wf-rc"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = wc.Close() })
			_, err = wc.Send(context.Background(), "hello")
			require.NoError(t, err)
			_, err = wc.Transition("Go")
			require.NoError(t, err)
			var got []string
			for _, m := range wc.ActiveConversation().Messages(context.Background()) {
				got = append(got, m.Role+":"+m.GetContent())
			}
			assert.Equal(t, []string{"user:hello", "assistant:Mock response from once-agent model m"}, got,
				"the entered state holds the conversation so far")
		})
	}
}

// A resumed workflow runs every state on the store it was read from: the
// options each state's conversation is opened with name that store, however
// often they are applied, rather than a runtime config building another.
func TestResumeWorkflow_RuntimeConfigStateStoreSpansTheStates(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := writeRuntimeConfig(t, onceRuntimeHeader+"  state_store:\n    type: redis\n    redis:\n      address: "+
		mr.Addr()+"\n")
	path := createTestPackFile(t, onceWorkflowPack)
	opts := []Option{WithSkipSchemaValidation(), WithProvider(mock.NewProvider("once-agent", "m", false)),
		WithRuntimeConfig(rc)}
	first, err := OpenWorkflow(path, append(opts, WithConversationID("once-wf-redis"))...)
	require.NoError(t, err)
	_, err = first.Transition("Go")
	require.NoError(t, err)
	require.NoError(t, first.Close())

	wc, err := ResumeWorkflow("once-wf-redis", path, opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	require.Equal(t, "next", wc.CurrentState())
	var stores []statestore.Store
	for range 2 {
		cfg, err := peekOptions(wc.opts)
		require.NoError(t, err)
		stores = append(stores, cfg.stateStore)
	}
	assert.NotNil(t, wc.stateStore)
	assert.Same(t, wc.stateStore, stores[0], "a state's options name the store the workflow was read from")
	assert.Same(t, wc.stateStore, stores[1], "every time they are applied")
	assert.Same(t, wc.stateStore, wc.ActiveConversation().config.stateStore, "the state's conversation runs on it")
}
