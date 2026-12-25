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
	"slices"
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
	batches  [][]string      // the texts asked for, by batch
	jobs     map[string]*job // by batch id
	canceled bool
	uploads  []int // OpenAI: statuses to answer the first uploads with
	cancels  []int // statuses to answer the first requests to cancel with
	deleted  []string
	keep     chan struct{} // when set, deleting waits for it
	garbage  bool          // the answers are no JSON

	never   bool              // no batch ends
	status  string            // OpenAI: how a batch ends, when not completed
	fail    map[string]string // the result type of the call with a text
	polls   []int             // statuses to answer the first polls with, instead
	sends   []int             // statuses to answer the first requests that send a batch with
	room    int               // OpenAI: how many batches run at once; 0 is any number, -1 none
	others  int               // OpenAI: how many batches are refused, at first, as others fill the queue
	started int               // OpenAI: how many batches were
	stall   chan struct{}     // when set, sending a batch waits for it
}

func (s *server) texts() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]string(nil), s.batches...)
}

type anyMap = map[string]any

// job is a batch the server has.
type job struct {
	lines   []string
	asked   int
	started bool
	refused bool
	ended   bool
}

func (s *server) answers(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.garbage {
		return "<html>"
	}
	return strings.Join(s.jobs[id].lines, "\n")
}

// add keeps a batch and returns its number.
func (s *server) add(texts, lines []string) int {
	s.batches = append(s.batches, texts)
	n := len(s.batches)
	s.jobs[fmt.Sprintf("b%d", n)] = &job{lines: lines}
	return n
}

