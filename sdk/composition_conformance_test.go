package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

const (
	// durableFixtures is where make conformance-fixtures puts the spec's fixtures
	// for RFC 0019. Their format is conformance/README.md in promptpack-spec.
	durableFixtures = "../runtime/composition/engine/testdata/conformance/durable-compositions"
	// scriptedExpiry is what a step that is scripted to outlast its timeout has left
	// of it, in real time. One that is not keeps all of it.
	scriptedExpiry = 100 * time.Millisecond
	// cannotHold is a runtime that cannot keep a held call: one whose store for them
	// takes no more.
	cannotHold = "cannot_hold"
)

// fullPendingStore has no room for another held call.
type fullPendingStore struct{ sdktools.PendingStore }

func (fullPendingStore) Add(context.Context, *sdktools.PendingToolCall) error {
	return sdktools.ErrPendingStoreFull
}

// stepNames is one step execution or several.
type stepNames []string

func (n *stepNames) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		*n = stepNames{node.Value}
		return nil
	}
	return node.Decode((*[]string)(n))
}

type durableFixture struct {
	Description string            `yaml:"description"`
	Pack        string            `yaml:"pack"`
	Composition string            `yaml:"composition"`
	AppliesTo   string            `yaml:"applies_to"`
	Input       any               `yaml:"input"`
	Outputs     map[string]any    `yaml:"outputs"`
	Failures    []string          `yaml:"failures"`
	Durations   map[string]int    `yaml:"durations"`
	Calls       map[string]string `yaml:"calls"`
	Holds       []struct {
		Step          string `yaml:"step"`
		ApprovedAfter int    `yaml:"approved_after_seconds"`
	} `yaml:"holds"`
	WaitLimit int `yaml:"wait_limit_seconds"`
	Lost      []struct {
		Step    string `yaml:"step"`
		Attempt int    `yaml:"attempt"`
	} `yaml:"lost"`
	Redispatch []string `yaml:"redispatch"`
	Events     []struct {
		WhenWaiting stepNames `yaml:"when_waiting"`
		During      string    `yaml:"during"`
		Event       string    `yaml:"event"`
		DeliveryID  string    `yaml:"delivery_id"`
		Payload     any       `yaml:"payload"`
		Step        string    `yaml:"step"`
		Expect      string    `yaml:"expect"`
	} `yaml:"events"`
	Expect struct {
		Status        string              `yaml:"status"`
		FailedStep    string              `yaml:"failed_step"`
		FailedReason  string              `yaml:"failed_reason"`
		Started       []string            `yaml:"started"`
		StepOutput    map[string]any      `yaml:"step_output"`
		StepInput     map[string]any      `yaml:"step_input"`
		Attempts      map[string][]string `yaml:"attempts"`
		Calls         map[string]int      `yaml:"calls"`
		DispatchKeys  map[string]int      `yaml:"dispatch_keys"`
		BeforeSuspend []string            `yaml:"dispatched_before_suspend"`
	} `yaml:"expect"`
}

// approvedAfter is how long the host holds the step's call.
func (fx *durableFixture) approvedAfter(step string) (seconds int, held bool) {
	for _, h := range fx.Holds {
		if h.Step == step {
			return h.ApprovedAfter, true
		}
	}
	return 0, false
}

// durableRun plays a fixture's script: it is the model, the open_pr tool, and the
// host that runs the steps and keeps their outcomes.
type durableRun struct {
	*mock.ToolProvider
	t        *testing.T
	fx       *durableFixture
	conv     *Conversation
	timeouts map[string]int // the timeout modifiers, in seconds

	mu        sync.Mutex
	next      int // the event to deliver next
	limited   bool
	keys      map[string][]string // the keys each step was dispatched under
	asked     map[string]int      // the dispatches under each key
	inputs    map[string]json.RawMessage
	results   map[string]*steps.Result
	attempts  map[string][]string
	clocks    map[string]time.Time
	worked    map[string]int // seconds of work each step has done
	toolCalls map[string]int
	callKeys  []string // of the tool calls that ran
}

