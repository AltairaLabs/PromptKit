package batch

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/claude"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/openai"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// server plays the batch APIs of Claude and OpenAI. It answers a call with its own text, and
// ends a batch when it was asked about it twice.
type server struct {
	*httptest.Server
	mu       sync.Mutex
	batches  [][]string // the texts asked for, by batch
	lines    []string   // of the batch being done
	asked    int
	canceled bool

	never  bool              // no batch ends
	status string            // OpenAI: how a batch ends, when not completed
	fail   map[string]string // the result type of the call with a text
	polls  []int             // statuses to answer the first polls with, instead
}

func (s *server) texts() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]string(nil), s.batches...)
}

type anyMap = map[string]any

func newServer(t *testing.T) *server {
	t.Helper()
	s := &server{fail: map[string]string{}}
	mux := http.NewServeMux()
	poll := func(w http.ResponseWriter, done string, open string, field string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(s.polls) > 0 {
			w.WriteHeader(s.polls[0])
			s.polls = s.polls[1:]
			return
		}
		s.asked++
		state := open
		if s.asked >= 2 && !s.never {
			state = done
		}
		_ = json.NewEncoder(w).Encode(anyMap{field: state, "output_file_id": "out", "errors": anyMap{"data": "bad file"}})
	}
	// Claude
	mux.HandleFunc("POST /v1/messages/batches", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer k", r.Header.Get("Authorization"))
		var in struct {
			Requests []struct {
				CustomID string `json:"custom_id"`
				Params   struct {
					Messages []struct {
						Content []struct{ Text string }
					}
				}
			}
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&in))
		s.mu.Lock()
		defer s.mu.Unlock()
		var texts []string
		s.lines, s.asked = nil, 0
		for i := len(in.Requests) - 1; i >= 0; i-- { // in another order
			text := in.Requests[i].Params.Messages[0].Content[0].Text
			texts = append([]string{text}, texts...)
			result := anyMap{"type": "succeeded", "message": anyMap{"content": []anyMap{{"type": "text", "text": "re: " + text}},
				"stop_reason": "end_turn", "usage": anyMap{"input_tokens": 1_000_000, "output_tokens": 1_000_000}}}
			if kind := s.fail[text]; kind != "" {
				result = anyMap{"type": kind, "error": anyMap{"type": "error", "error": anyMap{"type": "invalid_request_error", "message": "too long"}}}
			}
			raw, _ := json.Marshal(anyMap{"custom_id": in.Requests[i].CustomID, "result": result})
			s.lines = append(s.lines, string(raw))
		}
		s.batches = append(s.batches, texts)
		_ = json.NewEncoder(w).Encode(anyMap{"id": fmt.Sprintf("b%d", len(s.batches))})
	})
	mux.HandleFunc("GET /v1/messages/batches/{id}", func(w http.ResponseWriter, _ *http.Request) {
		poll(w, "ended", "in_progress", "processing_status")
	})
	mux.HandleFunc("GET /v1/messages/batches/{id}/results", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Join(s.lines, "\n"))
	})
	cancel := func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.canceled = true
		_, _ = io.WriteString(w, "{}")
	}
	mux.HandleFunc("POST /v1/messages/batches/{id}/cancel", cancel)
	// OpenAI
	mux.HandleFunc("POST /v1/files", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer k", r.Header.Get("Authorization"))
		assert.Equal(t, "batch", r.FormValue("purpose"))
		file, _, err := r.FormFile("file")
		require.NoError(t, err)
		s.mu.Lock()
		defer s.mu.Unlock()
		var texts []string
		s.lines, s.asked = nil, 0
		for lines := bufio.NewScanner(file); lines.Scan(); {
			var l struct {
				CustomID string `json:"custom_id"`
				Method   string
				URL      string
				Body     json.RawMessage
			}
			require.NoError(t, json.Unmarshal(lines.Bytes(), &l))
			assert.Equal(t, "POST /v1/responses", l.Method+" "+l.URL)
			text := "?"
			for _, known := range []string{"one", "two", "three"} {
				if strings.Contains(string(l.Body), `"`+known+`"`) {
					text = known
				}
			}
			texts = append(texts, text)
			line := anyMap{"custom_id": l.CustomID, "response": anyMap{"status_code": 200, "body": anyMap{"status": "completed",
				"output": []anyMap{{"type": "message", "role": "assistant", "content": []anyMap{{"type": "output_text", "text": "re: " + text}}}},
				"usage":  anyMap{"input_tokens": 1_000_000, "output_tokens": 1_000_000}}}}
			switch s.fail[text] {
			case "errored":
				line["response"] = anyMap{"status_code": 400, "body": anyMap{"error": anyMap{"message": "too long"}}}
			case "expired":
				line = anyMap{"custom_id": l.CustomID, "error": anyMap{"code": "batch_expired"}}
			}
			raw, _ := json.Marshal(line)
			s.lines = append(s.lines, string(raw))
		}
		s.batches = append(s.batches, texts)
		_, _ = io.WriteString(w, `{"id":"in"}`)
	})
	mux.HandleFunc("POST /v1/batches", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&in))
		assert.Equal(t, map[string]string{"input_file_id": "in", "endpoint": "/v1/responses", "completion_window": "24h"}, in)
		_, _ = io.WriteString(w, `{"id":"b1"}`)
	})
	mux.HandleFunc("GET /v1/batches/{id}", func(w http.ResponseWriter, _ *http.Request) {
		done := "completed"
		if s.status != "" {
			done = s.status
		}
		poll(w, done, "in_progress", "status")
	})
	mux.HandleFunc("GET /v1/files/out/content", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Join(s.lines, "\n"))
	})
	mux.HandleFunc("POST /v1/batches/{id}/cancel", cancel)
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

