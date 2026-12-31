package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

// gateFixtures is where make conformance-fixtures puts the spec's fixtures for RFC 0021.
// Their format is conformance/README.md in promptpack-spec.
const gateFixtures = "../runtime/composition/engine/testdata/conformance/exit-gates"

// gateTurn is a reply that would end its step, and what the gate then does.
type gateTurn struct {
	Reply any    `yaml:"reply"`
	Calls string `yaml:"calls"`
	Gate  *struct {
		Output any  `yaml:"output"`
		Error  bool `yaml:"error"`
		Denied bool `yaml:"denied"`
		Held   int  `yaml:"held_seconds"`
	} `yaml:"gate"`
}

type gateFixture struct {
	Description string                `yaml:"description"`
	Pack        string                `yaml:"pack"`
	Composition string                `yaml:"composition"`
	AppliesTo   string                `yaml:"applies_to"`
	Input       any                   `yaml:"input"`
	Turns       map[string][]gateTurn `yaml:"turns"`
	Outputs     map[string]any        `yaml:"outputs"`
	ReplyLimit  int                   `yaml:"reply_limit"`
	Expect      struct {
		Status       string                `yaml:"status"`
		FailedStep   string                `yaml:"failed_step"`
		FailedReason string                `yaml:"failed_reason"`
		Started      []string              `yaml:"started"`
		StepOutput   map[string]any        `yaml:"step_output"`
		GateCalls    map[string][]any      `yaml:"gate_calls"`
		Attempts     map[string][]string   `yaml:"attempts"`
		ModelCalls   map[string]*modelCall `yaml:"model_calls"`
	} `yaml:"expect"`
}

// gateRun plays a fixture's script: it is the model, the tools, and a host that runs the
// steps here and notes how each attempt ended.
type gateRun struct {
	*mock.ToolProvider
	t  *testing.T
	fx *gateFixture

	mu       sync.Mutex
	replies  map[string]int // the turns each step's model has given
	first    map[string]*modelCall
	calls    map[string][]any
	keys     []string
	attempts map[string][]string
	clocks   map[string]time.Time
}

func (*gateRun) SupportsStreaming() bool { return false }

func (*gateRun) BuildTooling(offered []*providers.ToolDescriptor) (providers.ProviderTools, error) {
	names := []string{}
	for _, tool := range offered {
		names = append(names, tool.Name)
	}
	return names, nil
}

func stepOf(req *providers.PredictionRequest) string {
	id, _ := req.Metadata["composition_step_id"].(string)
	return id
}

// Predict answers a step without tools, and asks nothing new of one with turns: that is
// the runtime having the reply it was just given in the output_schema's form.
func (r *gateRun) Predict(_ context.Context, req providers.PredictionRequest) (providers.PredictionResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id := stepOf(&req)
	if turns := r.fx.Turns[id]; turns != nil {
		return providers.PredictionResponse{Content: replyText(r.t, turns[r.replies[id]-1].Reply)}, nil
	}
	text, ok := r.fx.Outputs[id].(string)
	assert.True(r.t, ok, "%s started without a scripted result", id)
	return providers.PredictionResponse{Content: text}, nil
}

func (r *gateRun) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, offered providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id := stepOf(&req)
	n := r.replies[id]
	if n >= len(r.fx.Turns[id]) {
		assert.Fail(r.t, "the model was asked once more than the fixture allows", id)
		return providers.PredictionResponse{}, nil, errors.New("no more turns")
	}
	if n == 0 {
		names, _ := offered.([]string)
		r.first[id] = &modelCall{System: req.System, User: req.Messages[0].GetContent(), Tools: names}
	} else if before := r.fx.Turns[id][n-1].Gate; before != nil && !before.Error {
		// The model has what the gate said of its last reply.
		want, err := json.Marshal(before.Output)
		assert.NoError(r.t, err)
		assert.Contains(r.t, req.Messages[len(req.Messages)-1].GetContent(), string(want), "told %s", id)
	}
	r.replies[id]++
	turn := r.fx.Turns[id][n]
	resp := providers.PredictionResponse{Content: replyText(r.t, turn.Reply)}
	if turn.Calls != "" {
		resp.ToolCalls = []types.MessageToolCall{{ID: "call", Name: turn.Calls, Args: json.RawMessage(`{}`)}}
	}
	return resp, resp.ToolCalls, nil
}

