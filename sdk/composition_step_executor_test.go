package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
	a2aserver "github.com/AltairaLabs/PromptKit/server/a2a/v2"
)

// journal is a host's record of its runs, which outlives the process: the
// attempts begun, and the results of those that have ended, each as JSON.
type journal struct {
	mu      sync.Mutex
	started map[string]steps.Request
	results map[string][]byte
	worked  map[string]int
	waited  map[string]bool // left pending by inProcess
}

func newJournal() *journal {
	return &journal{started: map[string]steps.Request{}, results: map[string][]byte{}, worked: map[string]int{},
		waited: map[string]bool{}}
}

// finish records a result, as a worker reports it.
func (j *journal) finish(t *testing.T, key string, result *steps.Result) {
	t.Helper()
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	j.mu.Lock()
	defer j.mu.Unlock()
	require.Nil(t, j.results[key], "%s ended twice", key)
	j.results[key] = raw
	j.worked[key]++
}

// journalExecutor queues prompt and agent steps for workers and runs tool steps
// in process, every outcome in its journal.
type journalExecutor struct {
	*journal
	inProcess func(*steps.Request) bool
	live      map[string]bool // begun by this process
}

func (j *journal) executor(inProcess func(*steps.Request) bool) *journalExecutor {
	return &journalExecutor{journal: j, inProcess: inProcess, live: map[string]bool{}}
}

func (e *journalExecutor) StepStarted(_ context.Context, key string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, ok := e.started[key]
	return ok, nil
}

func (e *journalExecutor) ExecuteStep(
	ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	e.mu.Lock()
	raw, _ := e.results[req.Key], e.started
	_, begun := e.started[req.Key]
	mine := e.live[req.Key]
	e.started[req.Key] = *req
	e.live[req.Key] = true
	e.mu.Unlock()
	if raw != nil {
		var result steps.Result
		return &result, json.Unmarshal(raw, &result)
	}
	if !e.inProcess(req) {
		return &steps.Result{Status: steps.StatusPending}, nil
	}
	if (begun && !mine) || (e.waited[req.Key] && !req.Continues) {
		result := &steps.Result{Status: steps.StatusInterrupted}
		raw, err := json.Marshal(result)
		e.mu.Lock()
		e.results[req.Key] = raw
		e.mu.Unlock()
		return result, err
	}
	e.mu.Lock()
	e.worked[req.Key]++
	e.mu.Unlock()
	result, err := inProcess(ctx)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if result.Status == steps.StatusPending {
		delete(e.started, req.Key)
		e.waited[req.Key] = true
		e.worked[req.Key]--
		return result, nil
	}
	raw, err = json.Marshal(result)
	e.results[req.Key] = raw
	return result, err
}

const queuePack = `{
	"id": "queue", "name": "queue", "version": "v1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {"builder": {"id": "builder", "name": "builder", "version": "v1.0.0", "system_template": "Build."}},
	"tools": {
		"list": {"name": "list", "description": "l", "parameters": {"type": "object", "properties": {}}},
		"ship": {"name": "ship", "description": "s", "parameters": {"type": "object", "properties": {"r": {"type": "array"}}}}},
	"workflow": {"version": 1, "entry": "s", "states": {
		"s": {"orchestration": "composition", "composition": "flow", "terminal": true}}},
	"compositions": {"flow": {"version": 1, "steps": [
		{"id": "list", "kind": "tool", "tool": "list", "args": {}},
		{"id": "builds", "kind": "foreach", "items": "${input.services}", "as": "s", "key": "${s}",
		 "step": {"kind": "agent", "prompt_task": "builder", "input": "${s}", "modifiers": {"retry": {}}},
		 "reduce": {"strategy": "append", "into": "reports"}},
		{"id": "ship", "kind": "tool", "tool": "ship", "args": {"r": "${builds.output.reports}"}}]}}
}`

func isTool(req *steps.Request) bool { return req.Step.Kind == "tool" }

func pendingIDs(resp *Response) []string {
	var ids []string
	for _, s := range resp.PendingSteps() {
		ids = append(ids, fmt.Sprintf("%s#%d", s.StepID, s.Attempt))
	}
	return ids
}

func keyOf(t *testing.T, resp *Response, id string) string {
	t.Helper()
	for _, s := range resp.PendingSteps() {
		if s.StepID == id {
			return s.Key
		}
	}
	require.Fail(t, "not pending", "%s in %v", id, resp.PendingSteps())
	return ""
}

