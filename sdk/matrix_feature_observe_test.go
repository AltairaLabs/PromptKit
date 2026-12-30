package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/metrics"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage/local"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// The observe group: what a round leaves behind for the host to observe —
// events, the state store, recordings, session hooks, evals, metrics, the
// caller and origin a tool executor sees, stored media and message ids.

// mxObsvUser is the user id the events feature opens with.
const mxObsvUser = "mx-user"

// mxObsvCellState is what a feature keeps for its cell between opts, late and
// check, keyed by the cell's env.
type mxObsvCellState struct {
	mu        sync.Mutex
	evStore   *mxObsvEventStore
	hook      *mxObsvSessionHook
	evalHook  *mxObsvEvalHook
	registry  *prometheus.Registry
	collector *metrics.Collector
	origin    *mxObsvOriginExec
	mediaBase string
	chart     []byte
	idsBefore []string
}

var mxObsvCells sync.Map // *mxEnv -> *mxObsvCellState

func mxObsvState(env *mxEnv) *mxObsvCellState {
	v, _ := mxObsvCells.LoadOrStore(env, &mxObsvCellState{})
	return v.(*mxObsvCellState)
}

// mxObsvReply is the round's final reply: the realtime session answers
// "done", the unary provider "ok". A composition's reply is its output as
// JSON ("\"ok\""), which the entry returned.
func mxObsvReply(obs *mxObs) string {
	if obs.duplex {
		return "done"
	}
	if obs.text == `"ok"` {
		return obs.text
	}
	return "ok"
}

// mxObsvWeatherPack defines and offers the pack tool weather.
func mxObsvWeatherPack(p mxPack) {
	p.defineTool("weather", map[string]any{"description": "Weather",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}}})
	p.addTools("weather")
}

// mxObsvWeatherHandler runs weather after Open.
func mxObsvWeatherHandler(_ *testing.T, _ *mxEnv, conv *Conversation) {
	conv.OnTool("weather", func(args map[string]any) (any, error) {
		return map[string]any{"city": args["city"], "sky": "clear"}, nil
	})
}

// mxObsvWeatherCall is the model's call to weather on the round under test.
var mxObsvWeatherCall = types.MessageToolCall{ID: "mx-obsv-w", Name: "weather", Args: []byte(`{"city":"Oslo"}`)}

const mxObsvWeatherResult = `{"city":"Oslo","sky":"clear"}`

// mxObsvStored is the conversation's stored messages.
func mxObsvStored(t *testing.T, env *mxEnv, id string) []types.Message {
	t.Helper()
	state, err := env.store.Load(context.Background(), id)
	if err != nil || state == nil {
		return nil
	}
	return state.Messages
}

// mxObsvTurnMsg is a stored message, reduced to what the features assert.
type mxObsvTurnMsg struct {
	Role    string
	Text    string
	Calls   []string
	Result  string
	ResultN string
}

func mxObsvReduce(msgs []types.Message) []mxObsvTurnMsg {
	out := make([]mxObsvTurnMsg, 0, len(msgs))
	for i := range msgs {
		m := &msgs[i]
		r := mxObsvTurnMsg{Role: m.Role}
		for _, c := range m.ToolCalls {
			r.Calls = append(r.Calls, c.ID)
		}
		if m.ToolResult != nil {
			r.Result = m.ToolResult.ID
			r.ResultN = mxObsvCompact(m.ToolResult.GetTextContent())
		} else {
			r.Text = m.GetContent()
		}
		out = append(out, r)
	}
	return out
}

// mxObsvCompact is s, compacted when it is JSON.
func mxObsvCompact(s string) string {
	var b bytes.Buffer
	if json.Compact(&b, []byte(s)) != nil {
		return s
	}
	return b.String()
}

// mxObsvRoundTail is the stored tail the round under test leaves: the
// model's call to weather, its answer, and the reply.
func mxObsvRoundTail(obs *mxObs) []mxObsvTurnMsg {
	return []mxObsvTurnMsg{
		{Role: "assistant", Calls: []string{mxObsvWeatherCall.ID}},
		{Role: "tool", Result: mxObsvWeatherCall.ID, ResultN: mxObsvWeatherResult},
		{Role: "assistant", Text: mxObsvReply(obs)},
	}
}

