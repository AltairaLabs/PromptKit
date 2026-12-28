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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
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
}

func newJournal() *journal {
	return &journal{started: map[string]steps.Request{}, results: map[string][]byte{}, worked: map[string]int{}}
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

func (e *journalExecutor) StepStarted(key string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, ok := e.started[key]
	return ok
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
	if begun && !mine {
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