// A workflow opened as a host opens one hands every foreach item to a queue. The
// process ends twice along the way. Workers finish items meanwhile, one of them
// is lost, and the run ends as it should with no step's work done twice.
func TestWithStepExecutor_RunSurvivesTheProcess(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "queue.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(queuePack), 0o600))
	store, j := statestore.NewMemoryStore(), newJournal()
	var shipped []any
	listed := 0
	opts := func() []Option {
		return []Option{WithProvider(mock.NewProvider("m", "m", false)), WithStateStore(store),
			WithConversationID("run"), WithStepExecutor(j.executor(isTool))}
	}
	handlers := func(conv *Conversation) {
		conv.OnTool("list", func(map[string]any) (any, error) { listed++; return "ok", nil })
		conv.OnTool("ship", func(args map[string]any) (any, error) {
			shipped = append(shipped, args["r"])
			return "shipped", nil
		})
	}
	reopen := func() *WorkflowConversation {
		wc, err := ResumeWorkflow("run", path, opts()...)
		require.NoError(t, err)
		handlers(wc.ActiveConversation())
		return wc
	}

	wc, err := OpenWorkflow(path, opts()...)
	require.NoError(t, err)
	handlers(wc.ActiveConversation())
	services := []string{"a", "b", "c", "d", "e", "f"}
	input, _ := json.Marshal(map[string]any{"services": services})
	resp, err := wc.Send(ctx, string(input))
	require.NoError(t, err)
	assert.Empty(t, resp.Text())
	want := []string{"builds[a]#1", "builds[b]#1", "builds[c]#1", "builds[d]#1", "builds[e]#1", "builds[f]#1"}
	assert.Equal(t, want, pendingIDs(resp), "the whole list reaches the queue, whatever runs at once here")
	req := j.started[keyOf(t, resp, "builds[c]")]
	assert.Equal(t, "builder", req.Step.PromptTask)
	assert.JSONEq(t, `"c"`, string(req.Input))
	assert.Equal(t, req.RunID+"/builds[c]#1", req.Key)
	assert.Equal(t, "run", req.Origin.ConversationID)

	// Four finish, one of them reporting what it did. One worker is lost.
	for _, s := range []string{"d", "a", "f", "b"} {
		result := &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`"` + strings.ToUpper(s) + `"`)}
		if s == "a" {
			result.Cost = &types.CostInfo{OutputTokens: 5, OutputCostUSD: 2, TotalCost: 2}
			result.ToolCalls = []types.NestedToolCall{{Name: "compile", Args: json.RawMessage(`{}`), Ran: true}}
		}
		j.finish(t, keyOf(t, resp, "builds["+s+"]"), result)
	}
	j.finish(t, keyOf(t, resp, "builds[c]"), &steps.Result{Status: steps.StatusInterrupted})
	require.NoError(t, wc.Close())

	wc = reopen()
	resp, err = wc.ActiveConversation().Resume(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"builds[c]#2", "builds[e]#1"}, pendingIDs(resp), "retry gives the lost one another attempt")
	assert.InDelta(t, 2, resp.Cost(), 1e-9)

	again, err := wc.ActiveConversation().Resume(ctx) // nothing new
	require.NoError(t, err)
	assert.Equal(t, pendingIDs(resp), pendingIDs(again))
	assert.Zero(t, again.Cost(), "what a step did counts once")
	require.NoError(t, wc.Close())

	for _, s := range []string{"c", "e"} {
		j.finish(t, keyOf(t, resp, "builds["+s+"]"),
			&steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`"` + strings.ToUpper(s) + `"`)})
	}
	wc = reopen()
	t.Cleanup(func() { _ = wc.Close() })
	conv := wc.ActiveConversation()
	resp, err = conv.Resume(ctx)
	require.NoError(t, err)
	assert.Empty(t, resp.PendingSteps())
	assert.JSONEq(t, `"shipped"`, string(resp.CompositionOutput()))
	assert.Equal(t, []any{[]any{"A", "B", "C", "D", "E", "F"}}, shipped)
	assert.Equal(t, 1, listed)
	for key, n := range j.worked {
		assert.Equal(t, 1, n, key)
	}
	calls := map[string]int{}
	for _, c := range evals.ExtractToolCalls(conv.Messages(ctx)) {
		calls[c.ToolName]++
	}
	assert.Equal(t, map[string]int{"list": 1, "compile": 1, "ship": 1}, calls)

	_, err = conv.Resume(ctx)
	require.Error(t, err, "nothing waits")
}