// mxObsvTail returns msgs from the stored message that holds the call id.
func mxObsvTail(msgs []mxObsvTurnMsg, callID string) []mxObsvTurnMsg {
	for i, m := range msgs {
		if slices.Contains(m.Calls, callID) {
			return msgs[i:]
		}
	}
	return nil
}

// mxObsvTurns is how many turns the conversation has completed: the replies
// (assistant messages that call no tool) its store holds. A turn ends with
// one reply, whatever its rounds, steps or input (text, or audio the store
// may hold no transcript of).
func mxObsvTurns(t *testing.T, obs *mxObs) int {
	n := 0
	for _, m := range mxObsvStored(t, obs.env, obs.conv.ID()) {
		if m.Role == "assistant" && len(m.ToolCalls) == 0 {
			n++
		}
	}
	return n
}

// The round's provider-call and tool-call events are published on the bus,
// carrying the conversation ID and the user ID set with WithUserID.
var _ = mxRegister(&mxFeature{
	name:  "events carry the conversation and user",
	pack:  mxObsvWeatherPack,
	opts:  func(*testing.T, *mxEnv) []Option { return []Option{WithUserID(mxObsvUser)} },
	late:  mxObsvWeatherHandler,
	calls: []types.MessageToolCall{mxObsvWeatherCall},
	check: func(t *testing.T, obs *mxObs) {
		type tag struct {
			Type, Conv, User, Tool, Call, Status string
		}
		want := tag{Type: string(events.EventToolCallCompleted), Conv: obs.conv.ID(), User: mxObsvUser,
			Tool: "weather", Call: mxObsvWeatherCall.ID, Status: "complete"}
		var got []tag
		require.Eventually(t, func() bool {
			got = got[:0]
			for _, e := range obs.env.seen() {
				if d, ok := e.Data.(*events.ToolCallEventData); ok && e.Type == events.EventToolCallCompleted &&
					d.CallID == mxObsvWeatherCall.ID {
					got = append(got, tag{Type: string(e.Type), Conv: e.ConversationID, User: e.UserID,
						Tool: d.ToolName, Call: d.CallID, Status: d.Status})
				}
			}
			return len(got) > 0
		}, mxWait, mxTick, "tool.call.completed was never published for the round's call")
		assert.Equal(t, []tag{want}, got, "one tool.call.completed for the call, tagged with the conversation and user")

		if obs.duplex {
			return
		}
		type pc struct{ Conv, User string }
		of := func(calls []pc, conv string) []pc {
			var out []pc
			for _, c := range calls {
				if c.Conv == conv {
					out = append(out, c)
				}
			}
			return out
		}
		var calls []pc
		require.Eventually(t, func() bool {
			calls = calls[:0]
			for _, e := range obs.env.seen() {
				if e.Type == events.EventProviderCallCompleted {
					calls = append(calls, pc{Conv: e.ConversationID, User: e.UserID})
				}
			}
			return len(of(calls, obs.conv.ID())) >= len(obs.rounds)
		}, mxWait, mxTick, "a provider.call.completed for every round")
		// Another agent of a multi-agent session shares the bus: its calls
		// carry its own conversation.
		wantCalls := make([]pc, len(obs.rounds))
		for i := range wantCalls {
			wantCalls[i] = pc{Conv: obs.conv.ID(), User: mxObsvUser}
		}
		assert.Equal(t, wantCalls, of(calls, obs.conv.ID()),
			"every round's provider call is tagged with the conversation and user")
		for _, c := range calls {
			assert.Equal(t, mxObsvUser, c.User, "every provider call is tagged with the user")
		}
	},
})

// mxObsvOf are the items of s whose Conv is conv.
func mxObsvOf[T interface{ conv() string }](s []T, conv string) []T {
	var out []T
	for _, v := range s {
		if v.conv() == conv {
			out = append(out, v)
		}
	}
	return out
}

