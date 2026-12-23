package stt_test

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/stt"
)

type answer func(*http.Request) string

func (a answer) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r,
		Body: io.NopCloser(strings.NewReader(a(r)))}, nil
}

// OpenAI's own API gets the model that replaces Whisper there, and its price.
// Another server of the same API keeps whisper-1, the name such servers answer to.
func TestOpenAI_DefaultModelAndPrice(t *testing.T) {
	const own = "http://localhost:9/v1"
	for name, tc := range map[string]struct {
		opts      []stt.OpenAIOption
		wantModel string
		wantCost  float64 // of one minute
	}{
		"openai":          {nil, "gpt-transcribe", 0.0045},
		"own server":      {[]stt.OpenAIOption{base.WithBaseURL(own)}, "whisper-1", 0.006},
		"named":           {[]stt.OpenAIOption{base.WithModel("whisper-1")}, "whisper-1", 0.006},
		"named elsewhere": {[]stt.OpenAIOption{base.WithBaseURL(own), base.WithModel("gpt-transcribe")}, "gpt-transcribe", 0.0045},
	} {
		t.Run(name, func(t *testing.T) {
			var sent string
			client := &http.Client{Transport: answer(func(r *http.Request) string {
				require.NoError(t, r.ParseMultipartForm(1<<20))
				sent = r.FormValue("model")
				return `{"text":"hi","languages":[{"code":"en"}],"usage":{"type":"duration","seconds":60}}`
			})}
			svc := stt.NewOpenAI("k", append(tc.opts, base.WithClient(client))...)
			resp, err := svc.Transcribe(t.Context(), base.STTRequest{Audio: make([]byte, 3200)})
			require.NoError(t, err)
			assert.Equal(t, "hi", resp.Text)
			assert.Equal(t, tc.wantModel, sent)
			assert.InDelta(t, tc.wantCost, resp.Cost.TotalCost, 1e-9)
		})
	}
}

// A call that names its own model is priced as that model, unless the caller
// declared a price.
func TestOpenAI_PricesTheModelOfTheCall(t *testing.T) {
	cost := func(declared *base.PricingDescriptor) float64 {
		svc := stt.NewOpenAI("k", base.WithClient(&http.Client{Transport: answer(func(*http.Request) string {
			return `{"text":"hi","usage":{"type":"duration","seconds":60}}`
		})}))
		if declared != nil {
			svc.SetPricing(declared)
		}
		resp, err := svc.Transcribe(t.Context(), base.STTRequest{Audio: make([]byte, 3200),
			Hints: map[string]string{"model": "whisper-1"}})
		require.NoError(t, err)
		return resp.Cost.TotalCost
	}
	assert.InDelta(t, 0.006, cost(nil), 1e-9)
	assert.InDelta(t, 60, cost(&base.PricingDescriptor{Items: []base.PriceItem{{Unit: "second", Rate: 1}}}), 1e-9)
}

func TestOpenAI_WarnsThatItsTranscriptionModelIsShuttingDown(t *testing.T) {
	for model, ends := range map[string]string{
		"": "", "gpt-transcribe": "",
		"whisper-1": "2027-02-26", "gpt-4o-transcribe": "2027-02-26", "gpt-4o-mini-transcribe": "2027-02-26",
		"gpt-4o-transcribe-diarize": "2027-02-26", "gpt-4o-mini-transcribe-2025-03-20": "2027-01-20",
	} {
		for _, baseURL := range []string{"https://api.openai.com/v1", "http://localhost:9/v1"} {
			var logs bytes.Buffer
			logger.SetLogger(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
			stt.NewOpenAI("k", base.WithModel(model), base.WithBaseURL(baseURL))
			logger.SetLogger(nil)
			if ends == "" || strings.Contains(baseURL, "localhost") {
				assert.Empty(t, logs.String(), "%s at %s", model, baseURL)
				continue
			}
			assert.Contains(t, logs.String(), "OpenAI shuts down "+model+" on "+ends+": use the model gpt-transcribe")
		}
	}
}

// The language hint goes in the field the model takes.
func TestOpenAI_SendsTheLanguage(t *testing.T) {
	for model, want := range map[string]string{"gpt-transcribe": "languages[]", "whisper-1": "language"} {
		var form map[string][]string
		svc := stt.NewOpenAI("k", base.WithModel(model), base.WithClient(&http.Client{Transport: answer(
			func(r *http.Request) string {
				require.NoError(t, r.ParseMultipartForm(1<<20))
				form = r.MultipartForm.Value
				return `{"text":"salut"}`
			})}))
		_, err := svc.TranscribeBytes(t.Context(), make([]byte, 3200), stt.TranscriptionConfig{Language: "fr"})
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{"model": {model}, want: {"fr"}}, form)
	}
}