// batched is a batched provider of the type that talks to s.
func (s *server) batched(t *testing.T, typ string, opts Options) *Provider {
	t.Helper()
	model := map[string]string{"claude": "claude-haiku-4-5", "openai": "gpt-6-luna"}[typ]
	config := map[string]any{}
	if typ == "openai" {
		config["api_mode"] = "responses"
	}
	p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{ID: "p", Type: typ, Model: model, BaseURL: s.URL + "/v1",
		Credential: credentials.NewAPIKeyCredential("k"), AdditionalConfig: config, RequestTimeout: 10 * time.Millisecond})
	require.NoError(t, err)
	if opts.Gather == 0 {
		opts.Gather = 30 * time.Millisecond
	}
	opts.PollInterval = 10 * time.Millisecond
	b, err := New(p, opts)
	require.NoError(t, err)
	host, err := url.Parse(s.URL)
	require.NoError(t, err)
	b.transport.apis[host.Host] = map[string]api{"claude": claude{}, "openai": openAI{}}[typ]
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func ask(text string) providers.PredictionRequest {
	msg := types.Message{Role: "user"}
	msg.AddTextPart(text)
	return providers.PredictionRequest{Messages: []types.Message{msg}, MaxTokens: 100}
}

type reply struct {
	resp providers.PredictionResponse
	err  error
}

// askAll makes the calls at the same time.
func askAll(p *Provider, texts ...string) map[string]reply {
	var mu sync.Mutex
	out := map[string]reply{}
	var all sync.WaitGroup
	for _, text := range texts {
		all.Add(1)
		go func() {
			defer all.Done()
			resp, err := p.Predict(context.Background(), ask(text))
			mu.Lock()
			defer mu.Unlock()
			out[text] = reply{resp, err}
		}()
	}
	all.Wait()
	return out
}

func forEachAPI(t *testing.T, fn func(t *testing.T, typ string)) {
	for _, typ := range []string{"claude", "openai"} {
		t.Run(typ, func(t *testing.T) { fn(t, typ) })
	}
}