// mxObsvComposedTail is what a composition turn stores: the caller's input
// and the composition's output. Its steps' tool calls are not part of the
// turn's transcript (docs architecture/runtime-tools-mcp.md,
// types.MetaPresentedOutputs).
func mxObsvComposedTail(obs *mxObs) []mxObsvTurnMsg {
	return []mxObsvTurnMsg{{Role: "user", Text: "ada"}, {Role: "assistant", Text: mxObsvReply(obs)}}
}

// mxObsvWantTail is the stored tail the round under test leaves, and the tail
// of stored msgs to compare with it.
func mxObsvWantTail(obs *mxObs, msgs []mxObsvTurnMsg) (want, tail []mxObsvTurnMsg) {
	if obs.env.is("composition") {
		return mxObsvComposedTail(obs), mxObsvLast(msgs, 2)
	}
	return mxObsvRoundTail(obs), mxObsvTail(msgs, mxObsvWeatherCall.ID)
}

// After the round the state store holds the model's call, its answer and the
// reply, in that order, at the end of the conversation.
var _ = mxRegister(&mxFeature{
	name:  "state store holds the round",
	pack:  mxObsvWeatherPack,
	late:  mxObsvWeatherHandler,
	calls: []types.MessageToolCall{mxObsvWeatherCall},
	check: func(t *testing.T, obs *mxObs) {
		stored := func() ([]mxObsvTurnMsg, []mxObsvTurnMsg) {
			return mxObsvWantTail(obs, mxObsvReduce(mxObsvStored(t, obs.env, obs.conv.ID())))
		}
		assert.Eventually(t, func() bool { return assert.ObjectsAreEqual(stored()) }, mxWait, mxTick,
			"the store ends with the round")
		want, tail := stored()
		assert.Equal(t, want, tail)
	},
})

// mxObsvEventStore is an in-memory events.EventStore. (FileEventStore refuses
// the cell's conversation IDs: they hold "/", from the test name.)
type mxObsvEventStore struct {
	mu  sync.Mutex
	all []*events.Event
}

func (s *mxObsvEventStore) Append(_ context.Context, e *events.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.all = append(s.all, e)
	return nil
}

func (s *mxObsvEventStore) OnEvent(e *events.Event) {
	if e.SessionID != "" {
		_ = s.Append(context.Background(), e)
	}
}

func (s *mxObsvEventStore) Query(_ context.Context, f *events.EventFilter) ([]*events.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*events.Event
	for _, e := range s.all {
		if f.SessionID == "" || e.SessionID == f.SessionID {
			out = append(out, e)
		}
	}
	return out, nil
}

func (*mxObsvEventStore) QueryRaw(context.Context, *events.EventFilter) ([]*events.StoredEvent, error) {
	return nil, nil
}

func (s *mxObsvEventStore) Stream(context.Context, string) (<-chan *events.Event, error) {
	ch := make(chan *events.Event)
	close(ch)
	return ch, nil
}

func (*mxObsvEventStore) Close() error { return nil }

// With WithEventStore and WithRecording, the store records the round's
// messages (message.created, written by the recording stage) and its tool
// call (from the bus), under the conversation's session.
var _ = mxRegister(&mxFeature{
	name: "WithEventStore and WithRecording record the round",
	pack: mxObsvWeatherPack,
	opts: func(t *testing.T, env *mxEnv) []Option {
		store := &mxObsvEventStore{}
		mxObsvState(env).evStore = store
		return []Option{WithEventStore(store), WithRecording(nil)}
	},
	late:  mxObsvWeatherHandler,
	calls: []types.MessageToolCall{mxObsvWeatherCall},
	check: func(t *testing.T, obs *mxObs) {
		store := mxObsvState(obs.env).evStore
		type rec struct{ Role, Content, Result string }
		want := []rec{
			{Role: "tool", Result: mxObsvWeatherCall.ID},
			{Role: "assistant", Content: mxObsvReply(obs)},
		}
		if obs.env.is("composition") {
			// A composition step's tool result is not part of the turn's
			// transcript (mxObsvComposedTail): the turn records its output.
			want = want[1:]
		}
		var got []rec
		var toolDone bool
		assert.Eventually(t, func() bool {
			evs, err := store.Query(context.Background(), &events.EventFilter{SessionID: obs.conv.ID()})
			if err != nil {
				return false
			}
			got, toolDone = nil, false
			for _, e := range evs {
				switch d := e.Data.(type) {
				case *events.MessageCreatedData:
					if d.ToolResult != nil && d.ToolResult.ID == mxObsvWeatherCall.ID {
						got = append(got, rec{Role: d.Role, Result: d.ToolResult.ID})
					} else if d.Role == "assistant" && d.Content == mxObsvReply(obs) {
						got = append(got, rec{Role: d.Role, Content: d.Content})
					}
				case *events.ToolCallEventData:
					if e.Type == events.EventToolCallCompleted && d.CallID == mxObsvWeatherCall.ID {
						toolDone = true
					}
				}
			}
			return toolDone && assert.ObjectsAreEqual(want, mxObsvLast(got, len(want)))
		}, mxWait, mxTick, "the event store records the round")
		assert.True(t, toolDone, "the event store holds the call's tool.call.completed")
		assert.Equal(t, want, mxObsvLast(got, len(want)), "the event store holds the round's messages")
	},
})

