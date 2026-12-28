package eventlog

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/inbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// lists is a store whose next reads and writes can fail, or be preceded by another
// process's.
type lists struct {
	*statestore.MemoryStore
	loadErr, appendErr error
	before             func()
	loads              int
	failLoad           int
}

func (s *lists) LoadList(ctx context.Context, id, name string) ([][]byte, error) {
	s.loads++
	if s.loadErr != nil && s.loads >= s.failLoad {
		return nil, s.loadErr
	}
	return s.MemoryStore.LoadList(ctx, id, name)
}

func (s *lists) AppendList(ctx context.Context, id, name string, items [][]byte) error {
	if s.appendErr != nil {
		return s.appendErr
	}
	if before := s.before; before != nil {
		s.before = nil
		before()
	}
	return s.MemoryStore.AppendList(ctx, id, name, items)
}

func waitingStep(id string) *composition.Step {
	return &composition.Step{ID: id, Kind: composition.KindAwaitEvent, Event: "go", PayloadSchema: "s.json"}
}

func newLog(steps ...*composition.Step) (*Log, *lists) {
	store := &lists{MemoryStore: statestore.NewMemoryStore()}
	return &Log{Store: store, Composition: &composition.Composition{Version: 1, Steps: steps},
		Resolve: func(string) (json.RawMessage, error) { return json.RawMessage(`{"type": "integer"}`), nil }}, store
}

// paused is a history that ends in run r, which waits for the steps.
func paused(steps ...types.WaitingStep) []types.Message {
	raw, _ := json.Marshal(steps)
	return []types.Message{{Role: "user"}, {Role: "assistant", Meta: map[string]any{types.MetaWaitingSteps: string(raw)}},
		{Role: "tool"}}
}

func waits(id string) types.WaitingStep { return types.WaitingStep{Run: "r", StepID: id, Event: "go"} }

func delivery(id, step, payload string) *inbox.Delivery {
	return &inbox.Delivery{ID: id, Event: "go", Step: step, Payload: json.RawMessage(payload)}
}

func TestAccept(t *testing.T) {
	ctx := context.Background()
	log, store := newLog(waitingStep("a"), waitingStep("b"))
	history := paused(waits("a"), types.WaitingStep{Run: "r", StepID: "host"}, waits("b"))
	require.ErrorIs(t, log.Accept(ctx, "c", nil, delivery("1", "", "1")), inbox.ErrRejected, "nothing waits")
	require.ErrorIs(t, log.Accept(ctx, "c", history, delivery("1", "", "1")), inbox.ErrRejected, "two wait")
	require.ErrorIs(t, log.Accept(ctx, "c", history, delivery("1", "host", "1")), inbox.ErrRejected, "the host's own")
	require.NoError(t, log.Accept(ctx, "c", history, delivery("1", "a", "1")))
	require.NoError(t, log.Accept(ctx, "c", history, delivery("1", "a", "1")), "a repeat")
	require.ErrorIs(t, log.Accept(ctx, "c", history, delivery("2", "a", "2")), inbox.ErrRejected, "it has its event")
	require.NoError(t, log.Accept(ctx, "c", history, delivery("3", "", "3")), "b alone waits")

	accepted, err := log.Accepted(ctx, "c")
	require.NoError(t, err)
	assert.Equal(t, []inbox.Accepted{
		{Run: "r", Step: "a", Event: "go", ID: "1", Payload: json.RawMessage(`1`)},
		{Run: "r", Step: "b", Event: "go", ID: "3", Payload: json.RawMessage(`3`)},
	}, accepted)
	assert.Equal(t, map[string]json.RawMessage{"a": json.RawMessage(`1`), "b": json.RawMessage(`3`)}, Given(accepted, "r"))
	assert.Empty(t, Given(accepted, "other"))
	items, err := store.MemoryStore.LoadList(ctx, "c", listName)
	require.NoError(t, err)
	assert.Len(t, items, 2)
}

// Of two that are stored for a step at the same moment the first was accepted, and
// the other stays rejected when it is sent again.
func TestAccept_Race(t *testing.T) {
	ctx := context.Background()
	log, store := newLog(waitingStep("a"))
	history := paused(waits("a"))
	store.before = func() { require.NoError(t, log.Accept(ctx, "c", history, delivery("1", "", "1"))) }
	err := log.Accept(ctx, "c", history, delivery("2", "", "2"))
	require.ErrorIs(t, err, inbox.ErrRejected)
	require.ErrorContains(t, err, `step "a" has been given another`)
	require.ErrorIs(t, log.Accept(ctx, "c", history, delivery("2", "", "2")), inbox.ErrRejected)
	accepted, err := log.Accepted(ctx, "c")
	require.NoError(t, err)
	assert.Equal(t, map[string]json.RawMessage{"a": json.RawMessage(`1`)}, Given(accepted, "r"))
}