// A step the executor runs in process can wait for an approval. It goes on in
// another process, from where it was.
func TestWithStepExecutor_HeldCallInProcess(t *testing.T) {
	ctx := context.Background()
	store, pending, j := statestore.NewMemoryStore(), sdktools.NewMemoryPendingStore(), newJournal()
	everything := func(*steps.Request) bool { return true }
	provider := &payingProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil)}
	run := &approvalRun{}
	open := func() *Conversation {
		return run.open(t, "agents", provider, WithStateStore(store), WithPendingStore(pending),
			WithConversationID("c"), WithStepExecutor(j.executor(everything)))
	}
	resp, err := open().Send(ctx, `{"who": ["ann", "bob"]}`)
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 2)
	assert.Empty(t, resp.PendingSteps())
	assert.InDelta(t, 2, resp.Cost(), 1e-9)

	conv := open()
	for _, held := range resp.PendingTools() {
		_, err = conv.ResolveTool(ctx, held.ID)
		require.NoError(t, err)
	}
	resp, err = conv.Continue(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `{"paid": {"ann": "c1=paid:ann; c2=looked:ann", "bob": "c1=paid:bob; c2=looked:bob"}}`,
		string(resp.CompositionOutput()))
	assert.InDelta(t, 2, resp.Cost(), 1e-9)
	assert.Equal(t, []string{"looked ann", "looked bob", "looked books", "paid ann", "paid bob"}, run.tools())
}

// brokenExecutor fails, or answers with what it is given.
type brokenExecutor struct {
	result *steps.Result
	err    error
	asked  []string
}

func (e *brokenExecutor) ExecuteStep(
	_ context.Context, req *steps.Request, _ func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	e.asked = append(e.asked, req.Key[strings.Index(req.Key, "/")+1:])
	return e.result, e.err
}

// What the executor says of a step that failed, or that it cannot say, ends the
// run as it should.
func TestWithStepExecutor_Failures(t *testing.T) {
	down := errors.New("journal down")
	for name, tt := range map[string]struct {
		executor brokenExecutor
		want     string
		is       error
		attempts int
	}{
		"journal down":   {brokenExecutor{err: down}, `step executor: journal down`, down, 1},
		"no result":      {brokenExecutor{}, `step executor: no result`, nil, 1},
		"unknown status": {brokenExecutor{result: &steps.Result{Status: "odd"}}, `step executor: unknown status "odd"`, nil, 1},
		"failed":         {brokenExecutor{result: &steps.Result{Status: steps.StatusFailed, Error: "boom"}}, `boom`, nil, 3},
		"failed for good": {brokenExecutor{result: &steps.Result{Status: steps.StatusFailed, Error: "no", Final: true}},
			`no`, nil, 1},
		"at a limit": {brokenExecutor{result: &steps.Result{Status: steps.StatusFailed, Error: "spent", Budget: true}},
			`spent`, ErrBudgetExhausted, 1},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "queue.pack.json")
			require.NoError(t, os.WriteFile(path, []byte(strings.Replace(queuePack,
				`"args": {}},`, `"args": {}, "modifiers": {"retry": {}}},`, 1)), 0o600))
			conv, err := OpenComposition(path, "flow", WithProvider(mock.NewProvider("m", "m", false)),
				WithStepExecutor(&tt.executor))
			require.NoError(t, err)
			t.Cleanup(func() { _ = conv.Close() })
			_, err = conv.Send(context.Background(), `{"services": ["a"]}`)
			require.ErrorContains(t, err, `step "list": `+tt.want)
			if tt.is != nil {
				require.ErrorIs(t, err, tt.is)
			}
			assert.Len(t, tt.executor.asked, tt.attempts)
			assert.True(t, slices.IsSorted(tt.executor.asked), tt.executor.asked)
		})
	}
	_, err := Open("x", "y", WithStepExecutor(nil))
	require.ErrorContains(t, err, "WithStepExecutor: executor must not be nil")
}

// A workflow with nothing saved says so.
func TestResumeWorkflow_NotStarted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(queuePack), 0o600))
	store := statestore.NewMemoryStore()
	require.NoError(t, store.Save(context.Background(), &statestore.ConversationState{ID: "new"}))
	_, err := ResumeWorkflow("new", path, WithStateStore(store), WithProvider(mock.NewProvider("m", "m", false)))
	require.ErrorIs(t, err, ErrWorkflowNotStarted)
}

// failingAfter is an executor whose journal goes down once calls attempts have
// been asked for, as if the process had died there.
type failingAfter struct {
	*journalExecutor
	calls int
}