func mxObsvLast[T any](s []T, n int) []T {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// With WithMessageLog the round is written through the message log; the save
// stage then appends nothing itself, so the log holds the round only if the
// write-through ran.
var _ = mxRegister(&mxFeature{
	name: "WithMessageLog writes the round through",
	pack: mxObsvWeatherPack,
	opts: func(t *testing.T, env *mxEnv) []Option {
		log, ok := env.store.(statestore.MessageLog)
		require.True(t, ok, "the cell's store is a MessageLog")
		return []Option{WithMessageLog(log)}
	},
	late:  mxObsvWeatherHandler,
	calls: []types.MessageToolCall{mxObsvWeatherCall},
	check: func(t *testing.T, obs *mxObs) {
		log := obs.env.store.(statestore.MessageLog)
		logged := func() ([]mxObsvTurnMsg, []mxObsvTurnMsg) {
			msgs, err := log.LogLoad(context.Background(), obs.conv.ID(), 0)
			if err != nil {
				return nil, []mxObsvTurnMsg{{Role: "error", Text: err.Error()}}
			}
			return mxObsvWantTail(obs, mxObsvReduce(msgs))
		}
		assert.Eventually(t, func() bool { return assert.ObjectsAreEqual(logged()) }, mxWait, mxTick,
			"the message log ends with the round")
		want, tail := logged()
		assert.Equal(t, want, tail)
	},
})

// mxObsvSessionHook records every OnSessionUpdate.
type mxObsvSessionHook struct {
	mu      sync.Mutex
	updates []mxObsvUpdate
}

type mxObsvUpdate struct {
	TurnIndex int
	Conv      string
	Last      string
}

func (u mxObsvUpdate) conv() string { return u.Conv }

func (*mxObsvSessionHook) Name() string { return "mx-obsv-session" }
func (*mxObsvSessionHook) OnSessionStart(context.Context, hooks.SessionEvent) error {
	return nil
}
func (*mxObsvSessionHook) OnSessionEnd(context.Context, hooks.SessionEvent) error { return nil }
func (h *mxObsvSessionHook) OnSessionUpdate(_ context.Context, e hooks.SessionEvent) error {
	// The session the update reports: Conversation.ID. (A fork's events
	// carry the parent's ConversationID, from the config it shares.)
	u := mxObsvUpdate{TurnIndex: e.TurnIndex, Conv: e.SessionID}
	if n := len(e.Messages); n > 0 {
		u.Last = e.Messages[n-1].GetContent()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.updates = append(h.updates, u)
	return nil
}

func (h *mxObsvSessionHook) seen() []mxObsvUpdate {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.updates)
}

// A session hook sees each completed turn once, numbered 1, 2, ... in order,
// with the turn's reply last in its transcript: a held turn is reported once,
// when it completes, not when it is held.
var _ = mxRegister(&mxFeature{
	name: "WithSessionHook sees the turn",
	pack: mxObsvWeatherPack,
	opts: func(_ *testing.T, env *mxEnv) []Option {
		// One hook per cell: an entry that opens twice (a reopened or
		// resumed conversation) reports both conversations' turns to it.
		st := mxObsvState(env)
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.hook == nil {
			st.hook = &mxObsvSessionHook{}
		}
		return []Option{WithSessionHook(st.hook)}
	},
	late:  mxObsvWeatherHandler,
	calls: []types.MessageToolCall{mxObsvWeatherCall},
	check: func(t *testing.T, obs *mxObs) {
		h := mxObsvState(obs.env).hook
		// The condition's goroutine can outlive a failed Eventually: it
		// writes only its own locals, and the check reads afresh after.
		assert.Eventually(t, func() bool {
			turns := mxObsvTurns(t, obs)
			got := mxObsvOf(h.seen(), obs.conv.ID())
			return len(got) > 0 && got[len(got)-1].Last == mxObsvReply(obs) && got[len(got)-1].TurnIndex >= turns
		}, mxWait, mxTick, "the hook never saw the round's reply: %+v", h.seen())
		turns := mxObsvTurns(t, obs)
		got := mxObsvOf(h.seen(), obs.conv.ID())
		require.Positive(t, turns, "the conversation had a turn")
		require.NotEmpty(t, got, "the hook saw the conversation's turns")
		// The updates for this conversation are its last len(got) turns, in
		// order: a conversation that carries turns it did not run (a fork,
		// one reopened from the store, a workflow's next state) numbers its
		// own after them ("TurnIndex is the number of completed turns",
		// docs sdk/how-to/hooks/custom-hooks.md).
		want := make([]mxObsvUpdate, 0, len(got))
		for i := range got {
			want = append(want, mxObsvUpdate{TurnIndex: turns - len(got) + 1 + i, Conv: obs.conv.ID()})
			if i < len(got)-1 {
				got[i].Last = ""
			}
		}
		want[len(want)-1].Last = mxObsvReply(obs)
		assert.Equal(t, want, got, "one update per completed turn, numbered in order, the last with the round's reply")
	},
})

// mxObsvEvalPackType is the type of the pack's every-turn eval.
const mxObsvEvalPackType = "mx_obsv_stub"

// mxObsvEvalHandler scores every turn 1.
type mxObsvEvalHandler struct{}

func (mxObsvEvalHandler) Type() string { return mxObsvEvalPackType }
func (mxObsvEvalHandler) Eval(context.Context, *evals.EvalContext, map[string]any) (*evals.EvalResult, error) {
	score := 1.0
	return &evals.EvalResult{Score: &score}, nil
}

// mxObsvEvalHook records each eval result's eval, turn and output.
type mxObsvEvalHook struct {
	mu   sync.Mutex
	seen []mxObsvEvalRun
}

type mxObsvEvalRun struct {
	EvalID string
	Turn   int
	Output string
	Conv   string
}

func (r mxObsvEvalRun) conv() string { return r.Conv }

func (*mxObsvEvalHook) Name() string { return "mx-obsv-eval" }
func (h *mxObsvEvalHook) OnEvalResult(_ context.Context, def *evals.EvalDef, ec *evals.EvalContext, _ *evals.EvalResult) {
	h.mu.Lock()
	defer h.mu.Unlock()
	conv := ec.SessionID
	if conv == "" {
		conv = ec.ConversationID
	}
	h.seen = append(h.seen, mxObsvEvalRun{EvalID: def.ID, Turn: ec.TurnIndex, Output: ec.CurrentOutput, Conv: conv})
}

func (h *mxObsvEvalHook) runs() []mxObsvEvalRun {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.seen)
}