func (r *durableRun) SupportsStreaming() bool { return false }

func (r *durableRun) Predict(ctx context.Context, req providers.PredictionRequest) (providers.PredictionResponse, error) {
	id, _ := req.Metadata["composition_step_id"].(string)
	r.deliver(ctx, func(_ stepNames, during string) bool { return during == id })
	r.mu.Lock()
	r.worked[id] += r.fx.Durations[id]
	late := r.timeouts[id] > 0 && r.worked[id] > r.timeouts[id]
	r.mu.Unlock()
	if late {
		<-ctx.Done()
		return providers.PredictionResponse{}, ctx.Err()
	}
	if slices.Contains(r.fx.Failures, id) {
		return providers.PredictionResponse{}, errors.New("scripted failure")
	}
	out, ok := r.fx.Outputs[id].(string)
	assert.True(r.t, ok, "%s started without a scripted result", id)
	return providers.PredictionResponse{Content: out}, nil
}

func (r *durableRun) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	id, _ := req.Metadata["composition_step_id"].(string)
	if tool := r.fx.Calls[id]; tool != "" && req.Messages[len(req.Messages)-1].ToolResult == nil {
		args, err := json.Marshal(map[string]string{"step": id})
		calls := []types.MessageToolCall{{ID: "call", Name: tool, Args: args}}
		return providers.PredictionResponse{ToolCalls: calls}, calls, err
	}
	resp, err := r.Predict(ctx, req)
	return resp, nil, err
}

// check holds the calls the fixture says the host holds.
func (r *durableRun) check(_ context.Context, call ToolCall) sdktools.PendingResult {
	if _, held := r.fx.approvedAfter(call.Args["step"].(string)); held {
		return sdktools.PendingResult{Reason: "held"}
	}
	return sdktools.PendingResult{}
}

// openPR is the tool. The key of the attempt that calls it has to reach it.
func (r *durableRun) openPR(_ context.Context, call ToolCall) (any, error) {
	step := call.Args["step"].(string)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.toolCalls[step]++
	keys := r.keys[step]
	assert.Equal(r.t, keys[len(keys)-1], call.StepAttempt, "the dispatch key the tool was given")
	assert.True(r.t, strings.HasPrefix(call.CallKey, call.StepAttempt+"/"), "the call key %q", call.CallKey)
	assert.NotContains(r.t, r.callKeys, call.CallKey, "another call has this call key")
	r.callKeys = append(r.callKeys, call.CallKey)
	return "opened", nil
}

func (r *durableRun) StepStarted(_ context.Context, key string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, keys := range r.keys {
		if slices.Contains(keys, key) {
			return true, nil
		}
	}
	return false, nil
}

func (r *durableRun) StepClock(_ context.Context, _, step string, now time.Time) (time.Time, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.clocks[step].IsZero() {
		hold, _ := r.fx.approvedAfter(step)
		_, works := r.fx.Outputs[step]
		// A wait limit below the timeout ends the step first.
		limitFirst := hold > 0 && r.fx.WaitLimit > 0 && r.fx.WaitLimit < r.timeouts[step]
		if !limitFirst && (!works || hold+r.fx.Durations[step] > r.timeouts[step]) {
			now = now.Add(scriptedExpiry - time.Duration(r.timeouts[step])*time.Second)
		}
		r.clocks[step] = now
	}
	return r.clocks[step], nil
}