var errJournalDown = errors.New("journal down")

func (e *failingAfter) ExecuteStep(
	ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	e.mu.Lock()
	down := e.calls == 0
	e.calls--
	e.mu.Unlock()
	if down {
		return nil, errJournalDown
	}
	return e.journalExecutor.ExecuteStep(ctx, req, inProcess)
}

// queueConversation opens the queue pack's composition with executor.
func queueConversation(t *testing.T, executor steps.Executor, opts ...Option) *Conversation {
	t.Helper()
	path := filepath.Join(t.TempDir(), "queue.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(queuePack), 0o600))
	conv, err := OpenComposition(path, "flow", append([]Option{
		WithProvider(mock.NewProvider("m", "m", false)), WithStepExecutor(executor)}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	conv.OnTool("list", func(map[string]any) (any, error) { return "ok", nil })
	conv.OnTool("ship", func(args map[string]any) (any, error) { return args["r"], nil })
	return conv
}

// A process that dies in the first Send leaves nothing in the conversation. The
// same input under the same run ID, from another process, asks for the same keys:
// what had finished is not done again.
func TestWithCompositionRunID_StartsTheSameRunAgain(t *testing.T) {
	ctx := context.Background()
	j := newJournal()
	const input = `{"services": ["a"]}`
	_, err := queueConversation(t, &failingAfter{j.executor(isTool), 1}).
		Send(ctx, input, WithCompositionRunID("order-7"))
	require.ErrorIs(t, err, errJournalDown)

	resp, err := queueConversation(t, j.executor(isTool)).Send(ctx, input, WithCompositionRunID("order-7"))
	require.NoError(t, err)
	require.Len(t, resp.PendingSteps(), 1)
	assert.Equal(t, "order-7/builds[a]#1", resp.PendingSteps()[0].Key)
	assert.Equal(t, map[string]int{"order-7/list#1": 1}, j.worked)

	var last *Response
	for chunk := range queueConversation(t, j.executor(isTool)).Stream(ctx, input, WithCompositionRunID("order-7")) {
		require.NoError(t, chunk.Error)
		if chunk.Type == ChunkDone {
			last = chunk.Message
		}
	}
	require.NotNil(t, last)
	assert.Equal(t, resp.PendingSteps(), last.PendingSteps())
	assert.Equal(t, map[string]int{"order-7/list#1": 1}, j.worked)

	_, err = queueConversation(t, j.executor(isTool)).Send(ctx, input, WithCompositionRunID(""))
	require.ErrorContains(t, err, "WithCompositionRunID: id must not be empty")
}

// An executor that cannot tell ends the Send or Resume it was asked in. The run is
// kept, with the work the host has begun, and resumes once it can.
func TestWithStepExecutor_ResumesAfterAnError(t *testing.T) {
	ctx := context.Background()
	j := newJournal()
	executor := &failingAfter{j.executor(isTool), 2} // list, and one of the builds
	conv := queueConversation(t, executor)
	_, err := conv.Send(ctx, `{"services": ["a", "b"]}`)
	require.ErrorIs(t, err, errJournalDown)

	resp, err := conv.Resume(ctx)
	require.NoError(t, err)
	require.Len(t, resp.PendingSteps(), 2)
	assert.Equal(t, 1, j.worked[resp.PendingSteps()[0].Key[:strings.Index(resp.PendingSteps()[0].Key, "/")]+"/list#1"])

	executor.calls = 0
	_, err = conv.Resume(ctx)
	require.ErrorIs(t, err, errJournalDown)
	for _, s := range resp.PendingSteps() {
		j.finish(t, s.Key, &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`"` + s.StepID + `"`)})
	}
	resp, err = conv.Resume(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `["builds[a]", "builds[b]"]`, string(resp.CompositionOutput()))
}

// Resuming a run in which nothing has changed says so, and leaves the history as
// it was, with a token budget too.
func TestWithStepExecutor_PollingAddsNothing(t *testing.T) {
	for name, opts := range map[string][]Option{"plain": nil, "token budget": {WithTokenBudget(100000)}} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			j := newJournal()
			conv := queueConversation(t, j.executor(isTool), opts...)
			resp, err := conv.Send(ctx, `{"services": ["a", "b"]}`)
			require.NoError(t, err)
			before, pending := len(conv.Messages(ctx)), resp.PendingSteps()
			require.Len(t, pending, 2)
			for range 3 {
				resp, err = conv.Resume(ctx)
				require.NoError(t, err)
				assert.Equal(t, pending, resp.PendingSteps())
			}
			assert.Len(t, conv.Messages(ctx), before)
			for _, s := range pending {
				j.finish(t, s.Key, &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`1`)})
			}
			resp, err = conv.Resume(ctx)
			require.NoError(t, err)
			assert.JSONEq(t, `[1, 1]`, string(resp.CompositionOutput()))
		})
	}
}

