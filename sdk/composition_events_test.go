package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

const eventsPack = `{
	"id": "events", "name": "events", "version": "v1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {"worker": {"id": "worker", "name": "worker", "version": "v1.0.0", "system_template": "Do."}},
	"compositions": {
		"approval": {"version": 1, "steps": [
			{"id": "review", "kind": "prompt", "prompt_task": "worker", "input": "${input.change}"},
			{"id": "approval", "kind": "await_event", "event": "approved", "payload_schema": "approval.json"},
			{"id": "merge", "kind": "prompt", "prompt_task": "worker", "input": "${approval.output.approver}"}]},
		"services": {"version": 1, "steps": [
			{"id": "approvals", "kind": "foreach", "items": "${input.services}", "as": "s", "key": "${s}",
			 "step": {"kind": "await_event", "event": "approved", "payload_schema": "approval.json"},
			 "reduce": {"strategy": "barrier", "into": "by_service"}}]},
		"nested": {"version": 1, "steps": [
			{"id": "each", "kind": "foreach", "items": "${input.services}", "as": "s", "key": "${s}",
			 "step": {"kind": "parallel", "branches": [
				{"id": "legal", "kind": "await_event", "event": "approved", "payload_schema": "approval.json"},
				{"id": "work", "kind": "prompt", "prompt_task": "worker", "input": "${s}"}],
				"reduce": {"strategy": "barrier", "into": "o"}},
			 "reduce": {"strategy": "barrier", "into": "by_service"}}]}}
}`

const approvalSchema = `{"$schema": "https://json-schema.org/draft/2020-12/schema", "type": "object",
	"required": ["approver"], "properties": {"approver": {"type": "string"}}}`

// workingProvider answers each prompt step with its input in upper case, after
// calling during with it.
type workingProvider struct {
	*mock.Provider
	during func(input string)
	fail   error
	mu     sync.Mutex
	inputs []string
}

func (*workingProvider) SupportsStreaming() bool { return false }

func (p *workingProvider) Predict(
	_ context.Context, req providers.PredictionRequest,
) (providers.PredictionResponse, error) {
	input := req.Messages[0].GetContent()
	p.mu.Lock()
	p.inputs = append(p.inputs, input)
	p.mu.Unlock()
	if p.during != nil {
		p.during(input)
	}
	if p.fail != nil {
		return providers.PredictionResponse{}, p.fail
	}
	return providers.PredictionResponse{Content: strings.ToUpper(input)}, nil
}

func newWorkingProvider() *workingProvider {
	return &workingProvider{Provider: mock.NewProvider("m", "m", false)}
}

func writeEventsPack(t *testing.T, schema string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "approval.json"), []byte(schema), 0o600))
	path := filepath.Join(dir, "events.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(eventsPack), 0o600))
	return path
}

func openEvents(t *testing.T, path, name string, p providers.Provider, opts ...Option) *Conversation {
	t.Helper()
	conv, err := OpenComposition(path, name, append([]Option{WithProvider(p)}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	return conv
}

// testLimit is far more than any of these tests takes. A break that makes one wait
// forever fails it then, not when the whole package times out.
const testLimit = 10 * time.Second

func boundedContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testLimit)
	t.Cleanup(cancel)
	return ctx
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testLimit):
		t.Error("nothing came")
		var none T
		return none
	}
}

func approvedBy(id, who, step string) EventDelivery {
	return EventDelivery{ID: id, Event: "approved", Step: step, Payload: map[string]any{"approver": who}}
}

