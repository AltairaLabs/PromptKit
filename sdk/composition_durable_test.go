package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
)

const durablePack = `{
	"id": "durable", "name": "durable", "version": "v1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {"p": {"id": "p", "name": "p", "version": "v1.0.0", "system_template": "Work."}},
	"workflow": {"version": 1, "entry": "s", "states": {
		"s": {"orchestration": "composition", "composition": "flow", "terminal": true}}},
	"compositions": {"flow": {"version": 1, "durable": true, "output": "ship", "steps": [
		{"id": "build", "kind": "prompt", "prompt_task": "p", "input": "${input.change}"},
		{"id": "approval", "kind": "await_event", "event": "approved", "payload_schema": "approval.json"},
		{"id": "ship", "kind": "prompt", "prompt_task": "p", "input": "${approval.output.approver}"}]}}
}`

func writeDurablePack(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "approval.json"), []byte(approvalSchema), 0o600))
	path := filepath.Join(dir, "durable.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(durablePack), 0o600))
	return path
}

func inProcess(*steps.Request) bool { return true }

// durableKeeper is an executor that keeps all a durable run needs.
type durableKeeper struct{ *fastClock }

func newDurableKeeper() durableKeeper { return durableKeeper{newFastClock(time.Minute)} }

func (durableKeeper) RecordOutcome(context.Context, *steps.Request, *steps.Result) error { return nil }

// Every way to open a pack with a durable composition refuses it, unless the host says
// that its runs survive a restart and has an executor that can keep them. A pack one
// conversation was allowed to open stays refused for the next.
func TestWithDurableCompositions_Opening(t *testing.T) {
	path := writeDurablePack(t)
	keeper, store := newDurableKeeper(), statestore.NewMemoryStore()
	base := []Option{WithProvider(mock.NewProvider("m", "m", false))}
	allowed := append(base[:1:1], WithStepExecutor(keeper), WithDurableCompositions(), WithStateStore(store))
	open := map[string]func(...Option) error{
		"Open": func(opts ...Option) error {
			conv, err := Open(path, "p", opts...)
			if err == nil {
				_ = conv.Close()
			}
			return err
		},
		"OpenComposition": func(opts ...Option) error {
			conv, err := OpenComposition(path, "flow", opts...)
			if err == nil {
				_ = conv.Close()
			}
			return err
		},
		"OpenWorkflow": func(opts ...Option) error {
			wc, err := OpenWorkflow(path, opts...)
			if err == nil {
				_ = wc.Close()
			}
			return err
		},
	}
	for name, open := range open {
		t.Run(name, func(t *testing.T) {
			const refused = `compositions["flow"]: durable: true is not supported by this runtime (RFC 0019)`
			require.ErrorContains(t, open(base...), refused)
			require.NoError(t, open(allowed...))
			require.ErrorContains(t, open(base...), refused, "after it was opened with the option")
			require.ErrorContains(t, open(append(base[:1:1], WithStepExecutor(keeper))...), refused)
			require.ErrorContains(t, open(append(base[:1:1], WithDurableCompositions())...),
				"WithDurableCompositions requires WithStepExecutor")
			require.ErrorContains(t,
				open(append(base[:1:1], WithStepExecutor(newJournal().executor(inProcess)), WithDurableCompositions())...),
				"WithDurableCompositions: the step executor does not implement steps.ClockKeeper")
			require.ErrorContains(t,
				open(append(base[:1:1], WithStepExecutor(newFastClock(time.Minute)), WithDurableCompositions())...),
				"WithDurableCompositions: the step executor does not implement steps.OutcomeRecorder")
			require.ErrorContains(t,
				open(append(base[:1:1], WithStepExecutor(keeper), WithDurableCompositions())...),
				"WithDurableCompositions requires WithStateStore")
		})
	}
}

// ValidatePackWithOptions answers as opening would, and a use of the pack that runs no
// composition does not need the option.
func TestWithDurableCompositions_OtherUses(t *testing.T) {
	path := writeDurablePack(t)
	_, err := ValidatePackWithOptions(path, false)
	require.ErrorContains(t, err, "durable: true is not supported")
	_, err = ValidatePackWithOptions(path, false, WithDurableCompositions())
	require.ErrorContains(t, err, "WithDurableCompositions requires WithStepExecutor")
	issues, err := ValidatePackWithOptions(path, false,
		WithStepExecutor(newDurableKeeper()), WithDurableCompositions())
	require.NoError(t, err)
	assert.NotContains(t, fmt.Sprint(issues), "is not durable")

	tmpl, err := LoadTemplate(path)
	require.NoError(t, err)
	conv, err := tmpl.Open("p", WithProvider(mock.NewProvider("m", "m", false)))
	require.NoError(t, err)
	require.NoError(t, conv.Close())
}

// A durable run ends as it should when the process is lost before the run first
// pauses, and again while it waits. No step is done twice.
func TestWithDurableCompositions_RunSurvivesRestarts(t *testing.T) {
	ctx := boundedContext(t)
	path, store, keeper := writeDurablePack(t), statestore.NewMemoryStore(), newDurableKeeper()
	input := `{"change": "c1"}`
	open := func(p *workingProvider) *Conversation {
		conv, err := OpenComposition(path, "flow", WithProvider(p), WithStateStore(store), WithConversationID("c"),
			WithStepExecutor(keeper), WithDurableCompositions())
		require.NoError(t, err)
		t.Cleanup(func() { _ = conv.Close() })
		return conv
	}
	// The first process finished build, and was lost before anything else was stored.
	keeper.results["order-7/build#1"] = []byte(`{"status": "complete", "output": "built before the crash"}`)
	keeper.started["order-7/build#1"] = steps.Request{}

	p := newWorkingProvider()
	resp, err := open(p).Send(ctx, input, WithCompositionRunID("order-7"))
	require.NoError(t, err)
	require.Len(t, resp.PendingSteps(), 1)
	assert.Equal(t, "order-7/approval#1", resp.PendingSteps()[0].Key)
	assert.Zero(t, keeper.worked["order-7/build#1"], "build was not done again")

	conv := open(p) // another process
	require.NoError(t, conv.DeliverEvent(ctx, EventDelivery{ID: "d", Event: "approved", Payload: map[string]any{"approver": "sam"}}))
	conv = open(p) // and another
	resp, err = conv.Resume(ctx)
	require.NoError(t, err)
	assert.Empty(t, resp.PendingSteps())
	var out string
	require.NoError(t, json.Unmarshal(resp.CompositionOutput(), &out))
	assert.Equal(t, "SAM", out)
	assert.Equal(t, 1, keeper.worked["order-7/ship#1"])
}
