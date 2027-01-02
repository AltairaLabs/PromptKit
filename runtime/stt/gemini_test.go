package stt_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/stt"
)

// geminiHeard is a reply as the API sends it: each part has its text twice.
const geminiHeard = `{"candidates":[{"content":{"role":"model","parts":[
	{"text":"Good morning.","audioTranscription":{"text":"Good morning.","languageCode":"en"}},
	{"text":"Bonjour.","audioTranscription":{"text":"Bonjour.","languageCode":"fr"}}]},"finishReason":"STOP"}],
	"usageMetadata":{"promptTokenCount":126,"candidatesTokenCount":18,"totalTokenCount":144,
	"promptTokensDetails":[{"modality":"TEXT","tokenCount":1},{"modality":"AUDIO","tokenCount":125}]}}`

type geminiCall struct {
	path, key, auth string
	body            struct {
		Contents []struct {
			Role  string `json:"role"`
			Parts []struct {
				InlineData struct {
					MimeType string `json:"mimeType"`
					Data     string `json:"data"`
				} `json:"inlineData"`
			} `json:"parts"`
		} `json:"contents"`
		GenerationConfig map[string]any `json:"generationConfig"`
	}
}

// audio is the one part a call sent.
func (c *geminiCall) audio(t *testing.T) (mimeType string, data []byte) {
	t.Helper()
	require.Len(t, c.body.Contents, 1)
	require.Len(t, c.body.Contents[0].Parts, 1)
	in := c.body.Contents[0].Parts[0].InlineData
	data, err := base64.StdEncoding.DecodeString(in.Data)
	require.NoError(t, err)
	return in.MimeType, data
}