// A composition waits for its event. Deliveries that no step can take are
// rejected and change nothing, the first good one is the step's output, and
// repeating it is safe for as long as the conversation ends in that run.
func TestDeliverEvent_WaitsAndGoesOn(t *testing.T) {
	ctx := boundedContext(t)
	store := statestore.NewMemoryStore()
	path := writeEventsPack(t, approvalSchema)
	p := newWorkingProvider()
	open := func() *Conversation {
		return openEvents(t, path, "approval", p, WithStateStore(store), WithConversationID("c"))
	}
	conv := open()
	early := errors.New("not called")
	during := func(input string) {
		if input == "c1" {
			early = conv.DeliverEvent(ctx, approvedBy("d0", "eve", ""))
		}
	}
	p.during = during
	require.ErrorIs(t, conv.DeliverEvent(ctx, approvedBy("d0", "eve", "")), ErrEventRejected, "nothing runs")
	resp, err := conv.Send(ctx, `{"change": "c1"}`)
	require.NoError(t, err)
	require.ErrorIs(t, early, ErrEventRejected, "the step does not wait yet")
	assert.Empty(t, resp.Text())
	require.Len(t, resp.PendingSteps(), 1)
	assert.Equal(t, "approval", resp.PendingSteps()[0].StepID)
	assert.Equal(t, "approved", resp.PendingSteps()[0].Event)

	for name, tt := range map[string]struct {
		event EventDelivery
		want  string
	}{
		"other name": {EventDelivery{ID: "d1", Event: "cancelled", Payload: 1}, `no step waits for "cancelled"`},
		"other step": {approvedBy("d1", "ann", "merge"), `step "merge" does not wait for "approved"`},
		"payload": {EventDelivery{ID: "d1", Event: "approved", Payload: map[string]any{"approver": 42}},
			`the payload does not conform to the schema of step "approval": validating root: validating /properties/approver: type: 42 has type "integer"`},
		"no payload": {EventDelivery{ID: "d1", Event: "approved"},
			`the payload does not conform to the schema of step "approval": `},
	} {
		err := conv.DeliverEvent(ctx, tt.event)
		require.ErrorIs(t, err, ErrEventRejected, name)
		require.ErrorContains(t, err, tt.want, name)
	}
	err = conv.DeliverEvent(ctx, EventDelivery{Event: "approved"})
	require.ErrorContains(t, err, "needs an ID and an event name")
	assert.NotErrorIs(t, err, ErrEventRejected)

	conv = open() // another process
	require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d2", "sam", "")))
	require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d2", "sam", "")))
	require.ErrorIs(t, conv.DeliverEvent(ctx, approvedBy("d3", "ann", "")), ErrEventRejected)
	var repeated, late error
	p.during = func(string) {
		repeated = conv.DeliverEvent(ctx, approvedBy("d2", "sam", ""))
		late = conv.DeliverEvent(ctx, approvedBy("d4", "ann", ""))
	}
	resp, err = conv.Resume(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"SAM"`, resp.Text())
	require.NoError(t, repeated)
	require.ErrorIs(t, late, ErrEventRejected)
	assert.Equal(t, []string{"c1", "sam"}, p.inputs, "review ran once")

	for _, conv := range []*Conversation{conv, open()} {
		require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d2", "sam", "approval")))
		require.ErrorIs(t, conv.DeliverEvent(ctx, approvedBy("d2", "sam", "merge")), ErrEventRejected)
		require.ErrorIs(t, conv.DeliverEvent(ctx, approvedBy("d5", "sam", "")), ErrEventRejected)
	}
}

// When several steps wait for one event, a delivery has to name the step. Each
// reaches the one it names, in any order and across processes.
func TestDeliverEvent_NamesTheStep(t *testing.T) {
	ctx := boundedContext(t)
	store := statestore.NewMemoryStore()
	path := writeEventsPack(t, approvalSchema)
	p := newWorkingProvider()
	open := func(name string) *Conversation {
		return openEvents(t, path, name, p, WithStateStore(store), WithConversationID(name))
	}
	conv := open("services")
	resp, err := conv.Send(ctx, `{"services": ["api", "web", "db", "ui", "cli"]}`)
	require.NoError(t, err)
	require.Len(t, resp.PendingSteps(), 5)
	err = conv.DeliverEvent(ctx, approvedBy("d1", "cat", ""))
	require.ErrorIs(t, err, ErrEventRejected)
	require.ErrorContains(t, err, `5 steps wait for "approved", so the delivery must name one`)
	for i, s := range []string{"web", "cli", "api"} {
		require.NoError(t, conv.DeliverEvent(ctx, approvedBy("e", s+"-er", "approvals["+s+"]")), i)
	}
	resp, err = conv.Resume(ctx)
	require.NoError(t, err)
	require.Len(t, resp.PendingSteps(), 2)
	conv = open("services")
	require.NoError(t, conv.DeliverEvent(ctx, approvedBy("e", "late", "approvals[web]")), "a repeat")
	require.ErrorIs(t, conv.DeliverEvent(ctx, approvedBy("f", "late", "approvals[web]")), ErrEventRejected)
	for _, s := range []string{"ui", "db"} {
		require.NoError(t, conv.DeliverEvent(ctx, approvedBy("g", s+"-er", "approvals["+s+"]")))
	}
	resp, err = conv.Resume(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `{"by_service": {"api": {"approver": "api-er"}, "web": {"approver": "web-er"},
		"db": {"approver": "db-er"}, "ui": {"approver": "ui-er"}, "cli": {"approver": "cli-er"}}}`,
		string(resp.CompositionOutput()))

	_, err = open("nested").Send(ctx, `{"services": ["a", "b"]}`)
	require.NoError(t, err)
	conv = open("nested")
	require.NoError(t, conv.DeliverEvent(ctx, approvedBy("1", "ann", "each[a].legal")))
	require.NoError(t, conv.DeliverEvent(ctx, approvedBy("1", "bob", "each[b].legal")))
	resp, err = conv.Resume(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `{"by_service": {"a": {"o": {"legal": {"approver": "ann"}, "work": "A"}},
		"b": {"o": {"legal": {"approver": "bob"}, "work": "B"}}}}`, string(resp.CompositionOutput()))
}

// An event for a step that waits while others still work is accepted when the turn
// ends, whichever process goes on. The sender can give up waiting for that.
func TestDeliverEvent_WhileTheTurnRuns(t *testing.T) {
	ctx := boundedContext(t)
	store := statestore.NewMemoryStore()
	path := writeEventsPack(t, approvalSchema)
	p := newWorkingProvider()
	open := func() *Conversation {
		return openEvents(t, path, "nested", p, WithStateStore(store), WithConversationID("c"))
	}
	conv := open()
	working, goOn := make(chan struct{}), make(chan struct{})
	p.during = func(string) { close(working); receive(t, goOn) }
	sent := make(chan *Response, 1)
	go func() {
		resp, err := conv.Send(ctx, `{"services": ["a"]}`)
		assert.NoError(t, err)
		sent <- resp
	}()
	receive(t, working)
	gaveUp, cancel := context.WithCancel(ctx)
	assert.Eventually(t, func() bool { // until the event's branch has come to wait
		done := make(chan error, 1)
		go func() { done <- conv.DeliverEvent(gaveUp, approvedBy("d0", "eve", "")) }()
		select {
		case err := <-done:
			assert.ErrorIs(t, err, ErrEventRejected)
			return false
		case <-time.After(20 * time.Millisecond):
			cancel()
			assert.ErrorIs(t, receive(t, done), context.Canceled)
			return true
		}
	}, 5*time.Second, time.Millisecond)

	delivered := make(chan error, 1)
	go func() { delivered <- conv.DeliverEvent(ctx, approvedBy("d1", "ann", "")) }()
	select {
	case err := <-delivered:
		t.Fatalf("answered before the turn ended: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(goOn)
	resp := receive(t, sent)
	require.NotNil(t, resp)
	require.NoError(t, receive(t, delivered))
	assert.Len(t, resp.PendingSteps(), 1)

	p.during = nil
	conv = open()
	require.ErrorIs(t, conv.DeliverEvent(ctx, approvedBy("d2", "eve", "")), ErrEventRejected)
	resp, err := conv.Resume(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `{"by_service": {"a": {"o": {"legal": {"approver": "ann"}, "work": "A"}}}}`,
		string(resp.CompositionOutput()))
}

// A run that a new message abandons no longer waits.
func TestDeliverEvent_AbandonedRun(t *testing.T) {
	ctx := boundedContext(t)
	conv := openEvents(t, writeEventsPack(t, approvalSchema), "approval", newWorkingProvider())
	_, err := conv.Send(ctx, `{"change": "c1"}`)
	require.NoError(t, err)
	require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d1", "ann", "")))
	resp, err := conv.Send(ctx, `{"change": "c2"}`)
	require.NoError(t, err)
	require.Len(t, resp.PendingSteps(), 1, "the event was for the other run")
	require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d1", "ann", "")), "a repeat")
	require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d2", "bob", "")))
	resp, err = conv.Resume(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"BOB"`, resp.Text())
}

