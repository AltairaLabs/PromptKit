package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// newSessionUpdateServer is a fake Realtime server that sends session.created
// and forwards the client's session.update to updates.
func newSessionUpdateServer(t *testing.T, updates chan<- map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := bargeInUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteJSON(map[string]any{
			"type":    "session.created",
			"session": map[string]any{"id": "sess_test", "model": "gpt-realtime"},
		})
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(data, &m) == nil && m["type"] == "session.update" {
				updates <- m
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// directSessionUpdate opens a session with config the way a direct caller of
// NewRealtimeSession does, and returns the session object of the
// session.update the server received.
func directSessionUpdate(t *testing.T, config RealtimeSessionConfig, providerID string) map[string]any {
	t.Helper()
	updates := make(chan map[string]any, 1)
	srv := newSessionUpdateServer(t, updates)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, err := newRealtimeSession(ctx, "test-key", &config,
		realtimeSessionOpts{endpoint: bargeInWSURL(srv), providerID: providerID})
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	select {
	case update := <-updates:
		sess, ok := update["session"].(map[string]any)
		require.True(t, ok, "session.update has no session object: %v", update)
		return sess
	case <-time.After(3 * time.Second):
		t.Fatal("no session.update received")
		return nil
	}
}

// sentTurnDetection is the audio.input.turn_detection the server received.
func sentTurnDetection(t *testing.T, sess map[string]any) map[string]any {
	t.Helper()
	audio, _ := sess["audio"].(map[string]any)
	input, _ := audio["input"].(map[string]any)
	td, ok := input["turn_detection"].(map[string]any)
	require.True(t, ok, "no turn_detection object in %v", sess)
	return td
}

// An explicit false or 0 in TurnDetectionConfig is sent as given, not dropped
// so the server default applies; a field never set is still left to the
// server (#3066). DefaultRealtimeSessionConfig marks all four fields set, so a
// caller that edits its values to 0 or false sends them.
func TestRealtimeTurnDetection_ExplicitValuesAreSent(t *testing.T) {
	cases := []struct {
		name string
		td   func() *TurnDetectionConfig
		want map[string]any
	}{
		{
			name: "defaults",
			td:   func() *TurnDetectionConfig { return DefaultRealtimeSessionConfig().TurnDetection },
			want: map[string]any{
				"type": "server_vad", "threshold": 0.5, "prefix_padding_ms": float64(300),
				"silence_duration_ms": float64(500), "create_response": true,
			},
		},
		{
			name: "defaults edited to zero and false",
			td: func() *TurnDetectionConfig {
				td := DefaultRealtimeSessionConfig().TurnDetection
				td.Threshold, td.PrefixPaddingMs, td.SilenceDurationMs, td.CreateResponse = 0, 0, 0, false
				return td
			},
			want: map[string]any{
				"type": "server_vad", "threshold": float64(0), "prefix_padding_ms": float64(0),
				"silence_duration_ms": float64(0), "create_response": false,
			},
		},
		{
			name: "defaults switched to semantic_vad",
			td: func() *TurnDetectionConfig {
				td := DefaultRealtimeSessionConfig().TurnDetection
				td.Type = "semantic_vad"
				return td
			},
			// semantic_vad takes none of the server_vad tuning fields.
			want: map[string]any{"type": "semantic_vad", "create_response": true},
		},
		{
			name: "only the type",
			td:   func() *TurnDetectionConfig { return &TurnDetectionConfig{Type: "semantic_vad"} },
			want: map[string]any{"type": "semantic_vad"},
		},
		{
			name: "set flags without values",
			td: func() *TurnDetectionConfig {
				return &TurnDetectionConfig{Type: "server_vad", ThresholdSet: true, CreateResponseSet: true}
			},
			want: map[string]any{"type": "server_vad", "threshold": float64(0), "create_response": false},
		},
		{
			name: "non-zero values need no flag",
			td: func() *TurnDetectionConfig {
				return &TurnDetectionConfig{
					Type: "server_vad", Threshold: 0.3, PrefixPaddingMs: 120, SilenceDurationMs: 700, CreateResponse: true,
				}
			},
			want: map[string]any{
				"type": "server_vad", "threshold": 0.3, "prefix_padding_ms": float64(120),
				"silence_duration_ms": float64(700), "create_response": true,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := DefaultRealtimeSessionConfig()
			config.TurnDetection = tc.td()
			assert.Equal(t, tc.want, sentTurnDetection(t, directSessionUpdate(t, config, "")))
		})
	}
}

// The turn_detection a server reports (session.created / session.updated)
// keeps which fields it carried, so a decoded config marshals back to the
// same object, an explicit false included.
func TestTurnDetectionConfig_DecodedRoundTrips(t *testing.T) {
	for _, in := range []string{
		`{"type":"server_vad","threshold":0,"prefix_padding_ms":0,"silence_duration_ms":0,"create_response":false}`,
		`{"type":"semantic_vad"}`,
		`{"type":"server_vad","threshold":0.5,"create_response":true}`,
	} {
		var td TurnDetectionConfig
		require.NoError(t, json.Unmarshal([]byte(in), &td))
		out, err := json.Marshal(td)
		require.NoError(t, err)
		assert.JSONEq(t, in, string(out))
	}
}

// The session decides whether the server starts the response to the caller's
// speech the same way the server does: create_response defaults to true when
// the config leaves it unset, and an explicit false is false (#3066).
func TestRealtimeTurnDetection_ClientAgreesWithServerOnCreateResponse(t *testing.T) {
	cases := []struct {
		name string
		td   *TurnDetectionConfig
		want bool
	}{
		{name: "unset is the server default, true", td: &TurnDetectionConfig{Type: "server_vad"}, want: true},
		{name: "explicit true", td: &TurnDetectionConfig{Type: "server_vad", CreateResponse: true}, want: true},
		{
			name: "explicit false",
			td:   &TurnDetectionConfig{Type: "server_vad", CreateResponseSet: true},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			os := newOneResponseServer(t)
			session := openOneResponseSession(t, os, func(c *RealtimeSessionConfig) { c.TurnDetection = tc.td })
			os.push <- map[string]any{"type": "input_audio_buffer.speech_started", "item_id": "speech_1"}
			speechTurn := func() bool {
				session.recvMu.Lock()
				defer session.recvMu.Unlock()
				return session.speechTurn
			}
			if tc.want {
				assert.Eventually(t, speechTurn, 2*time.Second, time.Millisecond)
			} else {
				assert.Never(t, speechTurn, 200*time.Millisecond, 5*time.Millisecond)
			}
		})
	}
}

// realtimeWarnings records WARN records with their attributes.
type realtimeWarnings struct {
	mu   sync.Mutex
	recs []map[string]string
}

func (h *realtimeWarnings) Enabled(context.Context, slog.Level) bool { return true }
func (h *realtimeWarnings) Handle(_ context.Context, r slog.Record) error {
	if r.Level != slog.LevelWarn {
		return nil
	}
	rec := map[string]string{"msg": r.Message}
	r.Attrs(func(a slog.Attr) bool {
		rec[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recs = append(h.recs, rec)
	return nil
}
func (h *realtimeWarnings) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *realtimeWarnings) WithGroup(string) slog.Handler      { return h }

func (h *realtimeWarnings) unsentTemperature(providerID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.recs {
		if r["msg"] == "a prompt parameter is not sent: the provider's API does not take it" &&
			r["provider"] == providerID && r["param"] == providers.ParamTemperature {
			n++
		}
	}
	return n
}

// The GA Realtime session has no temperature, so RealtimeSessionConfig's
// Temperature is never sent; a value other than the default is reported as
// not sent, like the other sampling parameters (#3066).
func TestRealtimeTemperature_ReportedNotSent(t *testing.T) {
	cases := []struct {
		name     string
		temp     float64
		wantWarn int
	}{
		{name: "default", temp: defaultTemperature, wantWarn: 0},
		{name: "chosen", temp: 1.1, wantWarn: 1},
		{name: "zero", temp: 0, wantWarn: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &realtimeWarnings{}
			logger.SetLogger(slog.New(h))
			t.Cleanup(func() { logger.SetLogger(nil) })
			id := fmt.Sprintf("rt-temp-%d", time.Now().UnixNano())

			config := DefaultRealtimeSessionConfig()
			config.Temperature = tc.temp
			sess := directSessionUpdate(t, config, id)

			assert.NotContains(t, sess, "temperature")
			assert.Equal(t, tc.wantWarn, h.unsentTemperature(id))
		})
	}
}

// A temperature in the stream request's metadata is reported as not sent,
// whatever its value, and does not reach the session.update.
func TestRealtimeTemperature_FromMetadataReportedNotSent(t *testing.T) {
	h := &realtimeWarnings{}
	logger.SetLogger(slog.New(h))
	t.Cleanup(func() { logger.SetLogger(nil) })
	id := fmt.Sprintf("rt-meta-%d", time.Now().UnixNano())

	updates := make(chan map[string]any, 1)
	srv := newSessionUpdateServer(t, updates)
	p := NewProviderFromConfig(&ProviderConfig{
		ID: id, Model: "gpt-realtime", Credential: &tokenCredential{}, Platform: "azure",
		PlatformConfig: &providers.PlatformConfig{Type: "azure", Endpoint: srv.URL + "/"},
	})
	req := audioStreamRequest()
	req.Metadata = map[string]any{"temperature": float64(0)}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, err := p.CreateStreamSession(ctx, req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })

	select {
	case update := <-updates:
		assert.NotContains(t, update["session"], "temperature")
	case <-time.After(3 * time.Second):
		t.Fatal("no session.update received")
	}
	assert.Equal(t, 1, h.unsentTemperature(id))
}