// A tool step's approval is asked for before the host is given the step. Once
// approved, the conversation runs it, and the host never sees it.
func TestWithStepExecutor_ToolStepIsApprovedFirst(t *testing.T) {
	ctx := context.Background()
	j, run := newJournal(), &approvalRun{}
	conv := run.open(t, "tool", mock.NewProvider("m", "m", false),
		WithStepExecutor(j.executor(func(*steps.Request) bool { return false })))
	resp, err := conv.Send(ctx, `{"who": "ann"}`)
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 1)
	assert.Empty(t, resp.PendingSteps())
	assert.Empty(t, j.started, "nothing is queued without the approval")
	_, err = conv.ResolveTool(ctx, resp.PendingTools()[0].ID)
	require.NoError(t, err)
	resp, err = conv.Continue(ctx)
	require.NoError(t, err)
	require.Len(t, resp.PendingSteps(), 1)
	assert.Equal(t, "after", resp.PendingSteps()[0].StepID)
	assert.JSONEq(t, `{"at": "paid:ann"}`, string(j.started[resp.PendingSteps()[0].Key].Input))
	assert.Equal(t, []string{"paid ann"}, run.tools())

	j.finish(t, resp.PendingSteps()[0].Key, &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`"seen"`)})
	resp, err = conv.Resume(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"seen"`, string(resp.CompositionOutput()))
	assert.Equal(t, []string{"paid ann"}, run.tools(), "nor is it paid again")
}

// The host is told whether a step it runs in process goes on from a wait.
func TestWithStepExecutor_ContinuesAHeldStep(t *testing.T) {
	ctx := context.Background()
	j := newJournal()
	continues := map[string][]bool{}
	var mu sync.Mutex
	run := &approvalRun{}
	conv := run.open(t, "agents", &payingProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil)},
		WithStepExecutor(j.executor(func(req *steps.Request) bool {
			mu.Lock()
			defer mu.Unlock()
			continues[req.StepID] = append(continues[req.StepID], req.Continues)
			return true
		})))
	resp, err := conv.Send(ctx, `{"who": ["ann"]}`)
	require.NoError(t, err)
	_, err = conv.ResolveTool(ctx, resp.PendingTools()[0].ID)
	require.NoError(t, err)
	_, err = conv.Continue(ctx)
	require.NoError(t, err)
	assert.Equal(t, map[string][]bool{"first": {false}, "each[ann]": {false, true}}, continues)
}

// A streamed A2A turn whose steps are unfinished is not reported complete.
func TestForwardChunks_UnfinishedStepsArePending(t *testing.T) {
	conv := queueConversation(t, newJournal().executor(isTool))
	out := make(chan a2aserver.StreamEvent, 16)
	forwardChunks(conv.Stream(context.Background(), `{"services": ["a"]}`), out)
	close(out)
	var kinds []a2aserver.EventKind
	for e := range out {
		require.NoError(t, e.Error)
		kinds = append(kinds, e.Kind)
	}
	assert.Contains(t, kinds, a2aserver.EventPending)
}

// outcomeLog is an executor that is also told the outcomes the conversation came
// to.
type outcomeLog struct {
	*journalExecutor
	told []string
	err  error
}

func (e *outcomeLog) RecordOutcome(_ context.Context, req *steps.Request, result *steps.Result) error {
	e.told = append(e.told, fmt.Sprintf("%s#%d %s %s%s", req.StepID, req.Attempt, result.Status, string(result.Output), result.Error))
	return e.err
}

// The host's journal is told what an approved tool step came to, before the run
// goes on.
func TestWithStepExecutor_OutcomeOfAnApprovedToolStep(t *testing.T) {
	ctx := context.Background()
	for name, tt := range map[string]struct {
		settle func(*Conversation, string) error
		err    error
		told   string
		want   string
	}{
		"approved": {func(c *Conversation, id string) error { _, err := c.ResolveTool(ctx, id); return err },
			nil, `pay#1 complete "paid:ann"`, ""},
		"rejected": {func(c *Conversation, id string) error { _, err := c.RejectTool(ctx, id, "no"); return err },
			nil, `pay#1 failed tool "pay": tool reported failure: rejected by user`, "rejected by user"},
		"journal down": {func(c *Conversation, id string) error { _, err := c.ResolveTool(ctx, id); return err },
			errJournalDown, `pay#1 complete "paid:ann"`, "step executor: journal down"},
	} {
		t.Run(name, func(t *testing.T) {
			run := &approvalRun{}
			host := &outcomeLog{journalExecutor: newJournal().executor(func(*steps.Request) bool { return false }), err: tt.err}
			conv := run.open(t, "tool", mock.NewProvider("m", "m", false), WithStepExecutor(host))
			resp, err := conv.Send(ctx, `{"who": "ann"}`)
			require.NoError(t, err)
			require.NoError(t, tt.settle(conv, resp.PendingTools()[0].ID))
			_, err = conv.Continue(ctx)
			if tt.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.want)
			}
			assert.Equal(t, []string{tt.told}, host.told)
		})
	}
}