// A composition whose events could not be checked does not open.
func TestDeliverEvent_SchemaMustResolve(t *testing.T) {
	for name, tt := range map[string]struct{ schema, want string }{
		"not a schema": {`{"type": 7}`, `payload_schema "approval.json"`},
		"external":     {`{"$ref": "https://example.com/x.json"}`, "references an external document"},
		"empty":        {``, "the schema is empty"},
		"other draft":  {`{"$schema": "http://json-schema.org/draft-04/schema#"}`, "supported versions: draft-07 and draft 2020-12"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := OpenComposition(writeEventsPack(t, tt.schema), "nested", WithProvider(newWorkingProvider()))
			require.ErrorContains(t, err, tt.want)
			require.ErrorContains(t, err, `composition "approval": step "approval"`, "every composition of the pack is checked")
		})
	}
	path := writeEventsPack(t, approvalSchema)
	issues, err := ValidatePack(path, false)
	require.NoError(t, err)
	assert.Contains(t, fmt.Sprint(issues), "is not durable")
	require.NoError(t, os.Remove(filepath.Join(filepath.Dir(path), "approval.json")))
	_, err = OpenComposition(path, "approval", WithProvider(newWorkingProvider()))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = ValidatePack(path, false)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestDeliverEvent_Refusals(t *testing.T) {
	ctx := boundedContext(t)
	conv := openEvents(t, writeEventsPack(t, approvalSchema), "approval", newWorkingProvider(), WithMaxMessageSize(40))
	_, err := conv.Send(ctx, `{"change": "c1"}`)
	require.NoError(t, err)
	require.ErrorIs(t, conv.DeliverEvent(ctx, approvedBy("d1", strings.Repeat("x", 40), "")), ErrMessageTooLarge)
	require.ErrorContains(t, conv.DeliverEvent(ctx, EventDelivery{ID: "d", Event: "approved", Payload: func() {}}),
		`event "approved": encoding the payload`)
	require.NoError(t, conv.Close())
	require.ErrorIs(t, conv.DeliverEvent(ctx, approvedBy("d1", "a", "")), ErrConversationClosed)
}