// The pack's every-turn eval runs once for each completed turn, the round's
// turn included, and the eval hook sees each result with the turn's index
// (0-based) and its reply.
var _ = mxRegister(&mxFeature{
	name: "pack evals and WithEvalHook run for the turn",
	pack: func(p mxPack) {
		mxObsvWeatherPack(p)
		p["evals"] = []any{map[string]any{"id": "mx-obsv-turn", "type": mxObsvEvalPackType, "trigger": "every_turn"}}
	},
	opts: func(_ *testing.T, env *mxEnv) []Option {
		reg := evals.NewEvalTypeRegistry()
		reg.Register(mxObsvEvalHandler{})
		// One hook per cell, as the session hook's.
		st := mxObsvState(env)
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.evalHook == nil {
			st.evalHook = &mxObsvEvalHook{}
		}
		return []Option{WithEvalRegistry(reg), WithEvalHook(st.evalHook)}
	},
	late:  mxObsvWeatherHandler,
	calls: []types.MessageToolCall{mxObsvWeatherCall},
	check: func(t *testing.T, obs *mxObs) {
		h := mxObsvState(obs.env).evalHook
		require.Eventually(t, func() bool {
			turns := mxObsvTurns(t, obs)
			got := mxObsvOf(h.runs(), obs.conv.ID())
			// Wait for the run of the conversation's last turn: an earlier
			// turn's reply can be the same text.
			return turns > 0 && len(got) > 0 && got[len(got)-1].Output == mxObsvReply(obs) &&
				got[len(got)-1].Turn >= turns-1
		}, mxWait, mxTick, "the turn's eval never ran")
		turns := mxObsvTurns(t, obs)
		got := mxObsvOf(h.runs(), obs.conv.ID())
		// This conversation's runs are its last len(got) turns, 0-based, in
		// order: turns it carries but did not run are counted before them.
		want := make([]mxObsvEvalRun, 0, len(got))
		for i := range got {
			want = append(want, mxObsvEvalRun{EvalID: "mx-obsv-turn", Turn: turns - len(got) + i, Conv: obs.conv.ID()})
			if i < len(got)-1 {
				got[i].Output = ""
			}
		}
		want[len(want)-1].Output = mxObsvReply(obs)
		assert.Equal(t, want, got, "the eval ran once per turn, the last on the round's reply")
	},
})

