package sdk

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// The input group of the feature × entry-point matrix: what the caller puts
// into a turn — per-send options (client tools, JSON input, history, message
// metadata, media), the media settings that shape how that media reaches the
// model, and the conversation-level settings that change the round's input
// (Clear, RuntimeConfig, streamed reasoning).

// --- shared helpers ----------------------------------------------------------

// mxInPerEnv keeps a value per cell, keyed by the cell's env.
type mxInPerEnv[T any] struct {
	mu sync.Mutex
	m  map[*mxEnv]*T
}

func (p *mxInPerEnv[T]) get(env *mxEnv) *T {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[*mxEnv]*T{}
	}
	if v, ok := p.m[env]; ok {
		return v
	}
	v := new(T)
	p.m[env] = v
	return v
}

// mxInWrapAgent replaces the cell's agent provider, which the entry point set
// with WithProvider before the feature's options, with wrap's result.
func mxInWrapAgent(wrap func(p providers.Provider) providers.Provider) Option {
	return func(c *config) error {
		agent := c.getAgentProvider()
		if agent == nil {
			return fmt.Errorf("matrix: no agent provider to wrap")
		}
		c.providers.Register(wrap(agent))
		return nil
	}
}

// mxInTexts are messages as "role: text".
func mxInTexts(msgs []types.Message) []string {
	out := make([]string, 0, len(msgs))
	for i := range msgs {
		out = append(out, msgs[i].Role+": "+msgs[i].GetContent())
	}
	return out
}

// mxInUser is the round's user message whose text is "ada": the input of the
// turn under test.
func mxInUser(t *testing.T, r mxRound) types.Message {
	t.Helper()
	for _, m := range r.messages {
		if m.Role == "user" && strings.HasPrefix(m.GetContent(), "ada") {
			return m
		}
	}
	require.Failf(t, "no user input", "the round carries no user message \"ada\": %v", mxInTexts(r.messages))
	return types.Message{}
}

// Why a composition step cannot apply an input feature, by cause.
const (
	mxInStepMedia = "a composition's input is its user message's text: CompositionStage.Process reads the " +
		"message's Content bytes as the input JSON (runtime/pipeline/stage/stages_composition.go:97-99, " +
		"compositionInput :183-), and a step's input is the text its input expression renders, so no media " +
		"part reaches a step's round"
	mxInStepHistory = "a composition step's messages are its input only: the composition stage takes the first " +
		"non-history message as the input and forwards the history around it (CompositionStage.Process, " +
		"runtime/pipeline/stage/stages_composition.go:97-102), so a step's round is never sent the history"
	mxInStepTools = "a composition step offers only the names its tools list holds that its prompt's tools list " +
		"selects (CompositionExecutorDeps.ToolCatalog doc, runtime/pipeline/stage/composition_executor.go:164-172); " +
		"a client tool the turn adds is named by neither"
)

// --- media: what the provider loads ------------------------------------------

// mxInPart is one part of the turn's input as the provider can load it.
type mxInPart struct {
	Type, MIME, Detail string
	// Body is the part's text, or the media's bytes as the provider's
	// MediaLoader loads them, or "error: ..." when it cannot.
	Body string
	// URL is a URL part's URL (its body is loaded only when the feature
	// fetches URLs).
	URL string
	// Caption is a media part's caption.
	Caption string
}

// mxInLoaded is what a cell's provider loaded, per model call.
type mxInLoaded struct {
	mu sync.Mutex
	// fetchURLs makes the provider fetch URL media, not just record it.
	fetchURLs bool
	calls     [][]mxInPart
}

func (l *mxInLoaded) add(parts []mxInPart) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, parts)
}

func (l *mxInLoaded) all() [][]mxInPart {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([][]mxInPart(nil), l.calls...)
}

var mxInLoads mxInPerEnv[mxInLoaded]

// mxInMediaProvider is the cell's provider as a real provider resolves media:
// on each call it loads the turn's input media through a MediaLoader carrying
// the media settings the conversation gave it (WithMediaStorage,
// WithUnsafePrivateNetworkMedia; providers.MediaScoped), then plays the round.
type mxInMediaProvider struct {
	*mxProvider
	base providers.BaseProvider
	seen *mxInLoaded
}

// WithMediaSettings is how a conversation gives a provider its media settings
// (applyMediaSettingsToPool).
func (p *mxInMediaProvider) WithMediaSettings(m providers.MediaSettings) providers.Provider {
	cp := *p
	cp.base = p.base.WithMedia(m)
	return &cp
}