// A step executor sees await_event steps too. It may wait for the event itself, or
// run the step in process, which has the conversation wait for it.
func TestDeliverEvent_WithAStepExecutor(t *testing.T) {
	ctx := boundedContext(t)
	for name, inProcess := range map[string]bool{"in process": true, "the host's own": false} {
		t.Run(name, func(t *testing.T) {
			j := newJournal()
			conv := openEvents(t, writeEventsPack(t, approvalSchema), "approval", newWorkingProvider(),
				WithStepExecutor(j.executor(func(req *steps.Request) bool {
					return inProcess || req.Step.Kind != "await_event"
				})))
			resp, err := conv.Send(ctx, `{"change": "c1"}`)
			require.NoError(t, err)
			require.Len(t, resp.PendingSteps(), 1)
			err = conv.DeliverEvent(ctx, approvedBy("d1", "sam", ""))
			if inProcess {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrEventRejected)
				assert.Empty(t, resp.PendingSteps()[0].Event)
				req := j.started[resp.PendingSteps()[0].Key]
				assert.Equal(t, []string{"approved", "approval.json"}, []string{req.Step.Event, req.Step.PayloadSchema})
				j.finish(t, req.Key, &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`{"approver": "sam"}`)})
			}
			resp, err = conv.Resume(ctx)
			require.NoError(t, err)
			assert.Equal(t, `"SAM"`, resp.Text())
			keys := []string{}
			for key := range j.results {
				keys = append(keys, key[strings.Index(key, "/")+1:])
			}
			slices.Sort(keys)
			assert.Equal(t, []string{"approval#1", "merge#1", "review#1"}, keys)
		})
	}
}