// mxObsvCounter sums the samples of the counter family name whose labels
// include labels.
func mxObsvCounter(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	var sum float64
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			have := map[string]string{}
			for _, lp := range m.GetLabel() {
				have[lp.GetName()] = lp.GetValue()
			}
			match := true
			for k, v := range labels {
				if have[k] != v {
					match = false
				}
			}
			if match {
				sum += m.GetCounter().GetValue()
			}
		}
	}
	return sum
}

// mxObsvProviderCalls is the number of provider calls the cell's bus saw, in
// every conversation on it.
func mxObsvProviderCalls(env *mxEnv) int {
	n := 0
	for _, e := range env.seen() {
		if e.Type == events.EventProviderCallCompleted || e.Type == events.EventProviderCallFailed {
			n++
		}
	}
	return n
}

// With WithMetrics the round's tool call and its provider calls are counted.
var _ = mxRegister(&mxFeature{
	name: "WithMetrics records the round",
	pack: mxObsvWeatherPack,
	opts: func(_ *testing.T, env *mxEnv) []Option {
		// One collector per cell: an entry that opens twice (Resume from the
		// store) counts both conversations' calls in it.
		st := mxObsvState(env)
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.collector == nil {
			st.registry = prometheus.NewRegistry()
			st.collector = metrics.NewCollector(metrics.CollectorOpts{Registerer: st.registry, Namespace: "mx"})
		}
		return []Option{WithMetrics(st.collector, nil)}
	},
	late:  mxObsvWeatherHandler,
	calls: []types.MessageToolCall{mxObsvWeatherCall},
	check: func(t *testing.T, obs *mxObs) {
		reg := mxObsvState(obs.env).registry
		tool := map[string]string{"tool": "weather", "status": "success"}
		assert.Eventually(t, func() bool {
			return mxObsvCounter(t, reg, "mx_tool_calls_total", tool) >= 1
		}, mxWait, mxTick, "the round's tool call is counted")
		assert.InDelta(t, 1.0, mxObsvCounter(t, reg, "mx_tool_calls_total", tool), 0, "the call is counted once")
		if obs.duplex {
			return
		}
		// The collector is the cell's, so it counts every conversation's
		// calls: a multi-agent session's member round runs the entry's
		// rounds too. Each provider call on the bus is counted once.
		want := float64(len(obs.rounds))
		assert.Eventually(t, func() bool {
			if n := float64(mxObsvProviderCalls(obs.env)); n > want {
				want = n
			}
			return mxObsvCounter(t, reg, "mx_provider_requests_total", nil) >= want
		}, mxWait, mxTick, "every provider call is counted")
		assert.InDelta(t, want, mxObsvCounter(t, reg, "mx_provider_requests_total", nil), 0,
			"one provider request per provider call")
	},
})