// deferring is a host's tool executor that leaves every call pending, and notes
// the ID and step it saw.
type deferring struct {
	mu   sync.Mutex
	seen map[string]string
	ids  []string // as its context has them
}

func (*deferring) Name() string { return "deferring" }

func (*deferring) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, errors.New("not called")
}

func (d *deferring) ExecuteCallAsync(
	ctx context.Context, _ *tools.ToolDescriptor, call tools.ToolCall,
) (*tools.ToolExecutionResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seen[call.AnswerID] = string(call.Args)
	d.ids = append(d.ids, tools.CallIDFromContext(ctx))
	return &tools.ToolExecutionResult{Status: tools.ToolStatusPending, PendingInfo: &tools.PendingToolInfo{Reason: "r"}}, nil
}

// A host's tool executor that holds a call sees the ID the call is answered by: a
// tool step's, which no model named, and those of two agent steps whose models
// gave theirs the same.
func TestComposition_ExecutorSeesTheIDACallIsAnsweredBy(t *testing.T) {
	ctx := context.Background()
	for name, input := range map[string]string{"tool": `{"who": "ann"}`, "agents": `{"who": ["ann", "bob"]}`} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "approve.pack.json")
			require.NoError(t, os.WriteFile(path, []byte(approvalPack), 0o600))
			host := &deferring{seen: map[string]string{}}
			conv, err := OpenComposition(path, name, WithToolExecutor("pay", host),
				WithProvider(&payingProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil)}))
			require.NoError(t, err)
			t.Cleanup(func() { _ = conv.Close() })
			conv.OnTool("look", func(map[string]any) (any, error) { return "seen", nil })
			resp, err := conv.Send(ctx, input)
			require.NoError(t, err)
			answeredBy := map[string]string{}
			for _, call := range resp.ClientTools() {
				raw, _ := json.Marshal(call.Args)
				answeredBy[call.CallID] = string(raw)
			}
			require.Len(t, answeredBy, map[string]int{"tool": 1, "agents": 2}[name])
			assert.Equal(t, answeredBy, host.seen)
			if name == "agents" {
				assert.Equal(t, []string{"c1", "c1"}, host.ids, "the provider's, as the events and hooks have it")
			} else {
				assert.Contains(t, answeredBy, host.ids[0])
			}
			for id := range answeredBy {
				require.NoError(t, conv.SendToolResult(ctx, id, "ok"))
			}
			resp, err = conv.Resume(ctx)
			require.NoError(t, err)
			assert.Empty(t, resp.ClientTools())
		})
	}
}

// A step's completion is reported once, when it has one: not when the executor
// could not tell, or the turn was cut off.
func TestWithStepExecutor_CutShortStepsAreNotReported(t *testing.T) {
	for name, cancelled := range map[string]bool{"journal down": false, "cancelled": true} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			bus := events.NewEventBus()
			var mu sync.Mutex
			reported := map[string]int{}
			bus.Subscribe(events.EventCompositionStepCompleted, func(e *events.Event) {
				d := e.Data.(*events.CompositionStepCompletedData)
				mu.Lock()
				defer mu.Unlock()
				reported[fmt.Sprintf("%s %v", d.StepID, d.Error)]++
			})
			j := newJournal()
			host := &cutOff{journalExecutor: j.executor(isTool)}
			if cancelled {
				host.cancel = cancel
			}
			conv := queueConversation(t, host, WithEventBus(bus))
			_, err := conv.Send(ctx, `{"services": ["a", "b"]}`)
			if cancelled {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorIs(t, err, errJournalDown)
			}

			ctx = context.Background()
			resp, err := conv.Resume(ctx)
			require.NoError(t, err)
			require.Len(t, resp.PendingSteps(), 2)
			for _, s := range resp.PendingSteps() {
				assert.True(t, strings.HasPrefix(s.Key, host.run+"/"), "the same run goes on")
				j.finish(t, s.Key, &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`1`)})
			}
			resp, err = conv.Resume(ctx)
			require.NoError(t, err)
			assert.JSONEq(t, `[1, 1]`, string(resp.CompositionOutput()))
			bus.Close()
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, map[string]int{"list ": 1, "builds[a] ": 1, "builds[b] ": 1, "builds ": 1, "ship ": 1}, reported)
		})
	}
}