// A sender that retries an event a run has taken does not have it taken by the next
// run, nor does one that names the run it is for.
func TestDeliverEvent_RetryDoesNotReachTheNextRun(t *testing.T) {
	ctx := boundedContext(t)
	store := statestore.NewMemoryStore()
	path := writeEventsPack(t, approvalSchema)
	p := newWorkingProvider()
	open := func() *Conversation {
		return openEvents(t, path, "approval", p, WithStateStore(store), WithConversationID("c"))
	}
	conv := open()
	first, err := conv.Send(ctx, `{"change": "c1"}`, WithCompositionRunID("team/order/1"))
	require.NoError(t, err)
	require.Equal(t, "team/order/1", first.PendingSteps()[0].Run)
	conv = open()
	require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d1", "sam", "")))
	resp, err := conv.Resume(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"SAM"`, resp.Text())

	_, err = conv.Send(ctx, `{"change": "c2"}`)
	require.NoError(t, err)
	named := approvedBy("d2", "sam", "")
	named.Run = "team/order/1"
	for _, conv := range []*Conversation{conv, open()} {
		require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d1", "sam", "")))
		require.ErrorIs(t, conv.DeliverEvent(ctx, named), ErrEventRejected)
		resp, err = conv.Resume(ctx)
		require.NoError(t, err)
		require.Len(t, resp.PendingSteps(), 1, "c2 is not approved")
	}
}

// Events that arrive together at a conversation just reopened each reach their step.
func TestDeliverEvent_Concurrently(t *testing.T) {
	ctx := boundedContext(t)
	store := statestore.NewMemoryStore()
	path := writeEventsPack(t, approvalSchema)
	open := func() *Conversation {
		return openEvents(t, path, "services", newWorkingProvider(), WithStateStore(store), WithConversationID("c"))
	}
	services := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	input, _ := json.Marshal(map[string]any{"services": services})
	_, err := open().Send(ctx, string(input))
	require.NoError(t, err)
	conv := open()
	var wg sync.WaitGroup
	for _, s := range services {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, conv.DeliverEvent(ctx, approvedBy(s, s, "approvals["+s+"]")))
		}()
	}
	wg.Wait()
	resp, err := conv.Resume(ctx)
	require.NoError(t, err)
	assert.Empty(t, resp.PendingSteps())
}

// What waits is what the stored conversation says: not a run that another process has
// finished, or that is no longer in the history.
func TestDeliverEvent_HistoryDecides(t *testing.T) {
	ctx := boundedContext(t)
	store := statestore.NewMemoryStore()
	path := writeEventsPack(t, approvalSchema)
	open := func() *Conversation {
		return openEvents(t, path, "approval", newWorkingProvider(), WithStateStore(store), WithConversationID("c"))
	}
	here, there := open(), open()
	_, err := here.Send(ctx, `{"change": "c1"}`)
	require.NoError(t, err)
	require.NoError(t, there.DeliverEvent(ctx, approvedBy("d1", "sam", "")))
	_, err = there.Resume(ctx)
	require.NoError(t, err)
	require.ErrorIs(t, here.DeliverEvent(ctx, approvedBy("d2", "sam", "")), ErrEventRejected)

	_, err = here.Send(ctx, `{"change": "c2"}`)
	require.NoError(t, err)
	require.NoError(t, here.Clear())
	require.ErrorIs(t, here.DeliverEvent(ctx, approvedBy("d3", "sam", "")), ErrEventRejected)

	_, err = here.Send(ctx, `{"change": "c3"}`)
	require.NoError(t, err)
	there = open()
	release, err := there.turn.acquire(ctx, there) // a turn that has not come to the run
	require.NoError(t, err)
	delivered := make(chan error, 1)
	go func() { delivered <- there.DeliverEvent(ctx, approvedBy("d4", "sam", "")) }()
	require.NoError(t, here.DeliverEvent(ctx, approvedBy("d5", "ann", "")))
	release()
	require.ErrorIs(t, receive(t, delivered), ErrEventRejected)
	resp, err := here.Resume(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"ANN"`, resp.Text())
}