// mxObsvOriginExec is a host CallExecutor that records the caller and origin
// of each call it runs.
type mxObsvOriginExec struct {
	mu   sync.Mutex
	seen []mxObsvOrigin
}

type mxObsvOrigin struct {
	Caller types.Caller
	Origin tools.CallOrigin
}

func (*mxObsvOriginExec) Name() string { return "mx-obsv-origin" }
func (e *mxObsvOriginExec) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, assert.AnError // a call must arrive through ExecuteCall
}
func (e *mxObsvOriginExec) ExecuteCall(
	_ context.Context, _ *tools.ToolDescriptor, call tools.ToolCall,
) (json.RawMessage, []types.ContentPart, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seen = append(e.seen, mxObsvOrigin{Caller: call.Caller, Origin: call.Origin})
	return json.RawMessage(`{"ok":true}`), nil, nil
}

func (e *mxObsvOriginExec) calls() []mxObsvOrigin {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.seen)
}

var mxObsvCaller = types.Caller{ID: "mx-caller", Claims: map[string]any{"tier": "gold"}}

// The host's executor, registered after Open, sees who the conversation acts
// for (WithCaller) and the session and conversation the call is made in
// (tools.ToolCall.Origin).
var _ = mxRegister(&mxFeature{
	name: "tool executor sees the caller and origin",
	pack: func(p mxPack) { p.addTools("whoami") },
	opts: func(*testing.T, *mxEnv) []Option { return []Option{WithCaller(mxObsvCaller)} },
	late: func(t *testing.T, env *mxEnv, conv *Conversation) {
		e := &mxObsvOriginExec{}
		mxObsvState(env).origin = e
		reg := conv.ToolRegistry()
		reg.RegisterExecutor(e)
		if _, err := reg.GetTool("whoami"); err != nil {
			require.NoError(t, reg.Register(&tools.ToolDescriptor{
				Name: "whoami", Description: "Who am I", Mode: e.Name(),
				InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
			}))
		}
	},
	calls: []types.MessageToolCall{mxCall("mx-obsv-who", "whoami", `{}`)},
	check: func(t *testing.T, obs *mxObs) {
		e := mxObsvState(obs.env).origin
		require.NotNil(t, e, "late ran")
		calls := e.calls()
		for i := range calls { // a composition's step also names its attempt, under a run's random ID
			if obs.env.is("composition") {
				assert.Regexp(t, `^[^/]+/[^/]+#1$`, calls[i].Origin.StepAttempt)
				assert.Contains(t, calls[i].Origin.CallKey, calls[i].Origin.StepAttempt+"/call")
				calls[i].Origin.StepAttempt, calls[i].Origin.CallKey = "", ""
			}
		}
		assert.Equal(t, []mxObsvOrigin{{Caller: mxObsvCaller,
			Origin: tools.CallOrigin{SessionID: obs.conv.ID(), ConversationID: obs.conv.ID()}}}, calls,
			"the executor ran the call once, for the caller, in the conversation")
		assert.JSONEq(t, `{"ok":true}`, obs.results["mx-obsv-who"], "the model gets the executor's answer")
	},
})

// mxObsvChartManifest is a mock tool chart that presents the file at %s.
const mxObsvChartManifest = `apiVersion: promptkit.altairalabs.ai/v1alpha1
kind: Tool
metadata:
  name: chart
spec:
  description: Draw a chart
  mode: mock
  input_schema:
    type: object
    properties: {}
  output_schema:
    type: object
  mock_result: {drawn: true}
  mock_outputs:
    - file: "FILE"
`