// Calls made at the same time are sent as one batch. Each gets its own answer, at half the
// price, however long that takes.
func TestPredict(t *testing.T) {
	full := map[string]float64{"claude": 1 + 5, "openai": 0.1 + 0.5}
	forEachAPI(t, func(t *testing.T, typ string) {
		s := newServer(t)
		var sent []Submitted
		p := s.batched(t, typ, Options{OnSubmit: func(b Submitted) { sent = append(sent, b) }})
		for text, got := range askAll(p, "one", "two", "three") {
			require.NoError(t, got.err)
			assert.Equal(t, "re: "+text, got.resp.Content)
			require.NotNil(t, got.resp.CostInfo)
			assert.InDelta(t, full[typ]/2, got.resp.CostInfo.TotalCost, 1e-9)
			assert.InDelta(t, full[typ]/2, got.resp.CostInfo.InputCostUSD+got.resp.CostInfo.OutputCostUSD, 1e-9)
			items := 0.0
			for _, item := range got.resp.CostInfo.Breakdown {
				items += item.USD
			}
			assert.InDelta(t, full[typ]/2, items, 1e-9)
			assert.Equal(t, 1_000_000, got.resp.CostInfo.InputTokens)
		}
		require.Len(t, s.texts(), 1)
		assert.ElementsMatch(t, []string{"one", "two", "three"}, s.texts()[0])
		assert.Equal(t, []Submitted{{ID: "b1", Requests: 3}}, sent)
	})
}

// A full batch is sent at once.
func TestPredict_MaxRequests(t *testing.T) {
	s := newServer(t)
	p := s.batched(t, "claude", Options{MaxRequests: 2, Gather: time.Hour})
	for _, got := range askAll(p, "one", "two") {
		require.NoError(t, got.err)
	}
	assert.Len(t, s.texts(), 1)
}

// One call that fails is that call's error, and is not tried again.
func TestPredict_OneFails(t *testing.T) {
	for kind, want := range map[string]string{"errored": "too long", "expired": "the batch ended before this call was run: expired"} {
		forEachAPI(t, func(t *testing.T, typ string) {
			s := newServer(t)
			s.fail["two"] = kind
			p := s.batched(t, typ, Options{})
			got := askAll(p, "one", "two")
			require.NoError(t, got["one"].err)
			require.Error(t, got["two"].err)
			assert.Contains(t, got["two"].err.Error(), want)
			assert.Len(t, s.texts(), 1)
		})
	}
}

// The provider refuses the whole batch.
func TestPredict_BatchFails(t *testing.T) {
	s := newServer(t)
	s.status = "failed"
	p := s.batched(t, "openai", Options{})
	for _, got := range askAll(p, "one", "two") {
		require.Error(t, got.err)
		assert.Contains(t, got.err.Error(), "bad file")
	}
}

// A poll that fails is made again, unless the provider refused it.
func TestPredict_PollFails(t *testing.T) {
	forEachAPI(t, func(t *testing.T, typ string) {
		s := newServer(t)
		s.polls = []int{503, 429, 500}
		_, err := s.batched(t, typ, Options{}).Predict(t.Context(), ask("one"))
		require.NoError(t, err)

		s = newServer(t)
		s.polls = []int{403, 403, 403, 403}
		_, err = s.batched(t, typ, Options{}).Predict(t.Context(), ask("one"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "403")
	})
}

// A call whose context ends returns. The batch is canceled once nobody waits for it.
func TestPredict_Canceled(t *testing.T) {
	forEachAPI(t, func(t *testing.T, typ string) {
		s := newServer(t)
		s.never = true
		p := s.batched(t, typ, Options{})
		short, cancelShort := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancelShort()
		long, cancelLong := context.WithCancel(t.Context())
		defer cancelLong()
		longDone := make(chan error, 1)
		go func() {
			_, err := p.Predict(long, ask("one"))
			longDone <- err
		}()
		_, err := p.Predict(short, ask("two"))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		canceled := func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.canceled
		}
		time.Sleep(30 * time.Millisecond)
		assert.False(t, canceled(), "one still waits")
		cancelLong()
		require.ErrorIs(t, <-longDone, context.Canceled)
		assert.Eventually(t, canceled, 5*time.Second, 5*time.Millisecond)
	})
}

// A request to an address with no batch API that is known fails: it would cost the full
// price.
func TestPredict_UnknownAddress(t *testing.T) {
	s := newServer(t)
	p := s.batched(t, "claude", Options{})
	clear(p.transport.apis)
	_, err := p.Predict(t.Context(), ask("one"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot be sent in a batch")
	assert.Empty(t, s.texts())
}

type noTransport struct{ providers.Provider }

func (noTransport) ID() string { return "mine" }

func TestNew_Refuses(t *testing.T) {
	_, err := New(nil, Options{})
	require.EqualError(t, err, "batch: a provider is required")
	_, err = New(noTransport{}, Options{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `provider "mine"`)
}