// A new message that fails leaves the paused run, and the event it was given.
func TestDeliverEvent_SurvivesAFailedSend(t *testing.T) {
	ctx := boundedContext(t)
	p := newWorkingProvider()
	conv := openEvents(t, writeEventsPack(t, approvalSchema), "approval", p)
	_, err := conv.Send(ctx, `{"change": "c1"}`)
	require.NoError(t, err)
	require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d1", "sam", "")))
	p.fail = errors.New("provider down")
	_, err = conv.Send(ctx, `{"change": "c2"}`)
	require.ErrorIs(t, err, p.fail)
	p.fail = nil
	resp, err := conv.Resume(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"SAM"`, resp.Text())
}

// An event is not taken for a run that the pack at hand cannot go on with.
func TestDeliverEvent_ChangedComposition(t *testing.T) {
	ctx := boundedContext(t)
	store := statestore.NewMemoryStore()
	path := writeEventsPack(t, approvalSchema)
	open := func() *Conversation {
		return openEvents(t, path, "approval", newWorkingProvider(), WithStateStore(store), WithConversationID("c"))
	}
	_, err := open().Send(ctx, `{"change": "c1"}`)
	require.NoError(t, err)
	changed := strings.Replace(eventsPack, `"input": "${approval.output.approver}"`, `"input": "${input.change}"`, 1)
	require.NotEqual(t, eventsPack, changed)
	require.NoError(t, os.WriteFile(path, []byte(changed), 0o600))
	require.ErrorIs(t, open().DeliverEvent(ctx, approvedBy("d1", "sam", "")), ErrCompositionChanged)
	require.NoError(t, os.WriteFile(path, []byte(eventsPack), 0o600))
	require.NoError(t, open().DeliverEvent(ctx, approvedBy("d1", "sam", "")))
}

// An event accepted for a run stays with it: when the run is sent again under its ID
// after a crash, in a fork, and when a step executor fails on another step.
func TestDeliverEvent_StaysWithTheRun(t *testing.T) {
	ctx := boundedContext(t)
	store := statestore.NewMemoryStore()
	path := writeEventsPack(t, approvalSchema)
	open := func(name string, opts ...Option) *Conversation {
		return openEvents(t, path, name, newWorkingProvider(),
			append([]Option{WithStateStore(store), WithConversationID(name)}, opts...)...)
	}
	const input = `{"services": ["a", "b"]}`
	_, err := open("services").Send(ctx, input, WithCompositionRunID("order-7"))
	require.NoError(t, err)
	require.NoError(t, open("services").DeliverEvent(ctx, approvedBy("d1", "ann", "approvals[a]")))
	conv := open("services")
	resp, err := conv.Send(ctx, input, WithCompositionRunID("order-7"))
	require.NoError(t, err)
	require.Len(t, resp.PendingSteps(), 1)
	require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d2", "bob", "")))
	fork, err := conv.Fork()
	require.NoError(t, err)
	t.Cleanup(func() { _ = fork.Close() })
	for _, c := range []*Conversation{fork, conv} {
		resp, err = c.Resume(ctx)
		require.NoError(t, err)
		assert.JSONEq(t, `{"by_service": {"a": {"approver": "ann"}, "b": {"approver": "bob"}}}`,
			string(resp.CompositionOutput()))
	}

	// The next fork has the ID of the one before, and none of its events.
	_, err = conv.Send(ctx, `{"services": ["c"]}`)
	require.NoError(t, err)
	first, err := conv.Fork()
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Close() })
	require.NoError(t, first.DeliverEvent(ctx, approvedBy("d3", "eve", "")))
	second, err := conv.Fork()
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close() })
	require.Equal(t, first.ID(), second.ID())
	resp, err = second.Resume(ctx)
	require.NoError(t, err)
	assert.Len(t, resp.PendingSteps(), 1)

	j := newJournal()
	host := &failingAfter{j.executor(func(req *steps.Request) bool { return req.Step.Kind == "await_event" }), 2}
	conv = open("nested", WithStepExecutor(host))
	_, err = conv.Send(ctx, `{"services": ["x"]}`)
	require.NoError(t, err)
	host.calls = 0
	_, err = conv.Resume(ctx)
	require.ErrorIs(t, err, errJournalDown)
	require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d1", "ann", "")), "it still waits")
}

// Of two events that processes accept for a step at the same moment, one counts.
func TestDeliverEvent_TwoProcesses(t *testing.T) {
	ctx := boundedContext(t)
	store := statestore.NewMemoryStore()
	path := writeEventsPack(t, approvalSchema)
	open := func(s statestore.Store) *Conversation {
		return openEvents(t, path, "approval", newWorkingProvider(), WithStateStore(s), WithConversationID("c"))
	}
	_, err := open(store).Send(ctx, `{"change": "c1"}`)
	require.NoError(t, err)
	racing := &racingStore{MemoryStore: store}
	late := open(racing)
	racing.before = func() {
		racing.before = nil
		require.NoError(t, open(store).DeliverEvent(ctx, approvedBy("d1", "ann", "")))
	}
	err = late.DeliverEvent(ctx, approvedBy("d2", "eve", ""))
	require.ErrorIs(t, err, ErrEventRejected)
	require.ErrorContains(t, err, `step "approval" has been given another`)
	require.ErrorIs(t, late.DeliverEvent(ctx, approvedBy("d2", "eve", "")), ErrEventRejected, "the retry is no repeat")
	resp, err := open(store).Resume(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"ANN"`, resp.Text())
}