func (p *mxInMediaProvider) note(ctx context.Context, req *providers.PredictionRequest) {
	var input *types.Message
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "user" {
			input = &req.Messages[i]
			break
		}
	}
	var parts []mxInPart
	if input != nil {
		loader := p.base.MediaLoader()
		for _, part := range input.Parts {
			parts = append(parts, p.load(ctx, loader, part))
		}
	}
	p.seen.add(parts)
}

func (p *mxInMediaProvider) load(ctx context.Context, loader *providers.MediaLoader, part types.ContentPart) mxInPart {
	out := mxInPart{Type: part.Type}
	if part.Media == nil {
		if part.Text != nil {
			out.Body = *part.Text
		}
		return out
	}
	m := part.Media
	out.MIME = m.MIMEType
	if m.Detail != nil {
		out.Detail = *m.Detail
	}
	if m.Caption != nil {
		out.Caption = *m.Caption
	}
	if m.URL != nil {
		out.URL = *m.URL
		p.seen.mu.Lock()
		fetch := p.seen.fetchURLs
		p.seen.mu.Unlock()
		if !fetch {
			return out
		}
	}
	b64, err := loader.GetBase64Data(ctx, m)
	if err != nil {
		out.Body = "error: " + err.Error()
		return out
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		out.Body = "error: " + err.Error()
		return out
	}
	out.Body = string(raw)
	return out
}

func (p *mxInMediaProvider) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, offered providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.note(ctx, &req)
	return p.mxProvider.PredictWithTools(ctx, req, offered, choice)
}

func (p *mxInMediaProvider) Predict(ctx context.Context, req providers.PredictionRequest) (providers.PredictionResponse, error) {
	resp, _, err := p.PredictWithTools(ctx, req, nil, "")
	return resp, err
}

func (p *mxInMediaProvider) PredictStreamWithTools(
	ctx context.Context, req providers.PredictionRequest, offered providers.ProviderTools, choice string,
) (<-chan providers.StreamChunk, error) {
	p.note(ctx, &req)
	return p.mxProvider.PredictStreamWithTools(ctx, req, offered, choice)
}

func (p *mxInMediaProvider) PredictStream(
	ctx context.Context, req providers.PredictionRequest,
) (<-chan providers.StreamChunk, error) {
	return p.PredictStreamWithTools(ctx, req, nil, "")
}

// mxInMediaOpts wraps the cell's provider in an mxInMediaProvider.
func mxInMediaOpts(env *mxEnv, extra ...Option) []Option {
	seen := mxInLoads.get(env)
	wrap := mxInWrapAgent(func(p providers.Provider) providers.Provider {
		if agent, ok := p.(*mxProvider); ok {
			return &mxInMediaProvider{mxProvider: agent, seen: seen}
		}
		return p
	})
	return append([]Option{wrap}, extra...)
}

// mxInLoadedInput is the turn's input as the provider loaded it on the round
// under test.
func mxInLoadedInput(t *testing.T, obs *mxObs) []mxInPart {
	t.Helper()
	calls := mxInLoads.get(obs.env).all()
	require.Greater(t, len(calls), obs.target, "the provider was called for the round under test")
	return calls[obs.target]
}