// A mock tool registered after Open whose output is a file has it stored in
// WithMediaStorage's storage, under the conversation, and presents the
// stored reference (tool.output.presented).
var _ = mxRegister(&mxFeature{
	name: "WithMediaStorage stores a tool's file output",
	pack: func(p mxPack) { p.addTools("chart") },
	opts: func(t *testing.T, env *mxEnv) []Option {
		st := mxObsvState(env)
		st.mediaBase = t.TempDir()
		store, err := local.NewFileStore(local.FileStoreConfig{
			BaseDir: st.mediaBase, Organization: storage.OrganizationByConversation,
		})
		require.NoError(t, err)
		return []Option{WithMediaStorage(store)}
	},
	late: func(t *testing.T, env *mxEnv, conv *Conversation) {
		st := mxObsvState(env)
		st.chart = []byte("\x89PNG\r\n\x1a\nmx chart")
		file := filepath.Join(t.TempDir(), "chart.png")
		require.NoError(t, os.WriteFile(file, st.chart, 0o600))
		reg := conv.ToolRegistry()
		if _, err := reg.GetTool("chart"); err == nil {
			return
		}
		require.NoError(t, reg.LoadToolFromBytes("chart.yaml",
			[]byte(strings.Replace(mxObsvChartManifest, "FILE", filepath.ToSlash(file), 1))))
	},
	calls: []types.MessageToolCall{mxCall("mx-obsv-chart", "chart", `{}`)},
	check: func(t *testing.T, obs *mxObs) {
		st := mxObsvState(obs.env)
		var outs []types.PresentedOutput
		require.Eventually(t, func() bool {
			outs = nil
			for _, e := range obs.env.seen() {
				if d, ok := e.Data.(*events.ToolOutputPresentedData); ok && d.CallID == "mx-obsv-chart" {
					outs = append(outs, d.Output)
				}
			}
			return len(outs) > 0
		}, mxWait, mxTick, "the call never presented its output")
		require.Len(t, outs, 1)
		ref := outs[0].ID
		assert.Equal(t, types.PresentedOutput{ID: ref, Filename: "chart.png", MIMEType: "image/png",
			SizeBytes: int64(len(st.chart))}, outs[0])
		assert.True(t, strings.HasPrefix(ref, "conversations/"+strings.ReplaceAll(obs.conv.ID(), "/", "_")+"/"),
			"the output is filed under the conversation: %q", ref)
		onDisk, err := os.ReadFile(filepath.Join(st.mediaBase, filepath.FromSlash(ref)))
		require.NoError(t, err)
		assert.Equal(t, st.chart, onDisk, "the storage holds the file's bytes")
		assert.JSONEq(t, `{"drawn":true}`, obs.results["mx-obsv-chart"], "the model gets the mock's result")
	},
})

// Every stored message has a stable id of its own: the messages stored before
// the round keep theirs, and the round's are new and distinct.
var _ = mxRegister(&mxFeature{
	name: "stored message ids stay stable",
	pack: mxObsvWeatherPack,
	late: func(t *testing.T, env *mxEnv, conv *Conversation) {
		mxObsvWeatherHandler(t, env, conv)
		ids := []string{}
		for _, m := range mxObsvStored(t, env, conv.ID()) {
			ids = append(ids, m.ID())
		}
		mxObsvState(env).idsBefore = ids
	},
	calls: []types.MessageToolCall{mxObsvWeatherCall},
	check: func(t *testing.T, obs *mxObs) {
		var stored []types.Message
		require.Eventually(t, func() bool {
			stored = mxObsvStored(t, obs.env, obs.conv.ID())
			return len(stored) > 0 && stored[len(stored)-1].GetContent() == mxObsvReply(obs)
		}, mxWait, mxTick, "the round was never stored")
		ids := make([]string, 0, len(stored))
		seen := map[string]int{}
		for i := range stored {
			id := stored[i].ID()
			assert.NotEmpty(t, id, "stored message %d (%s) has an id", i, stored[i].Role)
			if prev, dup := seen[id]; dup && id != "" {
				t.Errorf("stored messages %d and %d share the id %q", prev, i, id)
			}
			seen[id] = i
			ids = append(ids, id)
		}
		before := mxObsvState(obs.env).idsBefore
		require.LessOrEqual(t, len(before), len(ids), "the store kept the messages it held before the round")
		assert.Equal(t, before, ids[:len(before)], "messages stored before the round keep their ids")
	},
})