func replyText(t *testing.T, reply any) string {
	t.Helper()
	if text, ok := reply.(string); ok {
		return text
	}
	raw, err := json.Marshal(reply)
	require.NoError(t, err)
	return string(raw)
}

// turnOf is the turn whose reply a step's gate is checking.
func (r *gateRun) turnOf(attempt string) (string, *gateTurn) {
	id := attempt[strings.Index(attempt, "/")+1 : strings.LastIndex(attempt, "#")]
	return id, &r.fx.Turns[id][r.replies[id]-1]
}

func (r *gateRun) runTests(_ context.Context, call ToolCall) (any, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id, turn := r.turnOf(call.StepAttempt)
	r.calls[id] = append(r.calls[id], any(call.Args))
	assert.True(r.t, strings.HasPrefix(call.CallKey, call.StepAttempt+"/"), "the call key %q", call.CallKey)
	assert.NotContains(r.t, r.keys, call.CallKey, "another call has this call key")
	r.keys = append(r.keys, call.CallKey)
	if turn.Gate == nil {
		assert.Fail(r.t, "the gate ran on a reply it must not check", id)
		return nil, errors.New("no gate in this turn")
	}
	if turn.Gate.Error {
		return nil, errors.New("the test runner broke")
	}
	return turn.Gate.Output, nil
}

func (r *gateRun) held() bool {
	for _, turns := range r.fx.Turns {
		if slices.ContainsFunc(turns, func(turn gateTurn) bool { return turn.Gate != nil && turn.Gate.Held > 0 }) {
			return true
		}
	}
	return false
}

func (r *gateRun) StepStarted(context.Context, string) (bool, error) { return true, nil }

// StepClock leaves a step that is scripted to outlast its timeout a little of it.
func (r *gateRun) StepClock(_ context.Context, _, step string, now time.Time) (time.Time, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.clocks[step].IsZero() {
		r.clocks[step] = now.Add(scriptedExpiry - time.Minute)
	}
	return r.clocks[step], nil
}

func (r *gateRun) ExecuteStep(
	ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	result, err := inProcess(ctx)
	if err == nil && result.Status != steps.StatusPending {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.attempts[req.StepID] = append(r.attempts[req.StepID],
			strings.Replace(string(result.Status), string(steps.StatusComplete), "succeeded", 1))
	}
	return result, err
}

func runGateFixture(t *testing.T, fx *gateFixture, packJSON []byte, target string) {
	t.Helper()
	ctx := boundedContext(t)
	dir := t.TempDir()
	require.NoError(t, os.CopyFS(filepath.Join(dir, "schemas"), os.DirFS(filepath.Join(gateFixtures, "schemas"))))
	path := filepath.Join(dir, "fixture.pack.json")
	require.NoError(t, os.WriteFile(path, packJSON, 0o600))
	r := &gateRun{ToolProvider: mock.NewToolProvider("m", "m", false, nil), t: t, fx: fx, replies: map[string]int{},
		first: map[string]*modelCall{}, calls: map[string][]any{}, attempts: map[string][]string{}, clocks: map[string]time.Time{}}
	conv, err := OpenComposition(path, fx.Composition, WithProvider(r), WithStepExecutor(r),
		WithLimits(limits.Limits{RetryAttempts: 5, AgentStepMaxRounds: fx.ReplyLimit}))
	require.NoError(t, err)
	defer func() { _ = conv.Close() }()
	conv.OnTool("submit", func(map[string]any) (any, error) { return "ok", nil })
	conv.OnToolAsyncCall("run_tests", func(context.Context, ToolCall) sdktools.PendingResult {
		if r.held() {
			return sdktools.PendingResult{Reason: "held"}
		}
		return sdktools.PendingResult{}
	}, r.runTests)

	input, err := json.Marshal(fx.Input)
	require.NoError(t, err)
	resp, err := conv.Send(ctx, string(input))
	for err == nil && len(resp.PendingTools()) > 0 {
		_, turn := r.turnOf("run/build#1")
		if !resp.Deadline().IsZero() {
			waitUntil(resp.Deadline())
			resp, err = conv.Resume(ctx)
			continue
		}
		for _, call := range resp.PendingTools() {
			if turn.Gate.Denied {
				_, err = conv.RejectTool(ctx, call.ID, "not today")
			} else {
				_, err = conv.ResolveTool(ctx, call.ID)
			}
			require.NoError(t, err)
		}
		resp, err = conv.Continue(ctx)
	}

	if fx.Expect.Status == "failed" {
		require.ErrorContains(t, err, `step "`+fx.Expect.FailedStep+`": `)
		assert.Equal(t, fx.Expect.FailedReason == "budget_exhausted", errors.Is(err, ErrBudgetExhausted), "%v", err)
	} else {
		require.NoError(t, err)
		want, err := json.Marshal(fx.Expect.StepOutput[target])
		require.NoError(t, err)
		assert.JSONEq(t, string(want), string(resp.CompositionOutput()), "output of %s", target)
	}
	for id, want := range fx.Expect.GateCalls {
		got, err := json.Marshal(append([]any{}, r.calls[id]...))
		require.NoError(t, err)
		expected, err := json.Marshal(want)
		require.NoError(t, err)
		assert.JSONEq(t, string(expected), string(got), "gate calls of %s", id)
	}
	for id, want := range fx.Expect.Attempts {
		assert.Equal(t, want, r.attempts[id], "attempts at %s", id)
	}
	for id, want := range fx.Expect.ModelCalls {
		assert.Equal(t, want.System, r.first[id].System)
		assert.Equal(t, want.User, r.first[id].User)
		assert.ElementsMatch(t, want.Tools, r.first[id].Tools)
	}
}