// mxInPNG is a w×h PNG.
func mxInPNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := range w {
		for y := range h {
			img.Set(x, y, color.RGBA{R: uint8(x * 4), G: uint8(y * 4), B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// mxInFile writes body to a file named name in a temp dir and returns its path.
func mxInFile(t *testing.T, name string, body []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, body, 0o600))
	return path
}

// Media bodies, one per send option, so each part is told apart by its bytes.
var (
	mxInImg     = mxInPNG(4, 2)
	mxInImgFile = mxInPNG(6, 3)
	mxInAudio   = []byte("mx-audio-data")
	mxInAudioF  = []byte("mx-audio-file")
	mxInVideo   = []byte("mx-video-data")
	mxInVideoF  = []byte("mx-video-file")
	mxInDoc     = []byte("%PDF-mx-doc-data")
	mxInDocF    = []byte("%PDF-mx-doc-file")
	mxInHigh    = "high"
)

// Each media send option adds its part to the turn's input, and the provider
// loads exactly the bytes the caller attached: inline data, a file, a URL
// (left to the provider to fetch), and the legacy WithFile text part.
var _ = mxRegister(&mxFeature{
	name: "media send options reach the round",
	opts: func(_ *testing.T, env *mxEnv) []Option { return mxInMediaOpts(env) },
	sendOpts: func(t *testing.T, _ *mxEnv) []SendOption {
		return []SendOption{
			WithImageData(mxInImg, "image/png", &mxInHigh),
			WithImageFile(mxInFile(t, "pic.png", mxInImgFile)),
			WithImageURL("https://example.com/mx.png"),
			WithAudioData(mxInAudio, "audio/wav"),
			WithAudioFile(mxInFile(t, "clip.mp3", mxInAudioF)),
			WithVideoData(mxInVideo, "video/webm"),
			WithVideoFile(mxInFile(t, "clip.mp4", mxInVideoF)),
			WithDocumentData(mxInDoc, "application/pdf"),
			WithDocumentFile(mxInFile(t, "doc.pdf", mxInDocF)),
			WithFile("notes.txt", []byte("mx notes")),
		}
	},
	check: func(t *testing.T, obs *mxObs) {
		want := []mxInPart{
			{Type: "text", Body: "ada"},
			{Type: "image", MIME: "image/png", Detail: "high", Body: string(mxInImg)},
			{Type: "image", MIME: "image/png", Body: string(mxInImgFile)},
			{Type: "image", MIME: "image/png", URL: "https://example.com/mx.png"},
			{Type: "audio", MIME: "audio/wav", Body: string(mxInAudio)},
			{Type: "audio", MIME: "audio/mpeg", Body: string(mxInAudioF)},
			{Type: "video", MIME: "video/webm", Body: string(mxInVideo)},
			{Type: "video", MIME: "video/mp4", Body: string(mxInVideoF)},
			{Type: "document", MIME: "application/pdf", Body: string(mxInDoc)},
			{Type: "document", MIME: "application/pdf", Body: string(mxInDocF)},
			{Type: "text", Body: "[File: notes.txt]\nmx notes"},
		}
		assert.Equal(t, want, mxInLoadedInput(t, obs), "the provider loads each attached part")
	},
	notApplicable: map[string]string{"kind:composition": mxInStepMedia},
})

// --- media by storage reference ---------------------------------------------

// mxInStore is an in-memory MediaStorageService.
type mxInStore struct {
	mu    sync.Mutex
	media map[string]*types.MediaContent
}

func (s *mxInStore) put(ref string, body []byte, mime string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.media == nil {
		s.media = map[string]*types.MediaContent{}
	}
	data := base64.StdEncoding.EncodeToString(body)
	s.media[ref] = &types.MediaContent{Data: &data, MIMEType: mime}
	return ref
}

func (s *mxInStore) StoreMedia(
	_ context.Context, content *types.MediaContent, _ *storage.MediaMetadata,
) (storage.Reference, error) {
	return "", fmt.Errorf("mxInStore: StoreMedia not supported (%s)", content.MIMEType)
}

func (s *mxInStore) RetrieveMedia(_ context.Context, ref storage.Reference) (*types.MediaContent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.media[string(ref)]
	if !ok {
		return nil, fmt.Errorf("mxInStore: no media %q", ref)
	}
	cp := *m
	return &cp, nil
}

func (s *mxInStore) DeleteMedia(context.Context, storage.Reference) error { return nil }

func (s *mxInStore) GetURL(_ context.Context, ref storage.Reference, _ time.Duration) (string, error) {
	return "mxstore://" + string(ref), nil
}

var mxInStores mxInPerEnv[mxInStore]

// Each storage-reference send option adds its part, and the provider resolves
// the reference through the conversation's WithMediaStorage to the stored
// bytes; WithFileStorageRef's name is the part's caption.
var _ = mxRegister(&mxFeature{
	name: "storage reference send options resolve through WithMediaStorage",
	opts: func(_ *testing.T, env *mxEnv) []Option {
		return mxInMediaOpts(env, WithMediaStorage(mxInStores.get(env)))
	},
	sendOpts: func(_ *testing.T, env *mxEnv) []SendOption {
		s := mxInStores.get(env)
		return []SendOption{
			WithImageStorageRef(s.put("ref-img", mxInImg, "image/png"), "image/png", &mxInHigh),
			WithAudioStorageRef(s.put("ref-aud", mxInAudio, "audio/wav"), "audio/wav"),
			WithVideoStorageRef(s.put("ref-vid", mxInVideo, "video/mp4"), "video/mp4"),
			WithFileStorageRef("report.pdf", s.put("ref-doc", mxInDoc, "application/pdf"), "application/pdf"),
		}
	},
	check: func(t *testing.T, obs *mxObs) {
		want := []mxInPart{
			{Type: "text", Body: "ada"},
			{Type: "image", MIME: "image/png", Detail: "high", Body: string(mxInImg)},
			{Type: "audio", MIME: "audio/wav", Body: string(mxInAudio)},
			{Type: "video", MIME: "video/mp4", Body: string(mxInVideo)},
			{Type: "document", MIME: "application/pdf", Caption: "report.pdf", Body: string(mxInDoc)},
		}
		assert.Equal(t, want, mxInLoadedInput(t, obs), "the provider resolves each reference to the stored media")
	},
	notApplicable: map[string]string{"kind:composition": mxInStepMedia},
})

// --- media by URL on a private network ---------------------------------------

// mxInServeImage serves mxInImg on a loopback (private) address and returns
// its URL.
func mxInServeImage(t *testing.T) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(mxInImg)
	}))
	t.Cleanup(ts.Close)
	return ts.URL + "/mx.png"
}