// cutOff fails, or has its caller cancel, the first agent step it is given.
type cutOff struct {
	*journalExecutor
	cancel context.CancelFunc
	run    string
	once   sync.Once
}

func (e *cutOff) ExecuteStep(
	ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	var err error
	if !isTool(req) {
		e.once.Do(func() {
			e.run, err = req.RunID, errJournalDown
			if e.cancel != nil {
				e.cancel()
				<-ctx.Done()
				err = ctx.Err()
			}
		})
	}
	if err != nil {
		return nil, err
	}
	return e.journalExecutor.ExecuteStep(ctx, req, inProcess)
}

// A workflow whose first Send the executor's error ended is there to resume in
// another process.
func TestWithStepExecutor_WorkflowResumesAfterAnError(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "queue.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(queuePack), 0o600))
	store, j := statestore.NewMemoryStore(), newJournal()
	opts := func(e steps.Executor) []Option {
		return []Option{WithProvider(mock.NewProvider("m", "m", false)), WithStateStore(store),
			WithConversationID("run"), WithStepExecutor(e)}
	}
	wc, err := OpenWorkflow(path, opts(&failingAfter{j.executor(isTool), 1})...)
	require.NoError(t, err)
	wc.ActiveConversation().OnTool("list", func(map[string]any) (any, error) { return "ok", nil })
	_, err = wc.Send(ctx, `{"services": ["a"]}`)
	require.ErrorIs(t, err, errJournalDown)
	require.NoError(t, wc.Close())

	wc, err = ResumeWorkflow("run", path, opts(j.executor(isTool))...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	resp, err := wc.ActiveConversation().Resume(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"builds[a]#1"}, pendingIDs(resp))
	assert.Len(t, j.worked, 1)
}

// An error in one step keeps what another had come to: a call that waits for an
// approval still does, and its step goes on from there. So does an answer the
// journal could not be told of.
func TestWithStepExecutor_AnErrorKeepsWhatWaits(t *testing.T) {
	ctx := context.Background()
	run := &approvalRun{}
	host := &outcomeLog{journalExecutor: newJournal().executor(func(*steps.Request) bool { return true })}
	conv := run.open(t, "tool", mock.NewProvider("m", "m", false), WithStepExecutor(host))
	resp, err := conv.Send(ctx, `{"who": "ann"}`)
	require.NoError(t, err)
	_, err = conv.ResolveTool(ctx, resp.PendingTools()[0].ID)
	require.NoError(t, err)
	host.err = errJournalDown
	_, err = conv.Continue(ctx)
	require.ErrorIs(t, err, errJournalDown)
	host.err = nil
	resp, err = conv.Resume(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `"looked:paid:ann"`, string(resp.CompositionOutput()))
	assert.Equal(t, []string{"looked paid:ann", "paid ann"}, run.tools())
	assert.Len(t, host.told, 2)

	var bob sync.Once
	down := errors.New("no")
	run = &approvalRun{}
	continues := []bool{}
	inner := newJournal().executor(func(req *steps.Request) bool {
		if req.StepID == "each[ann]" {
			continues = append(continues, req.Continues)
		}
		return true
	})
	annHeld := make(chan struct{})
	conv = run.open(t, "agents", &payingProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil)},
		WithStepExecutor(stepFunc(func(ctx context.Context, req *steps.Request,
			inProcess func(context.Context) (*steps.Result, error)) (*steps.Result, error) {
			if req.StepID == "each[bob]" {
				var err error
				bob.Do(func() { <-annHeld; err = down })
				if err != nil {
					return nil, err
				}
			}
			result, err := inner.ExecuteStep(ctx, req, inProcess)
			if req.StepID == "each[ann]" && result.Status == steps.StatusPending {
				close(annHeld)
			}
			return result, err
		})))
	_, err = conv.Send(ctx, `{"who": ["ann", "bob"]}`)
	require.ErrorIs(t, err, down)
	resp, err = conv.Resume(ctx)
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 2)
	for _, held := range resp.PendingTools() {
		_, err = conv.ResolveTool(ctx, held.ID)
		require.NoError(t, err)
	}
	resp, err = conv.Continue(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `{"paid": {"ann": "c1=paid:ann; c2=looked:ann", "bob": "c1=paid:bob; c2=looked:bob"}}`,
		string(resp.CompositionOutput()))
	assert.Equal(t, []bool{false, true}, continues)
	assert.Equal(t, []string{"looked ann", "looked bob", "looked books", "paid ann", "paid bob"}, run.tools())
}