// racingStore calls before ahead of the next event it is given.
type racingStore struct {
	*statestore.MemoryStore
	before func()
}

func (s *racingStore) AppendList(ctx context.Context, id, name string, items [][]byte) error {
	if s.before != nil {
		s.before()
	}
	return s.MemoryStore.AppendList(ctx, id, name, items)
}

// A composition that waits for events needs a store that keeps them. One that is
// only evaluated needs neither that nor the schemas.
func TestDeliverEvent_WhatItNeeds(t *testing.T) {
	path := writeEventsPack(t, approvalSchema)
	noLists := struct {
		statestore.Store
		statestore.BulkWriter
	}{statestore.NewMemoryStore(), statestore.NewMemoryStore()}
	_, err := OpenComposition(path, "approval", WithProvider(newWorkingProvider()),
		WithStateStore(noLists), WithConversationID("c"))
	require.ErrorContains(t, err, `composition "approval": the state store cannot keep a composition's events`)

	require.NoError(t, os.Remove(filepath.Join(filepath.Dir(path), "approval.json")))
	_, err = Evaluate(context.Background(), EvaluateOpts{PackPath: path, SkipSchemaValidation: true})
	require.NoError(t, err)
}

// A step that waited when the run paused still does while a Resume is busy with the
// steps before it.
func TestDeliverEvent_WhileResumeIsBusyElsewhere(t *testing.T) {
	ctx := boundedContext(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "approval.json"), []byte(approvalSchema), 0o600))
	path := filepath.Join(dir, "two.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(`{
		"id": "two", "name": "two", "version": "v1.0.0",
		"template_engine": {"version": "v1", "syntax": "{{variable}}"},
		"prompts": {"worker": {"id": "worker", "name": "worker", "version": "v1.0.0", "system_template": "Do."}},
		"compositions": {"flow": {"version": 1, "output": "b", "steps": [
			{"id": "start", "kind": "prompt", "prompt_task": "worker", "input": "start"},
			{"id": "a", "kind": "await_event", "event": "approved", "payload_schema": "approval.json", "depends_on": ["start"]},
			{"id": "merge", "kind": "prompt", "prompt_task": "worker", "input": "merge", "depends_on": ["a"]},
			{"id": "b", "kind": "await_event", "event": "approved", "payload_schema": "approval.json", "depends_on": ["start"]}
		]}}}`), 0o600))
	p := newWorkingProvider()
	conv := openEvents(t, path, "flow", p)
	resp, err := conv.Send(ctx, "go")
	require.NoError(t, err)
	require.Len(t, resp.PendingSteps(), 2)
	require.NoError(t, conv.DeliverEvent(ctx, approvedBy("1", "ann", "a")))
	delivered := make(chan error, 1)
	p.during = func(string) {
		go func() { delivered <- conv.DeliverEvent(ctx, approvedBy("2", "bob", "")) }()
		select {
		case err := <-delivered:
			t.Errorf("answered before the turn ended: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	_, err = conv.Resume(ctx)
	require.NoError(t, err)
	require.NoError(t, receive(t, delivered))
	resp, err = conv.Resume(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `{"approver": "bob"}`, string(resp.CompositionOutput()))
}

// A process that reopens the conversation learns what its paused run waits for.
func TestPausedRun(t *testing.T) {
	ctx := boundedContext(t)
	store := statestore.NewMemoryStore()
	path := writeEventsPack(t, approvalSchema)
	conv := openEvents(t, path, "approval", newWorkingProvider(), WithStateStore(store), WithConversationID("c"))
	run, err := conv.PausedRun(ctx)
	require.NoError(t, err)
	assert.Nil(t, run)
	resp, err := conv.Send(ctx, `{"change": "c1"}`)
	require.NoError(t, err)
	require.Len(t, resp.PendingSteps(), 1)

	conv = openEvents(t, path, "approval", newWorkingProvider(), WithStateStore(store), WithConversationID("c"))
	run, err = conv.PausedRun(ctx)
	require.NoError(t, err)
	assert.Equal(t, &PausedRun{Steps: resp.PendingSteps()}, run)
	require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d1", "sam", "")))
	_, err = conv.Resume(ctx)
	require.NoError(t, err)
	run, err = conv.PausedRun(ctx)
	require.NoError(t, err)
	assert.Nil(t, run, "it has ended")

	_, err = conv.Send(ctx, `{"change": "c2"}`)
	require.NoError(t, err)
	require.NoError(t, store.AppendMessages(ctx, "c", []types.Message{{Role: "user", Content: "never mind"}}))
	run, err = conv.PausedRun(ctx)
	require.NoError(t, err)
	assert.Nil(t, run, "it is abandoned")

	down := &unreadableStore{MemoryStore: statestore.NewMemoryStore()}
	conv = openEvents(t, path, "approval", newWorkingProvider(), WithStateStore(down), WithConversationID("c"))
	down.err = errors.New("store down")
	_, err = conv.PausedRun(ctx)
	require.ErrorIs(t, err, down.err)
}

// It has the held calls that have no answer yet, with their steps' deadline.
func TestPausedRun_Calls(t *testing.T) {
	ctx := boundedContext(t)
	conv := openTimeouts(t, "tool", newWorkingProvider(), WithStepExecutor(newFastClock(time.Minute)))
	conv.OnToolAsync("pay", func(map[string]any) sdktools.PendingResult {
		return sdktools.PendingResult{Reason: "money"}
	}, func(map[string]any) (any, error) { return "paid", nil })
	resp, err := conv.Send(ctx, "go")
	require.NoError(t, err)
	run, err := conv.PausedRun(ctx)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Empty(t, run.Steps)
	require.Len(t, run.Calls, 1)
	assert.Equal(t, resp.PendingTools()[0].ID, run.Calls[0].ID)
	assert.False(t, run.Deadline.IsZero())
	assert.True(t, run.Deadline.Equal(resp.Deadline()))
}

// A run that was cut short waits for nothing, and is there to resume.
func TestPausedRun_CutShort(t *testing.T) {
	ctx, cancel := context.WithCancel(boundedContext(t))
	defer cancel()
	p := newWorkingProvider()
	clock := newFastClock(time.Minute)
	conv := openTimeouts(t, "fallback", p, WithStepExecutor(clockedFunc{clock,
		func(ctx context.Context, req *steps.Request, in func(context.Context) (*steps.Result, error)) (*steps.Result, error) {
			result, err := clock.ExecuteStep(ctx, req, in)
			cancel() // between steps
			return result, err
		}}))
	_, err := conv.Send(ctx, "go")
	require.ErrorIs(t, err, context.Canceled)
	ctx = boundedContext(t)
	run, err := conv.PausedRun(ctx)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Empty(t, run.Steps)
	assert.Empty(t, run.Calls)
	resp, err := conv.Resume(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"JOIN"`, resp.Text())
}

type unreadableStore struct {
	*statestore.MemoryStore
	err error
}

func (s *unreadableStore) Load(ctx context.Context, id string) (*statestore.ConversationState, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.MemoryStore.Load(ctx, id)
}