func geminiServer(t *testing.T, status int, reply string) (url string, calls <-chan *geminiCall) {
	t.Helper()
	got := make(chan *geminiCall, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := &geminiCall{path: r.URL.Path, key: r.Header.Get("x-goog-api-key"), auth: r.Header.Get("Authorization")}
		_ = json.NewDecoder(r.Body).Decode(&c.body)
		got <- c
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, got
}

func TestGemini_Transcribe(t *testing.T) {
	url, calls := geminiServer(t, http.StatusOK, geminiHeard)
	svc := stt.NewGemini("g-key", base.WithBaseURL(url))
	pcm := pcmTurn(4800)

	resp, err := svc.Transcribe(context.Background(), base.STTRequest{
		Audio: pcm, MIMEType: "audio/pcm", Hints: map[string]string{"sample_rate": "24000", "language": "en"},
	})
	require.NoError(t, err)
	assert.Equal(t, "Good morning. Bonjour.", resp.Text)
	require.NotNil(t, resp.Cost)
	assert.Equal(t, map[string]float64{"audio_input_token": 125, "input_token": 1, "output_token": 18}, resp.Cost.Quantities)
	assert.InDelta(t, 126*1.25/1e6+18*7.5/1e6, resp.Cost.TotalCost, 1e-12)
	assert.Equal(t, "gemini", resp.Cost.ProviderName)

	c := <-calls
	assert.Equal(t, "/models/gemini-transcribe-1:generateContent", c.path)
	assert.Equal(t, "g-key", c.key)
	assert.Empty(t, c.auth)
	mimeType, data := c.audio(t)
	assert.Equal(t, "audio/wav", mimeType)
	assert.Equal(t, stt.WrapPCMAsWAV(pcm, 24000, 1, 16), data)
	assert.Equal(t, map[string]any{"audioTranscriptionConfig": map[string]any{"languageCodes": []any{"en"}}},
		c.body.GenerationConfig)
}

// Without a language the model is left to detect it.
func TestGemini_TranscribeBytes_NoLanguage(t *testing.T) {
	url, calls := geminiServer(t, http.StatusOK, geminiHeard)
	text, err := stt.NewGemini("k", base.WithBaseURL(url), base.WithModel("configured")).
		TranscribeBytes(context.Background(), []byte("ID3"), stt.TranscriptionConfig{Format: stt.FormatMP3, Model: "per-call"})
	require.NoError(t, err)
	assert.Equal(t, "Good morning. Bonjour.", text)
	c := <-calls
	assert.Equal(t, "/models/per-call:generateContent", c.path)
	assert.Nil(t, c.body.GenerationConfig)
	mimeType, data := c.audio(t)
	assert.Equal(t, "audio/mpeg", mimeType)
	assert.Equal(t, []byte("ID3"), data)
}

// Audio in a container goes up as it is, whatever parameters its MIME type has.
func TestTranscribe_KeepsAContainer(t *testing.T) {
	for mimeType, want := range map[string]string{
		"audio/webm;codecs=opus": "audio/webm", "audio/webm;codecs=vp8,opus": "audio/webm", "audio/ogg": "audio/ogg", "audio/flac": "audio/flac",
		"audio/mp4": "audio/mp4", "audio/m4a": "audio/mp4", "audio/mpeg": "audio/mpeg", "audio/x-wav": "audio/wav",
	} {
		t.Run(mimeType, func(t *testing.T) {
			url, calls := geminiServer(t, http.StatusOK, geminiHeard)
			_, err := stt.NewGemini("k", base.WithBaseURL(url)).Transcribe(context.Background(),
				base.STTRequest{Audio: []byte("file"), MIMEType: mimeType})
			require.NoError(t, err)
			got, data := (<-calls).audio(t)
			assert.Equal(t, want, got)
			assert.Equal(t, []byte("file"), data)
		})
	}
}

// Silence is a reply without content, and still billed.
func TestGemini_Silence(t *testing.T) {
	url, _ := geminiServer(t, http.StatusOK, `{"candidates":[{"content":null,"finishReason":"STOP","index":0}],
		"usageMetadata":{"promptTokenCount":25,"totalTokenCount":25}}`)
	resp, err := stt.NewGemini("k", base.WithBaseURL(url)).Transcribe(context.Background(),
		base.STTRequest{Audio: pcmTurn(320), MIMEType: "audio/pcm"})
	require.NoError(t, err)
	assert.Empty(t, resp.Text)
	require.NotNil(t, resp.Cost)
	assert.Equal(t, map[string]float64{"audio_input_token": 25}, resp.Cost.Quantities)
}

func TestGemini_CostOfAnotherModel(t *testing.T) {
	url, _ := geminiServer(t, http.StatusOK, geminiHeard)
	svc := stt.NewGemini("k", base.WithBaseURL(url))
	transcribe := func(model string) base.STTResponse {
		resp, err := svc.Transcribe(context.Background(),
			base.STTRequest{Audio: pcmTurn(320), Hints: map[string]string{"model": model}})
		require.NoError(t, err)
		return resp
	}
	assert.InDelta(t, 126*2.0/1e6+18*12.0/1e6, transcribe(stt.GeminiModel35Transcribe).Cost.TotalCost, 1e-12)
	assert.Nil(t, transcribe("gemini-of-tomorrow").Cost, "no price is known")

	svc.SetPricing(&base.PricingDescriptor{Currency: "usd", Items: []base.PriceItem{{Unit: "output_token", Rate: 1}}})
	assert.InDelta(t, 18, transcribe("gemini-of-tomorrow").Cost.TotalCost, 1e-12)
}

func TestGemini_Errors(t *testing.T) {
	for name, tt := range map[string]struct {
		status    int
		reply     string
		code      string
		message   string
		retryable bool
		cause     error
	}{
		"bad key": {400, `{"error":{"code":400,"message":"API key not valid.","status":"INVALID_ARGUMENT"}}`,
			"INVALID_ARGUMENT", "API key not valid.", false, nil},
		"rate limited": {429, `{"error":{"code":429,"message":"Exhausted.","status":"RESOURCE_EXHAUSTED"}}`,
			"RESOURCE_EXHAUSTED", "Exhausted.", true, stt.ErrRateLimited},
		"not JSON": {502, `bad gateway`, "502", "bad gateway", true, nil},
		"blocked prompt": {200, `{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"}}`,
			"PROHIBITED_CONTENT", "no transcript in the response", false, nil},
		"no candidates": {200, `{"candidates":[],"usageMetadata":{"promptTokenCount":9}}`,
			"", "no candidates in the response", true, nil},
		"stopped early": {200, `{"candidates":[{"finishReason":"MAX_TOKENS"}]}`,
			"MAX_TOKENS", "no transcript in the response", false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			url, _ := geminiServer(t, tt.status, tt.reply)
			_, err := stt.NewGemini("k", base.WithBaseURL(url)).
				TranscribeBytes(context.Background(), pcmTurn(320), stt.TranscriptionConfig{})
			var te *stt.TranscriptionError
			require.ErrorAs(t, err, &te)
			assert.Equal(t, []any{"gemini", tt.code, tt.message, tt.retryable},
				[]any{te.Provider, te.Code, te.Message, te.Retryable})
			if tt.cause != nil {
				require.ErrorIs(t, err, tt.cause)
				assert.Equal(t, 7.0, te.RetryAfter.Seconds())
			}
		})
	}
	_, err := stt.NewGemini("k").Transcribe(context.Background(), base.STTRequest{})
	assert.ErrorIs(t, err, stt.ErrEmptyAudio)
}

