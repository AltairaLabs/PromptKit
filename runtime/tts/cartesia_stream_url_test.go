package tts_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tts"
)

// streamServer accepts Cartesia's websocket and reports each handshake's path
// and key, then ends the stream.
func streamServer(t *testing.T) (url string, handshakes <-chan [2]string) {
	t.Helper()
	got := make(chan [2]string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- [2]string{r.URL.Path, r.Header.Get("X-Api-Key")}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
		_ = conn.WriteJSON(map[string]any{"done": true})
	}))
	t.Cleanup(srv.Close)
	return srv.URL, got
}

// Streaming goes to the server base_url names, as Synthesize does, unless
// ws_url names another.
func TestCartesia_StreamGoesToTheConfiguredServer(t *testing.T) {
	named := credentials.NewAPIKeyCredential("named")
	const elsewhere = "http://127.0.0.1:1"
	tests := []struct {
		name          string
		cred          credentials.Credential
		base, ws      func(url string) string
		path, wantKey string
	}{
		{"base_url", named, func(u string) string { return u }, nil, "/tts/websocket", "named"},
		{"base_url with a path", named, func(u string) string { return u + "/cartesia/" }, nil,
			"/cartesia/tts/websocket", "named"},
		{"base_url, no key named", nil, func(u string) string { return u }, nil, "/tts/websocket", ""},
		{"ws_url wins", named, func(string) string { return elsewhere },
			func(u string) string { return "ws" + strings.TrimPrefix(u, "http") + "/live" }, "/live", "named"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url, got := streamServer(t)
			spec := tts.ProviderSpec{ID: "c", Type: "cartesia", Credential: tt.cred, AdditionalConfig: map[string]any{}}
			if tt.base != nil {
				spec.BaseURL = tt.base(url)
			}
			if tt.ws != nil {
				spec.AdditionalConfig["ws_url"] = tt.ws(url)
			}
			svc, err := tts.CreateFromSpec(spec)
			require.NoError(t, err)
			chunks, err := svc.(tts.StreamingService).SynthesizeStream(t.Context(), "hi", tts.SynthesisConfig{})
			require.NoError(t, err)
			for c := range chunks {
				require.NoError(t, c.Error)
			}
			assert.Equal(t, [2]string{tt.path, tt.wantKey}, <-got)
		})
	}
}

// A user and password in base_url authenticate the stream as they do
// Synthesize: in the Authorization header, which a custom one replaces.
func TestCartesia_StreamSendsTheBaseURLsUser(t *testing.T) {
	auth := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	base64Creds := "Basic dXNlcjpwYXNz" // user:pass
	for name, tt := range map[string]struct {
		headers map[string]string
		want    string
	}{
		"from the URL":         {nil, base64Creds},
		"a custom header wins": {map[string]string{"Authorization": "Bearer mine"}, "Bearer mine"},
	} {
		t.Run(name, func(t *testing.T) {
			svc, err := tts.CreateFromSpec(tts.ProviderSpec{ID: "c", Type: "cartesia",
				BaseURL: strings.Replace(srv.URL, "http://", "http://user:pass@", 1),
				Tuning:  base.HTTPTuning{Headers: tt.headers}})
			require.NoError(t, err)
			_, err = svc.(tts.StreamingService).SynthesizeStream(t.Context(), "hi", tts.SynthesisConfig{})
			require.Error(t, err, "the server refuses the handshake")
			require.NotEmpty(t, auth, "no handshake reached the server")
			assert.Equal(t, tt.want, <-auth)
		})
	}
}

// A base_url that does not parse is reported without quoting it: it may hold a
// password.
func TestCartesia_StreamErrorHidesTheBaseURL(t *testing.T) {
	svc := tts.NewCartesia("k", base.WithBaseURL("https://user:s3cret@host:80a0"))
	_, err := svc.SynthesizeStream(t.Context(), "hi", tts.SynthesisConfig{})
	require.ErrorContains(t, err, "invalid base URL")
	assert.NotContains(t, err.Error(), "s3cret")
}