var mxInURLs mxInPerEnv[string]

// mxInPrivateURLFeature sends an image by a loopback URL; extra are the
// conversation's further options.
func mxInPrivateURLFeature(name string, extra []Option, check func(t *testing.T, got mxInPart)) *mxFeature {
	return &mxFeature{
		name: name,
		opts: func(t *testing.T, env *mxEnv) []Option {
			seen := mxInLoads.get(env)
			seen.fetchURLs = true
			*mxInURLs.get(env) = mxInServeImage(t)
			return mxInMediaOpts(env, extra...)
		},
		sendOpts: func(_ *testing.T, env *mxEnv) []SendOption {
			return []SendOption{WithImageURL(*mxInURLs.get(env))}
		},
		check: func(t *testing.T, obs *mxObs) {
			parts := mxInLoadedInput(t, obs)
			require.Len(t, parts, 2, "the input is the text and the image")
			assert.Equal(t, *mxInURLs.get(obs.env), parts[1].URL, "the image part carries the URL")
			check(t, parts[1])
		},
		notApplicable: map[string]string{"kind:composition": mxInStepMedia},
	}
}

// By default a provider refuses to fetch media from a private address.
var _ = mxRegister(mxInPrivateURLFeature("image URL on a private network is refused by default", nil,
	func(t *testing.T, got mxInPart) {
		assert.True(t, strings.HasPrefix(got.Body, "error: "), "the provider refuses the URL, got %q", got.Body)
		assert.NotContains(t, got.Body, string(mxInImg), "no image bytes were fetched")
	}))

// WithUnsafePrivateNetworkMedia lets the provider fetch it.
var _ = mxRegister(mxInPrivateURLFeature("WithUnsafePrivateNetworkMedia fetches a private image URL",
	[]Option{WithUnsafePrivateNetworkMedia()},
	func(t *testing.T, got mxInPart) {
		assert.Equal(t, string(mxInImg), got.Body, "the provider fetches the image")
	}))

// --- image preprocessing -----------------------------------------------------

// mxInImageSize decodes the round's image part and returns its MIME type and
// dimensions.
func mxInImageSize(t *testing.T, obs *mxObs) (string, image.Point) {
	t.Helper()
	parts := mxInLoadedInput(t, obs)
	require.Len(t, parts, 2, "the input is the text and the image")
	cfg, _, err := image.DecodeConfig(strings.NewReader(parts[1].Body))
	require.NoError(t, err, "the round's image decodes (%q)", parts[1].Body)
	return parts[1].MIME, image.Point{X: cfg.Width, Y: cfg.Height}
}

var mxInBigImage = mxInPNG(64, 32)

// WithAutoResize shrinks the turn's image to fit before the round: the
// request carries the resized image, aspect ratio kept.
var _ = mxRegister(&mxFeature{
	name: "WithAutoResize resizes the input image",
	opts: func(_ *testing.T, env *mxEnv) []Option { return mxInMediaOpts(env, WithAutoResize(16, 16)) },
	sendOpts: func(*testing.T, *mxEnv) []SendOption {
		return []SendOption{WithImageData(mxInBigImage, "image/png")}
	},
	check: func(t *testing.T, obs *mxObs) {
		mime, size := mxInImageSize(t, obs)
		assert.Equal(t, "image/png", mime, "the original format is kept")
		assert.Equal(t, image.Point{X: 16, Y: 8}, size, "the round's image is resized to fit 16x16")
	},
	notApplicable: map[string]string{"kind:composition": mxInStepMedia},
})