func (r *durableRun) ExecuteStep(
	ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	r.mu.Lock()
	if !slices.Contains(r.keys[req.StepID], req.Key) {
		r.keys[req.StepID] = append(r.keys[req.StepID], req.Key)
	}
	r.asked[req.Key]++
	r.inputs[req.StepID] = req.Input
	ended := r.results[req.Key]
	_, held := r.fx.approvedAfter(req.StepID)
	limited := r.limited
	r.mu.Unlock()
	switch {
	case ended != nil:
		return ended, nil
	case held && r.fx.WaitLimit > 0 && !limited:
		// PromptKit has no limit on waiting. A host that has one holds the step itself.
		return &steps.Result{Status: steps.StatusPending}, nil
	case held && r.fx.WaitLimit > 0:
		return &steps.Result{Status: steps.StatusFailed, Error: "waited too long", Budget: true, Final: true}, nil
	}
	result, err := inProcess(ctx)
	if err != nil || result.Status == steps.StatusPending {
		return result, err
	}
	for _, lost := range r.fx.Lost {
		if lost.Step == req.StepID && lost.Attempt == req.Attempt {
			result = &steps.Result{Status: steps.StatusInterrupted}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.results[req.Key] = result
	r.attempts[req.StepID] = append(r.attempts[req.StepID],
		strings.Replace(string(result.Status), string(steps.StatusComplete), "succeeded", 1))
	if slices.Contains(r.fx.Redispatch, req.StepID) {
		// The work goes on for longer than this dispatch. The next one attaches to it.
		return &steps.Result{Status: steps.StatusPending}, nil
	}
	return result, nil
}

// deliver makes the deliveries whose turn it is, in order, and returns their number.
func (r *durableRun) deliver(ctx context.Context, due func(whenWaiting stepNames, during string) bool) (n int) {
	for ; r.next < len(r.fx.Events) && due(r.fx.Events[r.next].WhenWaiting, r.fx.Events[r.next].During); n++ {
		e := r.fx.Events[r.next]
		r.next++
		err := r.conv.DeliverEvent(ctx, EventDelivery{ID: e.DeliveryID, Event: e.Event, Step: e.Step, Payload: e.Payload})
		if e.Expect == "accepted" {
			assert.NoError(r.t, err, "delivery %s", e.DeliveryID)
		} else {
			assert.ErrorIs(r.t, err, ErrEventRejected, "delivery %s", e.DeliveryID)
		}
	}
	return n
}

// wake moves the clock of a run that waits to the next scripted moment, and goes on
// with the run.
func (r *durableRun) wake(ctx context.Context, resp *Response) (*Response, error) {
	var waiting []string
	for _, s := range resp.PendingSteps() {
		waiting = append(waiting, s.StepID)
	}
	delivered := false
	if r.deliver(ctx, func(whenWaiting stepNames, _ string) bool {
		// One at a time: what the run waits for changes with each.
		ready := !delivered && len(whenWaiting) > 0 &&
			!slices.ContainsFunc(whenWaiting, func(id string) bool { return !slices.Contains(waiting, id) })
		delivered = delivered || ready
		return ready
	}) > 0 || slices.ContainsFunc(waiting, func(id string) bool { return slices.Contains(r.fx.Redispatch, id) }) {
		return r.conv.Resume(ctx)
	}

	const never = 1 << 30
	approval, timeout, limit := never, never, never
	approved := map[int][]string{}
	for _, call := range resp.PendingTools() {
		at, held := r.fx.approvedAfter(call.Arguments["step"].(string))
		require.True(r.t, held, "%s was held", call.Arguments["step"])
		approved[at] = append(approved[at], call.ID)
		approval = min(approval, at)
	}
	if !resp.Deadline().IsZero() {
		for _, seconds := range r.timeouts {
			timeout = min(timeout, seconds)
		}
	}
	if r.fx.WaitLimit > 0 {
		limit = r.fx.WaitLimit
	}
	switch min(approval, timeout, limit) {
	case never:
		require.Fail(r.t, "the run waits for something the fixture does not script", "%v", waiting)
		return nil, nil
	case limit:
		r.limited = true
	case timeout:
		waitUntil(resp.Deadline())
	default:
		for _, id := range approved[approval] {
			_, err := r.conv.ResolveTool(ctx, id)
			require.NoError(r.t, err)
		}
		return r.conv.Continue(ctx)
	}
	return r.conv.Resume(ctx)
}

func (r *durableRun) started() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := []string{}
	for id := range r.keys {
		ids = append(ids, id)
	}
	return ids
}

// runDurable runs the fixture once, with the target step's output as the
// composition's, checks what it expects, and returns the step executions that started.
func runDurable(t *testing.T, fx *durableFixture, target string, concurrency int) []string {
	t.Helper()
	ctx := boundedContext(t)
	raw, err := os.ReadFile(filepath.Join(durableFixtures, fx.Pack))
	require.NoError(t, err)
	var pack map[string]any
	require.NoError(t, yaml.Unmarshal(raw, &pack))
	if target != "" {
		pack["compositions"].(map[string]any)[fx.Composition].(map[string]any)["output"] = target
	}
	comps, err := composition.ParseConfig(pack["compositions"])
	require.NoError(t, err)
	packJSON, err := json.Marshal(pack)
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.CopyFS(filepath.Join(dir, "schemas"), os.DirFS(filepath.Join(durableFixtures, "schemas"))))
	path := filepath.Join(dir, "fixture.pack.json")
	require.NoError(t, os.WriteFile(path, packJSON, 0o600))

	r := &durableRun{ToolProvider: mock.NewToolProvider("m", "m", false, nil), t: t, fx: fx,
		timeouts: map[string]int{}, keys: map[string][]string{}, asked: map[string]int{}, inputs: map[string]json.RawMessage{},
		results: map[string]*steps.Result{}, attempts: map[string][]string{}, clocks: map[string]time.Time{},
		worked: map[string]int{}, toolCalls: map[string]int{}}
	for _, step := range comps[fx.Composition].Steps {
		if step.Modifiers != nil && step.Modifiers.Timeout != nil {
			r.timeouts[step.ID] = step.Modifiers.Timeout.Seconds
		}
	}
	opts := []Option{WithProvider(r), WithStepExecutor(r),
		WithLimits(limits.Limits{RetryAttempts: 5, ForeachConcurrency: concurrency})}
	if fx.AppliesTo == cannotHold {
		opts = append(opts, WithPendingStore(fullPendingStore{sdktools.NewMemoryPendingStore()}))
	}
	r.conv, err = OpenComposition(path, fx.Composition, opts...)
	if fx.Expect.Status == "rejected" {
		require.ErrorContains(t, err, "durable")
		return []string{}
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.conv.Close() })
	r.conv.OnToolAsyncCall("open_pr", r.check, r.openPR)

	input, err := json.Marshal(fx.Input)
	require.NoError(t, err)
	resp, err := r.conv.Send(ctx, string(input))
	if fx.Expect.BeforeSuspend != nil {
		require.NoError(t, err)
		require.True(t, resp.waits(), "the run did not suspend")
		assert.ElementsMatch(t, fx.Expect.BeforeSuspend, r.started(), "dispatched before the run suspended")
	}
	for err == nil && resp.waits() {
		resp, err = r.wake(ctx, resp)
	}

	if fx.Expect.Status == "failed" {
		require.ErrorContains(t, err, fmt.Sprintf("step %q: ", fx.Expect.FailedStep))
		assert.Equal(t, fx.Expect.FailedReason == "budget_exhausted", errors.Is(err, ErrBudgetExhausted), "%v", err)
	} else {
		require.NoError(t, err)
		want, err := json.Marshal(fx.Expect.StepOutput[target])
		require.NoError(t, err)
		assert.JSONEq(t, string(want), string(resp.CompositionOutput()), "output of %s", target)
	}
	assert.Len(t, fx.Events, r.next, "deliveries made")
	for id, value := range fx.Expect.StepInput {
		want, err := json.Marshal(value)
		require.NoError(t, err)
		assert.JSONEq(t, string(want), string(r.inputs[id]), "input of %s", id)
	}
	for id, want := range fx.Expect.Attempts {
		assert.Equal(t, want, r.attempts[id], "attempts at %s", id)
	}
	for id, want := range fx.Expect.Calls {
		assert.Equal(t, want, r.toolCalls[id], "calls %s made", id)
	}
	for _, id := range fx.Redispatch {
		assert.Equal(t, 2, r.asked[r.keys[id][0]], "dispatches of %s under its key", id)
	}
	for id, want := range fx.Expect.DispatchKeys {
		assert.Len(t, r.keys[id], want, "dispatch keys of %s", id)
	}
	return r.started()
}

