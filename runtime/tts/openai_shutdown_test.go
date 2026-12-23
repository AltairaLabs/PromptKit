package tts_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"io"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tts"
)

type speechAPI func(*http.Request) (*http.Response, error)

func (f speechAPI) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// refuses answers as OpenAI does for a model it no longer serves.
func refuses(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusNotFound, Request: r, Header: http.Header{},
		Body: io.NopCloser(strings.NewReader(`{"error":{"message":"The model does not exist","code":"model_not_found"}}`))}, nil
}

// OpenAI shuts its speech models down on 2027-01-06 with no replacement on the
// same API, so a service on one says so when it is built.
func TestOpenAI_WarnsThatItsModelIsShuttingDown(t *testing.T) {
	const ownServer = "http://127.0.0.1:1/v1"
	for name, tc := range map[string]struct {
		model, baseURL, want string
	}{
		"the default model":    {"", "", ""},
		"the old default":      {"tts-1", "", "model=tts-1 "},
		"a named model":        {"gpt-4o-mini-tts", "", "model=gpt-4o-mini-tts "},
		"a snapshot":           {"gpt-4o-mini-tts-2025-12-15", "", "model=gpt-4o-mini-tts-2025-12-15 "},
		"a model not affected": {"some-new-tts", "", ""},
		"another server":       {"tts-1", ownServer, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			logger.SetLogger(slog.New(slog.NewTextHandler(&buf, nil)))
			t.Cleanup(func() { logger.SetLogger(nil) })
			_, err := tts.CreateFromSpec(tts.ProviderSpec{ID: "voice", Type: "openai", Model: tc.model, BaseURL: tc.baseURL})
			require.NoError(t, err)
			if tc.want == "" {
				assert.Empty(t, buf.String())
				return
			}
			assert.Contains(t, buf.String()+" ", tc.want)
			assert.Contains(t, buf.String(), "level=WARN")
			assert.Contains(t, buf.String(), "2027-01-06")
		})
	}
}

// Once OpenAI refuses the model, the error says why and what to use.
func TestOpenAI_RefusedModelErrorNamesTheShutdown(t *testing.T) {
	const why = "OpenAI shuts down tts-1-hd on 2027-01-06 and has no replacement on its speech API: " +
		"use the model gpt-realtime-2.1-mini, or an elevenlabs, cartesia or gemini TTS provider"
	client := &http.Client{Transport: speechAPI(refuses)}
	for name, tc := range map[string]struct {
		opts      []tts.OpenAIOption
		perCall   string
		explained bool
	}{
		"service model":        {[]tts.OpenAIOption{base.WithModel("tts-1-hd")}, "", true},
		"model named per call": {nil, "tts-1-hd", true},
		"unaffected model":     {[]tts.OpenAIOption{base.WithModel("typo-tts")}, "", false},
		"another server": {[]tts.OpenAIOption{base.WithModel("tts-1-hd"), base.WithBaseURL("http://own/v1")}, "",
			false},
	} {
		t.Run(name, func(t *testing.T) {
			svc := tts.NewOpenAI("k", append(tc.opts, base.WithClient(client))...)
			_, err := svc.Synthesize(t.Context(), "hi", tts.SynthesisConfig{Model: tc.perCall})
			var se *tts.SynthesisError
			require.ErrorAs(t, err, &se)
			assert.Equal(t, "model_not_found", se.Code)
			assert.Contains(t, err.Error(), "The model does not exist")
			assert.Equal(t, tc.explained, strings.Contains(err.Error(), why), err.Error())
		})
	}
}