// WithImagePreprocessing applies its config to the turn's image: resized to
// fit and re-encoded in the configured format.
var _ = mxRegister(&mxFeature{
	name: "WithImagePreprocessing processes the input image",
	opts: func(_ *testing.T, env *mxEnv) []Option {
		cfg := stage.DefaultImagePreprocessConfig()
		cfg.Resize.MaxWidth, cfg.Resize.MaxHeight, cfg.Resize.Format = 20, 20, "jpeg"
		return mxInMediaOpts(env, WithImagePreprocessing(&cfg))
	},
	sendOpts: func(*testing.T, *mxEnv) []SendOption {
		return []SendOption{WithImageData(mxInBigImage, "image/png")}
	},
	check: func(t *testing.T, obs *mxObs) {
		mime, size := mxInImageSize(t, obs)
		assert.Equal(t, "image/jpeg", mime, "the image is re-encoded as JPEG")
		assert.Equal(t, image.Point{X: 20, Y: 10}, size, "the round's image is resized to fit 20x20")
	},
	notApplicable: map[string]string{"kind:composition": mxInStepMedia},
})

// --- per-send options --------------------------------------------------------

var mxInPickSchema = `{"type":"object","properties":{"shape":{"type":"string"}},"required":["shape"]}`

// WithClientTools offers the turn's round the client's tools, each with the
// input schema the client gave.
var _ = mxRegister(&mxFeature{
	name: "WithClientTools offers the client's tools",
	sendOpts: func(*testing.T, *mxEnv) []SendOption {
		return []SendOption{WithClientTools(&tools.ToolDescriptor{
			Name: "pick", Description: "Pick a shape", InputSchema: json.RawMessage(mxInPickSchema),
		})}
	},
	check: func(t *testing.T, obs *mxObs) {
		r := obs.round(t)
		assert.Contains(t, r.tools, "pick", "the client's tool is offered on the round")
		assert.JSONEq(t, mxInPickSchema, r.schemas["pick"], "with the client's input schema")
	},
	notApplicable: map[string]string{"kind:composition": mxInStepTools},
})

// WithJSONInput binds the input's fields as template variables for the turn,
// over the open-time WithVariables value, and leaves a non-empty message as
// it is.
var _ = mxRegister(&mxFeature{
	name: "WithJSONInput binds per-send variables",
	pack: func(p mxPack) { p.setSystem("You help {{who}} ({{input}}).") },
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{WithVariables(map[string]string{"who": "Bob", "input": "none"})}
	},
	sendOpts: func(*testing.T, *mxEnv) []SendOption {
		return []SendOption{WithJSONInput(map[string]any{"who": "Ada"})}
	},
	check: func(t *testing.T, obs *mxObs) {
		r := obs.round(t)
		assert.Equal(t, `You help Ada ({"who":"Ada"}).`, r.system, "the round renders the send's variables")
		if !obs.env.is("composition") { // a step's message is its input (mxInStepHistory)
			user := mxInUser(t, r)
			assert.Equal(t, "ada", user.GetContent(), "the message is sent as given")
		}
	},
})

// WithHistory replaces the conversation's history before the turn: the round
// is sent the given history, then the new message.
var _ = mxRegister(&mxFeature{
	name: "WithHistory replaces the turn's history",
	sendOpts: func(*testing.T, *mxEnv) []SendOption {
		return []SendOption{WithHistory([]types.Message{
			types.NewUserMessage("earlier"), types.NewAssistantMessage("noted"),
		})}
	},
	check: func(t *testing.T, obs *mxObs) {
		texts := mxInTexts(obs.round(t).messages)
		require.GreaterOrEqual(t, len(texts), 3, "the round's messages: %v", texts)
		assert.Equal(t, []string{"user: earlier", "assistant: noted", "user: ada"}, texts[:3],
			"the round is sent the given history, then the new message")
	},
	notApplicable: map[string]string{"kind:composition": mxInStepHistory},
})