// requireRefused checks that a runtime with only the given support, which the SDK is not,
// refuses the fixture's composition when it loads it. The validator is what such a
// runtime loads with.
func requireRefused(t *testing.T, fx *durableFixture, supports composition.RuntimeSupport, lacks string) {
	t.Helper()
	require.Equal(t, "rejected", fx.Expect.Status)
	raw, err := os.ReadFile(filepath.Join(durableFixtures, fx.Pack))
	require.NoError(t, err)
	var pack struct {
		Compositions any            `yaml:"compositions"`
		Prompts      map[string]any `yaml:"prompts"`
		Tools        map[string]any `yaml:"tools"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &pack))
	comps, err := composition.ParseConfig(pack.Compositions)
	require.NoError(t, err)
	available := composition.Available{Prompts: slices.Collect(maps.Keys(pack.Prompts)),
		Tools: slices.Collect(maps.Keys(pack.Tools)), Supports: supports}
	refused := composition.Validate(fx.Composition, comps[fx.Composition], available).Errors
	require.NotEmpty(t, refused)
	for _, finding := range refused {
		assert.Contains(t, finding, lacks+" is not supported by this runtime (RFC 0019)")
	}
	available.Supports = composition.RuntimeSupport{Events: true, Timeouts: true, Durable: true}
	assert.Empty(t, composition.Validate(fx.Composition, comps[fx.Composition], available).Errors)
}

// The PromptPack spec's own fixtures for RFC 0019 (make conformance-fixtures), run as
// a host runs a composition, with a step executor that keeps the outcomes.
func TestDurableConformance(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(durableFixtures, "*.yaml"))
	require.NoError(t, err)
	files = slices.DeleteFunc(files, func(f string) bool { return strings.HasPrefix(filepath.Base(f), "pack") })
	require.NotEmpty(t, files)
	for _, file := range files {
		t.Run(strings.TrimSuffix(filepath.Base(file), ".yaml"), func(t *testing.T) {
			raw, err := os.ReadFile(file)
			require.NoError(t, err)
			var fx durableFixture
			dec := yaml.NewDecoder(bytes.NewReader(raw))
			dec.KnownFields(true) // a field this runner does not know is a rule it does not check
			require.NoError(t, dec.Decode(&fx))
			switch fx.AppliesTo {
			case "", cannotHold, "below_level_4": // the SDK is that until WithDurableCompositions
			case "without_events":
				requireRefused(t, &fx, composition.RuntimeSupport{Timeouts: true, Durable: true}, `kind "await_event"`)
				return
			case "without_timeout":
				requireRefused(t, &fx, composition.RuntimeSupport{Events: true, Durable: true}, "modifiers.timeout")
				return
			default:
				t.Fatalf("a kind of runtime this runner does not know: %s", fx.AppliesTo)
			}
			targets := []string{""}
			if fx.Expect.Status == "succeeded" {
				targets = targets[:0]
				for id := range fx.Expect.StepOutput {
					targets = append(targets, id)
				}
			}
			for _, target := range targets {
				for _, concurrency := range []int{1, 3} {
					started := runDurable(t, &fx, target, concurrency)
					assert.ElementsMatch(t, fx.Expect.Started, started, "started")
				}
			}
		})
	}
}