// What was heard before the model stopped is kept.
func TestGemini_StoppedPartWay(t *testing.T) {
	url, _ := geminiServer(t, http.StatusOK,
		`{"candidates":[{"content":{"parts":[{"text":"The first half"}]},"finishReason":"MAX_TOKENS"}]}`)
	text, err := stt.NewGemini("k", base.WithBaseURL(url)).
		TranscribeBytes(context.Background(), pcmTurn(320), stt.TranscriptionConfig{})
	require.NoError(t, err)
	assert.Equal(t, "The first half", text)
}

// A part may have its text in either of two places.
func TestGemini_TextOfAPart(t *testing.T) {
	url, _ := geminiServer(t, http.StatusOK, `{"candidates":[{"content":{"parts":[
		{"text":"One.","audioTranscription":{"languageCode":"en"}},{"audioTranscription":{"text":"Two."}}]},"finishReason":"STOP"}]}`)
	text, err := stt.NewGemini("k", base.WithBaseURL(url)).
		TranscribeBytes(context.Background(), pcmTurn(320), stt.TranscriptionConfig{})
	require.NoError(t, err)
	assert.Equal(t, "One. Two.", text)
}

func TestGemini_AFailedConnectionIsRetryable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	_, err := stt.NewGemini("k", base.WithBaseURL(srv.URL)).
		TranscribeBytes(context.Background(), pcmTurn(320), stt.TranscriptionConfig{})
	var te *stt.TranscriptionError
	require.ErrorAs(t, err, &te)
	assert.True(t, te.Retryable)
}

type gcpToken string

func (g gcpToken) Apply(_ context.Context, r *http.Request) error {
	r.Header.Set("Authorization", "Bearer "+string(g))
	return nil
}
func (gcpToken) Type() string { return "gcp" }

func TestCreateFromSpec_Gemini(t *testing.T) {
	url, calls := geminiServer(t, http.StatusOK, geminiHeard)
	cred, err := stt.ResolveCredential(context.Background(), "gemini", "", &credentials.CredentialConfig{APIKey: "spec-key"})
	require.NoError(t, err)
	svc, err := stt.CreateFromSpec(stt.ProviderSpec{ID: "ears", Type: "gemini", Model: "m", BaseURL: url, Credential: cred,
		AdditionalConfig: map[string]any{"pricing": map[string]any{
			"currency": "usd", "items": []any{map[string]any{"unit": "output_token", "rate": 0.5}}}}})
	require.NoError(t, err)
	resp, err := svc.Transcribe(context.Background(), base.STTRequest{Audio: pcmTurn(320)})
	require.NoError(t, err)
	require.NotNil(t, resp.Cost)
	assert.InDelta(t, 9, resp.Cost.TotalCost, 1e-12, "18 output tokens at the spec's price")
	c := <-calls
	assert.Equal(t, []string{"/models/m:generateContent", "spec-key"}, []string{c.path, c.key})
}

// On Vertex the platform's credential authenticates, and no API key is sent.
func TestCreateFromSpec_GeminiOnVertex(t *testing.T) {
	url, calls := geminiServer(t, http.StatusOK, geminiHeard)
	platform := &credentials.PlatformConfig{Type: "vertex", Project: "p", Region: "us"}
	spec := stt.ProviderSpec{ID: "ears", Type: "gemini", Credential: gcpToken("tok"), Platform: platform}

	svc, err := stt.CreateFromSpec(spec)
	require.NoError(t, err)
	assert.Equal(t, "https://aiplatform.us.rep.googleapis.com/v1/projects/p/locations/us/publishers/google/models",
		svc.(*stt.GeminiService).BaseURL)

	spec.BaseURL = url + "/models"
	svc, err = stt.CreateFromSpec(spec)
	require.NoError(t, err)
	_, err = svc.TranscribeBytes(context.Background(), pcmTurn(320), stt.TranscriptionConfig{})
	require.NoError(t, err)
	c := <-calls
	assert.Equal(t, []string{"/models/gemini-transcribe-1:generateContent", "", "Bearer tok"}, []string{c.path, c.key, c.auth})
	assert.Equal(t, "user", c.body.Contents[0].Role, "Vertex refuses contents without a role")

	spec.Credential = nil
	_, err = stt.CreateFromSpec(spec)
	assert.EqualError(t, err, `stt "ears" on vertex needs a platform credential`)
	spec.Platform = &credentials.PlatformConfig{Type: "vertex", Project: "p"}
	_, err = stt.CreateFromSpec(spec)
	assert.EqualError(t, err, `stt "ears" on vertex needs platform.project and platform.region`)
}
