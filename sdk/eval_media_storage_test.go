package sdk

import (
	"context"
	"encoding/base64"
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/guardrails"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage/local"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// storedMediaEvalHandler reads ref through each evaluation's media storage
// and records what it read.
type storedMediaEvalHandler struct {
	ref  storage.Reference
	mu   sync.Mutex
	read []string
}

func (h *storedMediaEvalHandler) Type() string { return "turn_align_stub" }

func (h *storedMediaEvalHandler) Eval(
	ctx context.Context, evalCtx *evals.EvalContext, _ map[string]any,
) (*evals.EvalResult, error) {
	got := "no media storage"
	if evalCtx.MediaStorage != nil {
		media, err := evalCtx.MediaStorage.RetrieveMedia(ctx, h.ref)
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(*media.FilePath)
		if err != nil {
			return nil, err
		}
		got = string(data)
	}
	h.mu.Lock()
	h.read = append(h.read, got)
	h.mu.Unlock()
	score := 1.0
	return &evals.EvalResult{Score: &score}, nil
}

func (h *storedMediaEvalHandler) reads() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.read...)
}

// storeEvalMedia stores body in a new local FileStore and returns the store
// and the reference.
func storeEvalMedia(t *testing.T, body string) (*local.FileStore, storage.Reference) {
	t.Helper()
	store, err := local.NewFileStore(local.FileStoreConfig{
		BaseDir: t.TempDir(), Organization: storage.OrganizationByRun,
	})
	require.NoError(t, err)
	data := base64.StdEncoding.EncodeToString([]byte(body))
	ref, err := store.StoreMedia(context.Background(),
		&types.MediaContent{Data: &data, MIMEType: "audio/wav"},
		&storage.MediaMetadata{RunID: "run-1", MIMEType: "audio/wav"})
	require.NoError(t, err)
	return store, ref
}

// A conversation's evals read stored media through the media storage
// WithMediaStorage set.
func TestEvalMediaStorage_ConversationEvalsReadThroughWithMediaStorage(t *testing.T) {
	store, ref := storeEvalMedia(t, "caller audio")
	handler := &storedMediaEvalHandler{ref: ref}
	registry := evals.NewEvalTypeRegistry()
	registry.Register(handler)
	conv, err := Open(createTestPackFile(t, turnAlignPackJSON), "default",
		WithProvider(mock.NewProvider("mock", "mock-model", false)),
		WithSkipSchemaValidation(), WithEvalRegistry(registry), WithMediaStorage(store))
	require.NoError(t, err)

	_, err = conv.Send(context.Background(), "hello")
	require.NoError(t, err)
	require.NoError(t, conv.Close())

	reads := handler.reads()
	require.NotEmpty(t, reads)
	for _, r := range reads {
		assert.Equal(t, "caller audio", r)
	}
}

// Evaluate hands its handlers EvaluateOpts.MediaStorage.
func TestEvalMediaStorage_EvaluateHandsHandlersTheMediaStorage(t *testing.T) {
	store, ref := storeEvalMedia(t, "stored audio")
	handler := &storedMediaEvalHandler{ref: ref}
	registry := evals.NewEmptyEvalTypeRegistry()
	registry.Register(handler)

	_, err := Evaluate(context.Background(), EvaluateOpts{
		EvalDefs:     []evals.EvalDef{{ID: "e1", Type: "turn_align_stub", Trigger: evals.TriggerEveryTurn}},
		Messages:     []types.Message{types.NewUserMessage("hi"), types.NewAssistantMessage("hello")},
		Registry:     registry,
		MediaStorage: store,
	})
	require.NoError(t, err)

	assert.Equal(t, []string{"stored audio"}, handler.reads())
}

// storedMediaGuardHandler is storedMediaEvalHandler under its own type name,
// for use as a guardrail.
type storedMediaGuardHandler struct {
	storedMediaEvalHandler
}

func (h *storedMediaGuardHandler) Type() string { return "stored_media_guard" }

// storedMediaGuardPackJSON declares the stored_media_guard handler as a prompt
// validator.
const storedMediaGuardPackJSON = `{
  "id": "stored-media-guard-pack",
  "version": "1.0.0",
  "prompts": {
    "default": {
      "id": "default", "name": "Default", "version": "1.0.0",
      "system_template": "You are helpful.",
      "validators": [{"type": "stored_media_guard", "enabled": true, "params": {"direction": "output"}}]
    }
  }
}`

// A conversation's guardrails read stored media through the media storage
// WithMediaStorage set: one the pack declares as a validator and one the host
// declares with WithGuardrail.
func TestEvalMediaStorage_GuardrailsReadThroughWithMediaStorage(t *testing.T) {
	cases := map[string]struct {
		pack string
		opt  func() Option
	}{
		"pack validator": {pack: storedMediaGuardPackJSON, opt: func() Option { return WithSkipSchemaValidation() }},
		"WithGuardrail": {pack: turnAlignPackJSON, opt: func() Option {
			return WithGuardrail(guardrails.Output("stored_media_guard", nil))
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			store, ref := storeEvalMedia(t, "reply image")
			handler := &storedMediaGuardHandler{storedMediaEvalHandler{ref: ref}}
			registry := evals.NewEvalTypeRegistry()
			registry.Register(handler)
			registry.Register(&alwaysPassEvalHandler{})
			conv, err := Open(createTestPackFile(t, c.pack), "default",
				WithProvider(mock.NewProvider("mock", "mock-model", false)),
				WithSkipSchemaValidation(), WithEvalRegistry(registry), WithMediaStorage(store), c.opt())
			require.NoError(t, err)
			defer conv.Close()

			_, err = conv.Send(context.Background(), "hello")
			require.NoError(t, err)

			assert.Equal(t, []string{"reply image"}, handler.reads())
		})
	}
}

// evalOriginHandler records the session and conversation each evaluation was
// made in.
type evalOriginHandler struct {
	mu   sync.Mutex
	seen [][2]string
}

func (h *evalOriginHandler) Type() string { return "turn_align_stub" }

func (h *evalOriginHandler) Eval(
	_ context.Context, evalCtx *evals.EvalContext, _ map[string]any,
) (*evals.EvalResult, error) {
	h.mu.Lock()
	h.seen = append(h.seen, [2]string{evalCtx.SessionID, evalCtx.ConversationID})
	h.mu.Unlock()
	score := 1.0
	return &evals.EvalResult{Score: &score}, nil
}

// A conversation's evals are made in the conversation, as its tool calls are:
// its ID is their session and conversation, so a tool_exec eval files mock
// outputs where the conversation's own calls do.
func TestEvalMediaStorage_ConversationEvalsCarryTheConversationsID(t *testing.T) {
	handler := &evalOriginHandler{}
	registry := evals.NewEvalTypeRegistry()
	registry.Register(handler)
	conv, err := Open(createTestPackFile(t, turnAlignPackJSON), "default",
		WithProvider(mock.NewProvider("mock", "mock-model", false)),
		WithSkipSchemaValidation(), WithEvalRegistry(registry))
	require.NoError(t, err)

	_, err = conv.Send(context.Background(), "hello")
	require.NoError(t, err)
	require.NoError(t, conv.Close())

	handler.mu.Lock()
	defer handler.mu.Unlock()
	require.NotEmpty(t, handler.seen)
	for _, s := range handler.seen {
		assert.Equal(t, [2]string{conv.ID(), conv.ID()}, s)
	}
}