// The PromptPack spec's own fixtures for RFC 0021 (make conformance-fixtures).
func TestExitGateConformance(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(gateFixtures, "*.yaml"))
	require.NoError(t, err)
	files = slices.DeleteFunc(files, func(f string) bool { return filepath.Base(f) == "pack.yaml" })
	require.NotEmpty(t, files)
	raw, err := os.ReadFile(filepath.Join(gateFixtures, "pack.yaml"))
	require.NoError(t, err)
	for _, file := range files {
		t.Run(strings.TrimSuffix(filepath.Base(file), ".yaml"), func(t *testing.T) {
			content, err := os.ReadFile(file)
			require.NoError(t, err)
			var fx gateFixture
			dec := yaml.NewDecoder(bytes.NewReader(content))
			dec.KnownFields(true) // a field this runner does not know is a rule it does not check
			require.NoError(t, dec.Decode(&fx))
			require.Equal(t, "pack.yaml", fx.Pack)
			if fx.AppliesTo == "without_gates" {
				requireGateRefused(t, raw, &fx)
				return
			}
			require.Empty(t, fx.AppliesTo)
			targets := []string{""}
			if len(fx.Expect.StepOutput) > 0 {
				targets = targets[:0]
				for id := range fx.Expect.StepOutput {
					targets = append(targets, id)
				}
			}
			for _, target := range targets {
				var pack map[string]any
				require.NoError(t, yaml.Unmarshal(raw, &pack))
				if target != "" {
					pack["compositions"].(map[string]any)[fx.Composition].(map[string]any)["output"] = target
				}
				packJSON, err := json.Marshal(pack)
				require.NoError(t, err)
				runGateFixture(t, &fx, packJSON, target)
			}
		})
	}
}

// requireGateRefused checks that a runtime without gates, which the SDK is not, refuses
// the fixture's composition when it loads it.
func requireGateRefused(t *testing.T, raw []byte, fx *gateFixture) {
	t.Helper()
	require.Equal(t, "rejected", fx.Expect.Status)
	var pack struct {
		Compositions any `yaml:"compositions"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &pack))
	comps, err := composition.ParseConfig(pack.Compositions)
	require.NoError(t, err)
	available := composition.Available{Prompts: []string{"coder"}, Tools: []string{"run_tests"},
		Supports: composition.RuntimeSupport{Events: true, Timeouts: true, Durable: true}}
	refused := composition.Validate(fx.Composition, comps[fx.Composition], available).Errors
	assert.Equal(t, []string{`compositions["gated"].steps["build"]: ` +
		"termination.gate is not supported by this runtime (RFC 0021)"}, refused)
	available.Supports.Gates = true
	assert.Empty(t, composition.Validate(fx.Composition, comps[fx.Composition], available).Errors)
}
