package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// lockedModel is a model that several members ask at once.
type lockedModel struct {
	*teamScripts
	mu sync.Mutex
}

func (m *lockedModel) PredictWithTools(ctx context.Context, req providers.PredictionRequest, o providers.ProviderTools, c string) (providers.PredictionResponse, []types.MessageToolCall, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.teamScripts.PredictWithTools(ctx, req, o, c)
}

// quiet is a host that only keeps the team.
type quiet struct {
	mu   sync.Mutex
	team *teamhost.Team
}

func (q *quiet) Start(_ context.Context, t *teamhost.Team, _ []team.Due) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.team == nil {
		q.team = t
	}
	return nil
}

func (*quiet) Wake(context.Context, string, []team.Due) error { return nil }

func (*quiet) Stop(context.Context, string, []team.Member) error { return nil }

func (*quiet) Ended(context.Context, string) error { return nil }

// A call that waits on the board is not among what the conversation waits for.
func TestTeamHost_HeldCallsAreOnTheBoardOnly(t *testing.T) {
	model := newTeamScripts(heldLook())
	store := sdktools.NewMemoryPendingStore()
	h := newTeamInstances(t, teamPack, func(...Option) []Option { return []Option{WithProvider(model), WithPendingStore(store)} })
	conv, ran := h.instance(), 0
	conv.OnToolAsync("look", func(map[string]any) sdktools.PendingResult { return sdktools.PendingResult{Reason: "ask"} },
		func(map[string]any) (any, error) { ran++; return "a disk", nil })
	_, err := conv.Send(t.Context(), `{"goal":"Find it."}`)
	require.NoError(t, err)
	work := func() {
		for len(h.queue) > 0 {
			due := h.queue[0]
			h.queue = h.queue[1:]
			_, err := conv.RunTeamMember(t.Context(), h.job(due))
			require.NoError(t, err)
		}
	}
	work()
	held, err := h.board.Held(t.Context(), h.id)
	require.NoError(t, err)
	require.Len(t, held, 1)
	pend, err := store.List(t.Context(), conv.ID())
	require.NoError(t, err)
	assert.Empty(t, pend, "docs: they are not in PendingTools()")
	model.turns["solve/worker-1"] = model.turns["solve/worker-1"][1:]
	h.tell(&team.Command{ID: "yes", Kind: team.DoDecide, Target: held[0].Call.ID, Decision: &team.Decision{}})
	work()
	resp, err := conv.Resume(t.Context())
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"seen"}`, string(resp.CompositionOutput()))
	pend, _ = store.List(t.Context(), conv.ID())
	assert.Empty(t, pend, "the team has ended")
	assert.Equal(t, 1, ran)
}

// One conversation runs many members at once, while it is resumed, and as it is sent something new.
func TestTeamHost_ManyOnOneConversation(t *testing.T) {
	turns := map[string][]mock.Turn{"solve/lead-1": {
		does("team__add", map[string]any{"role": "worker", "tasks": []string{"a", "b", "c", "d"}}), does("team__wait", nil),
	}, "solve/worker-1": {{Content: "Idle."}}}
	for i := 2; i <= 5; i++ {
		turns[fmt.Sprintf("solve/worker-%d", i)] = []mock.Turn{does("look", nil),
			does("team__close", map[string]any{"task_id": fmt.Sprintf("lead-1/post-%d", i-1), "outcome": "done"}), {Content: "Done."}}
	}
	model, q := &lockedModel{teamScripts: newTeamScripts(turns)}, &quiet{}
	h := newTeamInstances(t, teamPack, nil)
	conv, err := OpenComposition(h.pack, h.name, WithProvider(model), WithTeam(h.board, WithTeamConversations(h.store), WithTeamHost(q)))
	require.NoError(t, err)
	defer conv.Close()
	var looks atomic.Int32
	conv.OnTool("look", func(map[string]any) (any, error) { looks.Add(1); return "x", nil })
	// The lead only waits, so the team stalls once the tasks are closed.
	onlyStalled := func(err error) {
		if err != nil {
			assert.ErrorContains(t, err, stage.ErrTeamStalled.Error())
		}
	}
	_, err = conv.Send(t.Context(), `{"goal":"Find it."}`)
	require.NoError(t, err)
	id := q.team.Request.Key
	raw, _ := json.Marshal(q.team)
	for range 6 {
		due, err := h.board.Due(t.Context(), id)
		require.NoError(t, err)
		var wg sync.WaitGroup
		for _, d := range membersDue(&team.Result{Wake: due}) {
			var tm teamhost.Team
			require.NoError(t, json.Unmarshal(raw, &tm))
			wg.Go(func() {
				_, err := conv.RunTeamMember(context.Background(), &teamhost.Job{Team: &tm, Member: d})
				assert.NoError(t, err)
			})
		}
		wg.Go(func() { _, err := conv.Resume(context.Background()); onlyStalled(err) })
		wg.Wait()
	}
	assert.Equal(t, 4, int(looks.Load()), "each worker once")
	var wg sync.WaitGroup
	wg.Go(func() { _, err := conv.Send(context.Background(), `{"goal":"Again."}`); assert.NoError(t, err) })
	wg.Go(func() {
		_, _ = conv.RunTeamMember(context.Background(), &teamhost.Job{Team: q.team, Member: team.Due{Member: "lead-1", Role: "lead", Number: 1}})
	})
	wg.Wait()
}

// With a ledger the run has what its team cost, wherever the members ran.
func TestTeamHost_TheRunHasTheCost(t *testing.T) {
	mustEnd(t)
	model := newAgentModel(func(_ string, _ []string) (string, []types.MessageToolCall, error) {
		return "", []types.MessageToolCall{{ID: "f", Name: "team__finish", Args: []byte(`{"output":{"answer":"no"}}`)}}, nil
	})
	h := newTeamInstances(t, teamPack, nil)
	h.pack, h.name = stepsWithAgents(t), "team"
	ledger := teamhost.NewMemoryLedger()
	open := func() *Conversation {
		conv, err := OpenComposition(h.pack, h.name, WithProvider(model), WithSkipSchemaValidation(),
			WithTeam(h.board, WithTeamConversations(h.store), WithTeamHost(h), WithTeamLedger(ledger)))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conv.Close() })
		return conv
	}
	conv := open()
	_, err := conv.Send(t.Context(), `{"q":"go"}`)
	require.NoError(t, err)
	_, err = open().RunTeamMember(t.Context(), h.job(h.queue[0]))
	require.NoError(t, err)
	resp, err := conv.Resume(t.Context())
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"no"}`, string(resp.CompositionOutput()))
	assert.InDelta(t, 0.01, resp.Cost(), 1e-9)
}