func TestAccept_StoreErrors(t *testing.T) {
	ctx := context.Background()
	history := paused(waits("a"))
	down := errors.New("down")
	for _, failLoad := range []int{1, 2} {
		log, store := newLog(waitingStep("a"))
		store.loadErr, store.failLoad = down, failLoad
		require.ErrorIs(t, log.Accept(ctx, "c", history, delivery("1", "", "1")), down, "load %d", failLoad)
	}
	log, store := newLog(waitingStep("a"))
	store.appendErr = down
	require.ErrorIs(t, log.Accept(ctx, "c", history, delivery("1", "", "1")), down)
	require.ErrorIs(t, log.Copy(ctx, "c", "f"), down)
	store.appendErr = nil
	require.NoError(t, store.MemoryStore.AppendList(ctx, "c", listName, [][]byte{[]byte("{")}))
	_, err := log.Accepted(ctx, "c")
	require.ErrorContains(t, err, "reading the accepted events: ")
	require.Error(t, log.Copy(ctx, "c", "f"))
}

// What the pack at hand cannot check is not accepted.
func TestWaits_Refuses(t *testing.T) {
	log, _ := newLog(waitingStep("a"))
	_, _, err := log.Waits(paused(waits("gone")), nil)
	require.ErrorIs(t, err, stage.ErrCompositionChanged)
	require.ErrorContains(t, err, `step "gone"`)

	changed := paused(waits("a"))
	changed[1].Meta[types.MetaCompositionRun] = `{"id": "r", "definition": "another"}`
	_, _, err = log.Waits(changed, nil)
	require.ErrorIs(t, err, stage.ErrCompositionChanged)

	missing := errors.New("missing")
	log.Resolve = func(string) (json.RawMessage, error) { return nil, missing }
	_, _, err = log.Waits(paused(waits("a")), nil)
	require.ErrorIs(t, err, missing)
	run, waiting, err := log.Waits([]types.Message{{Role: "assistant"}}, nil)
	require.NoError(t, err)
	assert.Empty(t, run)
	assert.Empty(t, waiting)
}

// A fork has the events of what it was forked from, and none of an earlier fork that
// had its ID.
func TestCopy(t *testing.T) {
	ctx := context.Background()
	log, _ := newLog(waitingStep("a"), waitingStep("b"))
	history := paused(waits("a"), waits("b"))
	require.NoError(t, log.Accept(ctx, "c", history, delivery("1", "a", "1")))
	for range 2 {
		require.NoError(t, log.Copy(ctx, "c", "fork"))
		accepted, err := log.Accepted(ctx, "fork")
		require.NoError(t, err)
		assert.Equal(t, map[string]json.RawMessage{"a": json.RawMessage(`1`)}, Given(accepted, "r"))
		require.NoError(t, log.Accept(ctx, "fork", history, delivery("2", "b", "2")))
	}

	plain, store := newLog(&composition.Step{ID: "t", Kind: composition.KindTool})
	store.appendErr = errors.New("not called")
	require.NoError(t, plain.Copy(ctx, "c", "fork"))
}

func TestCheck(t *testing.T) {
	noLists := struct{ statestore.Store }{statestore.NewMemoryStore()}
	nested := &composition.Step{ID: "p", Kind: composition.KindParallel, Branches: []*composition.Step{waitingStep("a")}}
	log, _ := newLog(&composition.Step{ID: "t", Kind: composition.KindTool}, nested)
	assert.True(t, log.Awaits())
	require.NoError(t, log.Check())
	log.Store = noLists
	require.ErrorIs(t, log.Check(), ErrNoStore)
	_, err := log.Accepted(context.Background(), "c")
	require.ErrorIs(t, err, ErrNoStore)
	require.ErrorIs(t, log.append(context.Background(), "c"), ErrNoStore)

	plain, _ := newLog(&composition.Step{ID: "t", Kind: composition.KindTool})
	plain.Store = noLists
	assert.False(t, plain.Awaits())
	require.NoError(t, plain.Check())
	assert.False(t, (&Log{}).Awaits())
}

// A step takes no event once its time has run out.
func TestAccept_Deadline(t *testing.T) {
	ctx := context.Background()
	log, _ := newLog(waitingStep("a"))
	late, inTime := waits("a"), waits("a")
	late.Deadline, inTime.Deadline = time.Now().Add(-time.Second), time.Now().Add(time.Hour)
	require.ErrorIs(t, log.Accept(ctx, "c", paused(late), delivery("1", "", "1")), inbox.ErrRejected)
	require.NoError(t, log.Accept(ctx, "c", paused(inTime), delivery("1", "", "1")))
}

// A turn is given what its run's steps have, and what waited when it paused, unless the
// history ends in another run.
func TestBegin(t *testing.T) {
	ctx := context.Background()
	log, store := newLog(waitingStep("a"), waitingStep("b"))
	history := paused(waits("a"), waits("b"))
	require.NoError(t, log.Accept(ctx, "c", history, delivery("1", "a", "1")))
	given, waiting, err := log.Begin(ctx, "c", "r", history)
	require.NoError(t, err)
	assert.Equal(t, map[string]json.RawMessage{"a": json.RawMessage(`1`)}, given)
	require.Len(t, waiting, 1)
	assert.Equal(t, "b", waiting[0].Step)

	given, waiting, err = log.Begin(ctx, "c", "next", history)
	require.NoError(t, err)
	assert.Empty(t, given)
	assert.Empty(t, waiting)
	log.Resolve = nil
	_, waiting, err = log.Begin(ctx, "c", "r", history)
	require.NoError(t, err, "the turn itself comes to the step")
	assert.Empty(t, waiting)
	store.loadErr = errors.New("down")
	_, _, err = log.Begin(ctx, "c", "r", history)
	require.ErrorIs(t, err, store.loadErr)
}