type stepFunc func(
	context.Context, *steps.Request, func(context.Context) (*steps.Result, error),
) (*steps.Result, error)

func (f stepFunc) ExecuteStep(
	ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	return f(ctx, req, inProcess)
}

// An A2A client that asks after a task whose steps are unfinished does not start
// the work over. A message that starts another task does start another run.
func TestA2AServer_AMessageGoesOnWithUnfinishedSteps(t *testing.T) {
	ctx := context.Background()
	for name, streamed := range map[string]bool{"sent": false, "streamed": true} {
		t.Run(name, func(t *testing.T) {
			j := newJournal()
			conv := queueConversation(t, j.executor(isTool))
			ts := httptest.NewServer(NewA2AServer(func(string) (a2aserver.Conversation, error) {
				return &streamConvAdapter{convAdapter{c: conv}}, nil
			}).Handler())
			t.Cleanup(ts.Close)
			client := a2a.NewClient(ts.URL)
			say := func(text, taskID string) *a2a.Task {
				req := &a2a.SendMessageRequest{Message: a2a.Message{MessageID: text, ContextID: "c", TaskID: taskID,
					Role: a2a.RoleUser, Parts: []a2a.Part{{Text: a2aTextPtr(text)}}}}
				if !streamed {
					task, err := client.SendMessage(ctx, req)
					require.NoError(t, err)
					return task
				}
				events, err := client.SendMessageStream(ctx, req)
				require.NoError(t, err)
				for ev := range events {
					require.NoError(t, ev.Error)
					if ev.StatusUpdate != nil {
						taskID = ev.StatusUpdate.TaskID
					}
				}
				task, err := client.GetTask(ctx, taskID)
				require.NoError(t, err)
				return task
			}
			first := say(`{"services": ["a"]}`, "")
			assert.Equal(t, a2a.TaskStateInputRequired, first.Status.State)
			again := say("any news?", first.ID)
			assert.Equal(t, first.ID, again.ID)
			assert.Equal(t, a2a.TaskStateInputRequired, again.Status.State)
			require.Len(t, j.started, 2, "list, and one build")
			for key := range j.started {
				if strings.Contains(key, "builds") {
					j.finish(t, key, &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`"built"`)})
				}
			}
			done := say("and now?", first.ID)
			assert.Equal(t, a2a.TaskStateCompleted, done.Status.State)
			assert.JSONEq(t, `["built"]`, orchArtifactText(done.Artifacts))

			other := say(`{"services": ["b"]}`, "")
			assert.Equal(t, a2a.TaskStateInputRequired, other.Status.State)
			newer := say(`{"services": ["x", "y"]}`, "")
			assert.NotEqual(t, other.ID, newer.ID)
			assert.Len(t, conv.waiting(t), 2, "the new task's builds")
		})
	}
}

func (c *Conversation) waiting(t *testing.T) []types.WaitingStep {
	t.Helper()
	return waitingSteps(c.Messages(context.Background()))
}

// Cancelling a turn that runs a composition ends it with the cancellation, not as
// a reply with nothing in it.
func TestComposition_CancelledTurnReturnsTheError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(queuePack), 0o600))
	conv, err := OpenComposition(path, "flow", WithProvider(mock.NewProvider("m", "m", false)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conv.OnTool("list", func(map[string]any) (any, error) { cancel(); return "ok", nil })
	_, err = conv.Send(ctx, `{"services": ["a"]}`)
	require.ErrorIs(t, err, context.Canceled)

	streamCtx, stop := context.WithCancel(context.Background())
	defer stop()
	conv.OnTool("list", func(map[string]any) (any, error) { stop(); return "ok", nil })
	var last StreamChunk
	for chunk := range conv.Stream(streamCtx, `{"services": ["a"]}`) {
		last = chunk
	}
	require.ErrorIs(t, last.Error, context.Canceled)
}