// WithMessageMetadata attaches its metadata to the turn's user message: in the
// conversation's history and in the state store, in decoded JSON form.
var _ = mxRegister(&mxFeature{
	name: "WithMessageMetadata is stored with the user message",
	sendOpts: func(*testing.T, *mxEnv) []SendOption {
		return []SendOption{WithMessageMetadata(map[string]any{"selection": []string{"s1", "s2"}, "n": 2})}
	},
	check: func(t *testing.T, obs *mxObs) {
		want := map[string]any{"selection": []any{"s1", "s2"}, "n": float64(2)}
		var live *types.Message
		for _, m := range obs.conv.Messages(context.Background()) {
			if m.Role == "user" && m.GetContent() == "ada" {
				live = &m
			}
		}
		require.NotNil(t, live, "the history holds the user message")
		assert.Equal(t, want, live.Metadata(), "the history's user message carries the metadata")

		state, err := obs.env.store.Load(context.Background(), obs.conv.ID())
		require.NoError(t, err)
		var stored map[string]any
		for _, m := range state.Messages {
			if m.Role == "user" && m.GetContent() == "ada" {
				stored = m.Metadata()
			}
		}
		assert.Equal(t, want, stored, "the stored user message carries the metadata")
	},
})

// --- conversation-level input -----------------------------------------------

// mxInOrphanResults are the IDs of the tool results msgs carries with no
// earlier assistant call of that ID: a request no provider accepts.
func mxInOrphanResults(msgs []types.Message) []string {
	called := map[string]bool{}
	var orphans []string
	for i := range msgs {
		for _, c := range msgs[i].ToolCalls {
			called[c.ID] = true
		}
		if r := msgs[i].ToolResult; r != nil && !called[r.ID] {
			orphans = append(orphans, r.ID)
		}
	}
	return orphans
}

// Clear empties the history: the next round is sent only its own message.
var _ = mxRegister(&mxFeature{
	name: "Clear empties the next round's history",
	late: func(t *testing.T, _ *mxEnv, conv *Conversation) { require.NoError(t, conv.Clear()) },
	check: func(t *testing.T, obs *mxObs) {
		texts := mxInTexts(obs.round(t).messages)
		require.NotEmpty(t, texts, "the round carries messages")
		assert.Equal(t, "user: ada", texts[0], "the round's history starts at its own message: %v", texts)
		assert.NotContains(t, texts, "user: hello", "the cleared turn is not sent")
	},
	notApplicable: map[string]string{
		"kind:composition": mxInStepHistory,
		"kind:resumed": "Clear during a held turn clears the turn being resumed, its own message and calls " +
			"with it, so the resumed round has no history of its own to check; what such a resume may send is " +
			"TestClear_DuringAHeldTurnClearsTheHeldCall's (sdk/held_turn_state_test.go)",
		"kind:realtime": "Clear closes a duplex conversation's session (Clear doc: \"In duplex mode, this will " +
			"close the session first\", sdk/conversation.go:1719-1721); no round can follow it on that conversation",
		"kind:vad": "Clear closes a duplex conversation's session (a VAD voice session is opened with OpenDuplex; " +
			"Clear doc, sdk/conversation.go:1719-1721); no round can follow it on that conversation",
		"kind:ingestion": "Clear closes a duplex conversation's session (an ingestion session is opened with " +
			"OpenDuplex; Clear doc, sdk/conversation.go:1719-1721); no round can follow it on that conversation",
	},
})

// mxInExecScript is an exec tool that answers with the arguments it got.
const mxInExecScript = "#!/bin/sh\nprintf '{\"result\":%s}' \"$(cat)\"\n"

// A RuntimeConfig file's exec binding runs the pack's tool: the model's call
// runs the subprocess with its arguments and the model gets its answer.
var _ = mxRegister(&mxFeature{
	name: "WithRuntimeConfig binds an exec tool",
	pack: func(p mxPack) {
		p.defineTool("stamp", map[string]any{"description": "Stamp",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"who": map[string]any{"type": "string"}}}})
		p.addTools("stamp")
	},
	opts: func(t *testing.T, _ *mxEnv) []Option {
		dir := t.TempDir()
		script := filepath.Join(dir, "stamp.sh")
		require.NoError(t, os.WriteFile(script, []byte(mxInExecScript), 0o700)) //nolint:gosec // an executable test script
		rc := filepath.Join(dir, "runtime.yaml")
		require.NoError(t, os.WriteFile(rc, []byte("apiVersion: promptkit.altairalabs.ai/v1alpha1\n"+
			"kind: RuntimeConfig\nmetadata:\n  name: mx\nspec:\n  tools:\n    stamp:\n      exec:\n"+
			"        command: "+script+"\n"), 0o600))
		return []Option{WithRuntimeConfig(rc)}
	},
	calls: []types.MessageToolCall{mxCall("mx-st", "stamp", `{"who":"ada"}`)},
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).tools, "stamp", "stamp is offered on the round")
		// The tool answers with its request. A composition's call has its keys in it too.
		var request map[string]any
		require.NoError(t, json.Unmarshal([]byte(obs.results["mx-st"]), &request))
		delete(request, "step_attempt")
		delete(request, "call_key")
		assert.Equal(t, map[string]any{"args": map[string]any{"who": "ada"}}, request,
			"the model gets the exec tool's answer")
	},
})