func newServer(t *testing.T) *server {
	t.Helper()
	s := &server{fail: map[string]string{}, jobs: map[string]*job{}}
	mux := http.NewServeMux()
	poll := func(w http.ResponseWriter, id, done, open, field string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(s.polls) > 0 {
			w.WriteHeader(s.polls[0])
			s.polls = s.polls[1:]
			return
		}
		s.jobs[id].asked++
		state := open
		if s.jobs[id].asked >= 2 && !s.never {
			state = done
		}
		problem := anyMap{"code": "invalid", "message": "bad file"}
		if s.jobs[id].refused {
			state, problem = "failed", anyMap{"code": "token_limit_exceeded", "message": "too much queued"}
		} else if state == done {
			s.jobs[id].ended = true
		}
		_ = json.NewEncoder(w).Encode(anyMap{field: state, "output_file_id": "out-" + id, "errors": anyMap{"data": []anyMap{problem}}})
	}
	refuses := func(w http.ResponseWriter) bool {
		s.mu.Lock()
		stall := s.stall
		s.mu.Unlock()
		if stall != nil {
			<-stall
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(s.sends) == 0 {
			return false
		}
		w.WriteHeader(s.sends[0])
		s.sends = s.sends[1:]
		return true
	}
	// Claude
	mux.HandleFunc("POST /v1/messages/batches", func(w http.ResponseWriter, r *http.Request) {
		if refuses(w) {
			return
		}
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
		var lines []string
		for i := len(in.Requests) - 1; i >= 0; i-- { // in another order
			text := in.Requests[i].Params.Messages[0].Content[0].Text
			texts = append([]string{text}, texts...)
			result := anyMap{"type": "succeeded", "message": anyMap{"content": []anyMap{{"type": "text", "text": "re: " + text}},
				"stop_reason": "end_turn", "usage": anyMap{"input_tokens": 1_000_000, "output_tokens": 1_000_000}}}
			if kind := s.fail[text]; kind != "" {
				result = anyMap{"type": kind, "error": anyMap{"type": "error", "error": anyMap{"type": "invalid_request_error", "message": "too long"}}}
			}
			raw, _ := json.Marshal(anyMap{"custom_id": in.Requests[i].CustomID, "result": result})
			lines = append(lines, string(raw))
		}
		_ = json.NewEncoder(w).Encode(anyMap{"id": fmt.Sprintf("b%d", s.add(texts, lines))})
	})
	mux.HandleFunc("GET /v1/messages/batches/{id}", func(w http.ResponseWriter, r *http.Request) {
		poll(w, r.PathValue("id"), "ended", "in_progress", "processing_status")
	})
	mux.HandleFunc("GET /v1/messages/batches/{id}/results", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, s.answers(r.PathValue("id")))
	})
	cancel := func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(s.cancels) > 0 {
			w.WriteHeader(s.cancels[0])
			s.cancels = s.cancels[1:]
			return
		}
		s.canceled = true
		_, _ = io.WriteString(w, "{}")
	}
	mux.HandleFunc("POST /v1/messages/batches/{id}/cancel", cancel)
	// OpenAI
	mux.HandleFunc("POST /v1/files", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		if len(s.uploads) > 0 {
			defer s.mu.Unlock()
			w.WriteHeader(s.uploads[0])
			s.uploads = s.uploads[1:]
			return
		}
		s.mu.Unlock()
		assert.Equal(t, "Bearer k", r.Header.Get("Authorization"))
		assert.Equal(t, "batch created_at 604800", r.FormValue("purpose")+" "+r.FormValue("expires_after[anchor]")+" "+r.FormValue("expires_after[seconds]"))
		file, _, err := r.FormFile("file")
		require.NoError(t, err)
		s.mu.Lock()
		defer s.mu.Unlock()
		var texts []string
		var lines []string
		for scan := bufio.NewScanner(file); scan.Scan(); {
			var l struct {
				CustomID string `json:"custom_id"`
				Method   string
				URL      string
				Body     json.RawMessage
			}
			require.NoError(t, json.Unmarshal(scan.Bytes(), &l))
			assert.Equal(t, "POST /v1/responses", l.Method+" "+l.URL)
			assert.Contains(t, string(l.Body), `"store":false`, "OpenAI keeps no copy of the call")
			text := "?"
			for _, known := range []string{"one", "two", "three", "four", "five"} {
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
			lines = append(lines, string(raw))
		}
		_, _ = fmt.Fprintf(w, `{"id":"in-b%d"}`, s.add(texts, lines))
	})
	mux.HandleFunc("POST /v1/batches", func(w http.ResponseWriter, r *http.Request) {
		if refuses(w) {
			return
		}
		var in struct {
			File     string                `json:"input_file_id"`
			Endpoint string                `json:"endpoint"`
			Window   string                `json:"completion_window"`
			Expires  struct{ Seconds int } `json:"output_expires_after"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&in))
		id, ok := strings.CutPrefix(in.File, "in-")
		assert.True(t, ok)
		assert.Equal(t, "/v1/responses 24h 604800", fmt.Sprint(in.Endpoint, " ", in.Window, " ", in.Expires.Seconds))
		s.mu.Lock()
		defer s.mu.Unlock()
		running := 0
		for _, j := range s.jobs {
			if j.started && !j.refused && !j.ended {
				running++
			}
		}
		s.started++
		*s.jobs[id] = job{lines: s.jobs[id].lines, started: true, refused: s.started <= s.others || s.room < 0 || s.room > 0 && running >= s.room}
		_, _ = fmt.Fprintf(w, `{"id":%q}`, id)
	})
	mux.HandleFunc("GET /v1/batches/{id}", func(w http.ResponseWriter, r *http.Request) {
		done := "completed"
		if s.status != "" {
			done = s.status
		}
		poll(w, r.PathValue("id"), done, "in_progress", "status")
	})
	mux.HandleFunc("GET /v1/files/{file}/content", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, s.answers(strings.TrimPrefix(r.PathValue("file"), "out-")))
	})
	mux.HandleFunc("POST /v1/batches/{id}/cancel", cancel)
	discard := func(w http.ResponseWriter, r *http.Request) {
		if s.keep != nil {
			<-s.keep
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.deleted = append(s.deleted, r.PathValue("id"))
		_, _ = io.WriteString(w, "{}")
	}
	mux.HandleFunc("DELETE /v1/messages/batches/{id}", discard)
	mux.HandleFunc("DELETE /v1/files/{id}", discard)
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
	b.transport.retryAfter, b.transport.queueWait = time.Millisecond, time.Millisecond
	b.transport.shortest = 0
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
		require.NoError(t, p.Close())
		require.Len(t, s.texts(), 1)
		assert.ElementsMatch(t, []string{"one", "two", "three"}, s.texts()[0])
		assert.Equal(t, []Submitted{{ID: "b1", Requests: 3}}, sent)
		assert.Equal(t, map[string][]string{"claude": {"b1"}, "openai": {"in-b1", "out-b1"}}[typ], s.deleted, "the provider keeps nothing")
	})
}

// Answers that cannot be read are an error, not read again and again.
func TestPredict_UnreadableAnswers(t *testing.T) {
	forEachAPI(t, func(t *testing.T, typ string) {
		s := newServer(t)
		s.garbage = true
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, err := s.batched(t, typ, Options{}).Predict(ctx, ask("one"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "batch b1")
		assert.NotErrorIs(t, err, context.DeadlineExceeded)
		assert.Empty(t, s.deleted, "they can still be looked at")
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
	require.NoError(t, p.Close())
	assert.Equal(t, []string{"in-b1"}, s.deleted, "nothing will use the file")
}

// An upload starts nothing, so it is made again after any failure that may pass.
func TestPredict_UploadFails(t *testing.T) {
	s := newServer(t)
	s.uploads = []int{502, 500, 504}
	_, err := s.batched(t, "openai", Options{}).Predict(t.Context(), ask("one"))
	require.NoError(t, err)
	assert.Len(t, s.texts(), 1)

	s = newServer(t)
	s.uploads = []int{400, 400}
	_, err = s.batched(t, "openai", Options{}).Predict(t.Context(), ask("one"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "400")
	assert.Len(t, s.uploads, 1)
}

func TestUnstored(t *testing.T) {
	assert.JSONEq(t, `{"model":"m","store":false}`, string(unstored([]byte(`{"model":"m"}`))))
	assert.Equal(t, `{"store":true}`, string(unstored([]byte(`{"store":true}`))), "the call says otherwise")
	assert.Equal(t, `no JSON`, string(unstored([]byte(`no JSON`))))
}

// A poll that fails is made again, unless the provider refused it.
func TestPredict_PollFails(t *testing.T) {
	forEachAPI(t, func(t *testing.T, typ string) {
		s := newServer(t)
		s.polls = []int{503, 429, 408, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500}
		_, err := s.batched(t, typ, Options{}).Predict(t.Context(), ask("one"))
		require.NoError(t, err)

		s = newServer(t)
		s.polls = []int{403, 403, 403, 403}
		_, err = s.batched(t, typ, Options{}).Predict(t.Context(), ask("one"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "403")
		assert.True(t, s.canceled, "it cannot be read, so it is not paid for")
	})
}

// Sending a batch is tried again when the provider could not take it, for a while.
func TestPredict_SendFails(t *testing.T) {
	forEachAPI(t, func(t *testing.T, typ string) {
		s := newServer(t)
		s.sends = []int{529, 429, 503}
		for _, got := range askAll(s.batched(t, typ, Options{}), "one", "two") {
			require.NoError(t, got.err)
		}
		assert.Len(t, s.texts(), 1, "the file is sent once")

		for _, tt := range []struct{ status, times, left int }{{400, 2, 1}, {500, 2, 1}, {504, 2, 1}, {503, 7, 1}} {
			s = newServer(t)
			s.sends = slices.Repeat([]int{tt.status}, tt.times)
			_, err := s.batched(t, typ, Options{}).Predict(t.Context(), ask("one"))
			require.Error(t, err)
			assert.Contains(t, err.Error(), fmt.Sprint(tt.status))
			assert.False(t, providers.IsTransient(err), "another call would be another batch")
			assert.Equal(t, tt.status == 500 || tt.status == 504, strings.Contains(err.Error(), "may have made the batch"))
			assert.Len(t, s.sends, tt.left)
		}
	})

	// Claude says with a 429 that its queue is full, which can take longer to pass.
	s := newServer(t)
	s.sends = slices.Repeat([]int{429}, 7)
	_, err := s.batched(t, "claude", Options{}).Predict(t.Context(), ask("one"))
	require.NoError(t, err)
	s = newServer(t)
	s.sends = slices.Repeat([]int{429}, 100)
	_, err = s.batched(t, "claude", Options{}).Predict(t.Context(), ask("one"))
	require.ErrorIs(t, err, errQueueFull)
	assert.Contains(t, err.Error(), "429")
	assert.Len(t, s.sends, 100-6*(maxQueueWaits+1))

	// At OpenAI it is only the rate of requests.
	s = newServer(t)
	s.sends = slices.Repeat([]int{429}, 7)
	_, err = s.batched(t, "openai", Options{}).Predict(t.Context(), ask("one"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "429")
	assert.Len(t, s.sends, 1)
}

// A batch the provider has no room for is sent again when another is done.
func TestPredict_QueueFull(t *testing.T) {
	for _, room := range []int{1, 2} {
		s := newServer(t)
		s.room = room
		texts := []string{"one", "two", "three", "four", "five"}
		for _, got := range askAll(s.batched(t, "openai", Options{MaxRequests: 1}), texts...) {
			require.NoError(t, got.err)
		}
		assert.Len(t, s.texts(), 5, "each file is uploaded once")
		assert.LessOrEqual(t, s.started, 5+4+3+2+1, "and sent again only when another batch has ended")
	}

	// One that is too large by itself fails, whatever came with it.
	s := newServer(t)
	s.room = -1
	for _, got := range askAll(s.batched(t, "openai", Options{MaxRequests: 1}), "one", "two", "three") {
		require.ErrorIs(t, got.err, errQueueFull)
		assert.Contains(t, got.err.Error(), "too much queued")
	}
	assert.LessOrEqual(t, s.started, 3*(maxQueueWaits+3))

	// The queue is shared with others, who make room too.
	s = newServer(t)
	s.others = 3
	_, err := s.batched(t, "openai", Options{}).Predict(t.Context(), ask("one"))
	require.NoError(t, err)
	assert.Equal(t, 4, s.started)
}

// The answers do not wait for the provider to delete them; Close does.
func TestPredict_DeletesAfterAnswering(t *testing.T) {
	forEachAPI(t, func(t *testing.T, typ string) {
		s := newServer(t)
		s.keep = make(chan struct{})
		p := s.batched(t, typ, Options{})
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, err := p.Predict(ctx, ask("one"))
		close(s.keep)
		require.NoError(t, err)
		require.NoError(t, p.Close())
		assert.NotEmpty(t, s.deleted)
	})
}

// When the context ends while a batch is sent, the batch is canceled all the same, before
// Close returns.
func TestPredict_CanceledWhileSending(t *testing.T) {
	forEachAPI(t, func(t *testing.T, typ string) {
		s := newServer(t)
		s.never, s.stall = true, make(chan struct{})
		var sent []Submitted
		p := s.batched(t, typ, Options{OnSubmit: func(b Submitted) { sent = append(sent, b) }})
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err := p.Predict(ctx, ask("one"))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		close(s.stall)
		require.NoError(t, p.Close())
		s.mu.Lock()
		defer s.mu.Unlock()
		assert.True(t, s.canceled)
		assert.Equal(t, []Submitted{{ID: "b1", Requests: 1}}, sent)
	})
}

// A batch the provider could not take yet is not sent any more when the context has ended.
func TestPredict_CanceledBeforeSendingAgain(t *testing.T) {
	forEachAPI(t, func(t *testing.T, typ string) {
		s := newServer(t)
		s.sends = []int{529}
		var sent []Submitted
		p := s.batched(t, typ, Options{OnSubmit: func(b Submitted) { sent = append(sent, b) }})
		p.transport.retryAfter = 200 * time.Millisecond
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		_, err := p.Predict(ctx, ask("one"))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, p.Close())
		assert.Empty(t, s.sends, "it was sent once")
		assert.Empty(t, sent)
		assert.Equal(t, map[string][]string{"openai": {"in-b1"}}[typ], s.deleted)
	})
}

// A call that would end before its batch can is refused, and nothing is sent or paid for.
func TestPredict_TimeTooShort(t *testing.T) {
	forEachAPI(t, func(t *testing.T, typ string) {
		s := newServer(t)
		p := s.batched(t, typ, Options{})
		p.transport.shortest = minBatchTime
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		_, err := p.Predict(ctx, ask("one"))
		require.ErrorIs(t, err, errTooShort)
		assert.Contains(t, err.Error(), "Batched")
		assert.False(t, providers.IsTransient(err))
		require.NoError(t, p.Close())
		assert.Empty(t, s.texts())
	})
}

func TestNew_ShortestTime(t *testing.T) {
	for poll, want := range map[time.Duration]time.Duration{0: 2 * time.Minute, time.Second: 2 * time.Minute, time.Hour: time.Hour + 5*time.Second} {
		p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{ID: "p", Type: "claude", Model: "m",
			Credential: credentials.NewAPIKeyCredential("k")})
		require.NoError(t, err)
		b, err := New(p, Options{PollInterval: poll})
		require.NoError(t, err)
		assert.Equal(t, want, b.transport.shortest)
		require.NoError(t, b.Close())
	}
}

// Canceling is tried again after any failure that may pass: a batch that goes on is paid for.
func TestPredict_CancelFails(t *testing.T) {
	forEachAPI(t, func(t *testing.T, typ string) {
		s := newServer(t)
		s.never, s.cancels = true, []int{502, 500, 408}
		p := s.batched(t, typ, Options{})
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err := p.Predict(ctx, ask("one"))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, p.Close())
		assert.Empty(t, s.cancels)
		assert.True(t, s.canceled)
	})
}

// A rate limit holds no call back from its batch.
func TestNew_DropsTheRateLimit(t *testing.T) {
	s := newServer(t)
	p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{ID: "p", Type: "claude", Model: "claude-haiku-4-5",
		BaseURL: s.URL + "/v1", Credential: credentials.NewAPIKeyCredential("k"),
		RateLimit: providers.RateLimitOptions{RequestsPerSecond: 0.001, Burst: 1}})
	require.NoError(t, err)
	b, err := New(p, Options{Gather: 30 * time.Millisecond, PollInterval: 10 * time.Millisecond})
	require.NoError(t, err)
	host, err := url.Parse(s.URL)
	require.NoError(t, err)
	b.transport.apis[host.Host] = claude{}
	for _, got := range askAll(b, "one", "two", "three") {
		require.NoError(t, got.err)
	}
	assert.Len(t, s.texts(), 1)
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

var _ providers.Batched = (*Provider)(nil)
