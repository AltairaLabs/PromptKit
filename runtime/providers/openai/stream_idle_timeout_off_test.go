package openai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// pausingStreamServer streams a chat completion in two content chunks with
// pause between them: a slow but live stream.
func pausingStreamServer(t *testing.T, pause time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		chunk := func(delta string) {
			_, _ = io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-4o",`+
				`"choices":[{"index":0,"delta":{"content":"`+delta+`"},"finish_reason":null}]}`+"\n\n")
			flusher.Flush()
		}
		chunk("slow ")
		select {
		case <-time.After(pause):
		case <-r.Context().Done(): // the client gave up
			return
		}
		chunk("reply")
		_, _ = io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-4o",`+
			`"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	t.Cleanup(srv.Close)
	return srv
}

// streamText runs one streaming turn against a provider built from spec and
// returns the text it produced and the first error it saw.
func streamText(t *testing.T, spec providers.ProviderSpec) (string, error) {
	t.Helper()
	t.Setenv("OPENAI_API_KEY", "test-key")
	p, err := providers.CreateProviderFromSpec(spec)
	require.NoError(t, err)
	ch, err := p.PredictStream(context.Background(), providers.PredictionRequest{
		Messages: []types.Message{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		return "", err
	}
	var text strings.Builder
	var streamErr error
	for c := range ch {
		if c.Error != nil && streamErr == nil {
			streamErr = c.Error
		}
		text.WriteString(c.Delta)
	}
	return text.String(), streamErr
}

// A stream_idle_timeout turned off (a provider file's "0s") lets a stream that
// pauses between chunks finish; the same pause past a short timeout ends it.
func TestStreamIdleTimeoutOff_SlowStreamCompletes(t *testing.T) {
	const pause = 80 * time.Millisecond
	spec := func(url string, idle time.Duration) providers.ProviderSpec {
		return providers.ProviderSpec{
			ID: "idle", Type: "openai", Model: "gpt-4o", BaseURL: url,
			AdditionalConfig:  map[string]any{"api_mode": "completions"},
			StreamIdleTimeout: idle,
		}
	}

	text, err := streamText(t, spec(pausingStreamServer(t, pause).URL, providers.DurationOff))
	require.NoError(t, err)
	assert.Equal(t, "slow reply", text)

	_, err = streamText(t, spec(pausingStreamServer(t, time.Minute).URL, 20*time.Millisecond))
	require.Error(t, err, "a 20ms idle timeout must cut off a longer pause")
	assert.True(t, providers.IsStreamIdleTimeout(err), "error %v is not a stream idle timeout", err)
}