// mxInReasoningProvider streams reasoning before each round's answer.
type mxInReasoningProvider struct{ *mxProvider }

func (p *mxInReasoningProvider) PredictStreamWithTools(
	ctx context.Context, req providers.PredictionRequest, offered providers.ProviderTools, choice string,
) (<-chan providers.StreamChunk, error) {
	inner, err := p.mxProvider.PredictStreamWithTools(ctx, req, offered, choice)
	if err != nil {
		return nil, err
	}
	out := make(chan providers.StreamChunk, 4)
	go func() {
		defer close(out)
		out <- providers.StreamChunk{Reasoning: "Think"}
		out <- providers.StreamChunk{Reasoning: "ing."}
		for c := range inner {
			out <- c
		}
	}()
	return out, nil
}

func (p *mxInReasoningProvider) PredictStream(
	ctx context.Context, req providers.PredictionRequest,
) (<-chan providers.StreamChunk, error) {
	return p.PredictStreamWithTools(ctx, req, nil, "")
}

const mxInNoStream = "WithStreamReasoning makes Stream and ResumeStream send reasoning chunks " +
	"(WithStreamReasoning doc, sdk/options.go); this entry point returns no stream of chunks to the caller"

// WithStreamReasoning streams the model's reasoning to the caller as
// ChunkReasoning chunks.
var _ = mxRegister(&mxFeature{
	name: "WithStreamReasoning streams reasoning chunks",
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{WithStreamReasoning(), mxInWrapAgent(func(p providers.Provider) providers.Provider {
			if agent, ok := p.(*mxProvider); ok {
				return &mxInReasoningProvider{mxProvider: agent}
			}
			return p
		})}
	},
	check: func(t *testing.T, _ *mxObs) {
		got, ok := mxStreamedReasoning.Load(t)
		require.True(t, ok, "the entry point streamed")
		assert.Equal(t, "Thinking.", got, "the stream carries the round's reasoning")
	},
	notApplicable: map[string]string{
		"Send": mxInNoStream, "Send, second turn": mxInNoStream,
		"StreamWithCallback": "StreamWithCallback dispatches no event for a ChunkReasoning chunk " +
			"(dispatchStreamEvents, sdk/stream_events.go:147-148)",
		"StreamRaw": "reasoning stays out of StreamRaw by design " +
			"(TestStream_ReasoningStaysOutOfRawAndA2AStreams, sdk/stream_reasoning_test.go)",
		"kind:remote": "reasoning stays out of the A2A stream by design " +
			"(TestStream_ReasoningStaysOutOfRawAndA2AStreams, sdk/stream_reasoning_test.go)",
		"Resume after a client tool": mxInNoStream, "Resume after an AsyncCallExecutor hold": mxInNoStream,
		"Resume reopened from the state store": mxInNoStream, "Continue after an approval hold": mxInNoStream,
		"Fork then Send": mxInNoStream, "PackTemplate.Open then Send": mxInNoStream,
		"MultiAgentSession.Send, entry round": mxInNoStream, "MultiAgentSession.Send, member round": mxInNoStream,
		"kind:workflow": mxInNoStream, "kind:composition": mxInNoStream,
		"kind:realtime": "WithStreamReasoning applies to Stream and ResumeStream (sdk/options.go); a realtime " +
			"session's output is its Response channel, which the entry point drains",
		"kind:vad": "WithStreamReasoning applies to Stream and ResumeStream (sdk/options.go); a VAD voice " +
			"turn's reply is spoken",
		"kind:ingestion": "WithStreamReasoning applies to Stream and ResumeStream (sdk/options.go); an " +
			"ingestion session's output is its Response channel, which the entry point drains",
	},
})
