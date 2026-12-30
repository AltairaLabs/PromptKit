package hooks

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// checkHook is an independent hook that does check in both directions.
type checkHook struct {
	name  string
	slow  bool
	check func(ctx context.Context, h *checkHook) Decision

	mu        sync.Mutex
	discarded []string
}

func (h *checkHook) Name() string { return h.name }

func (h *checkHook) BeforeCall(ctx context.Context, req *ProviderRequest) Decision {
	d := h.check(ctx, h)
	req.Replacement = h.name // each writes its own, whatever it decides
	return d
}

func (h *checkHook) AfterCall(ctx context.Context, _ *ProviderRequest, resp *ProviderResponse) Decision {
	d := h.check(ctx, h)
	resp.Message.Content = h.name
	return d
}

func (h *checkHook) Independent(string) (ProviderHook, bool) { return h, h.slow }

func (h *checkHook) discard() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.discarded = append(h.discarded, h.name)
}

func (h *checkHook) told() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.discarded...)
}

func allows(context.Context, *checkHook) Decision { return Allow }

func denies(_ context.Context, h *checkHook) Decision {
	d := Enforced(h.name, nil)
	d.OnDiscard = h.discard
	return d
}

// both runs hooks before and after a call, and returns each decision with what the call's
// text became.
func both(t *testing.T, hooks ...ProviderHook) map[string][2]string {
	t.Helper()
	opts := make([]Option, len(hooks))
	for i, h := range hooks {
		opts[i] = WithProviderHook(h)
	}
	r := NewRegistry(opts...)
	out := map[string][2]string{}
	req := &ProviderRequest{}
	d := r.RunBeforeProviderCall(context.Background(), req)
	out["before"] = [2]string{d.Reason, req.Replacement}
	resp := &ProviderResponse{Message: types.Message{Content: "reply"}}
	d = r.RunAfterProviderCall(context.Background(), &ProviderRequest{}, resp)
	out["after"] = [2]string{d.Reason, resp.Message.Content}
	return out
}

// together returns a check that waits until n of them are running.
func together(n int, then func(context.Context, *checkHook) Decision) func(context.Context, *checkHook) Decision {
	var mu sync.Mutex
	waiting, open := 0, make(chan struct{})
	return func(ctx context.Context, h *checkHook) Decision {
		mu.Lock()
		waiting++
		mine := open
		if waiting == n {
			waiting, open = 0, make(chan struct{})
			close(mine)
		}
		mu.Unlock()
		select {
		case <-mine:
			return then(ctx, h)
		case <-time.After(3 * time.Second):
			return Enforced("the others never started", nil)
		}
	}
}

// Slow independent hooks run at the same time, a quick one between them included.
func TestIndependentHooks_SlowOnesRunTogether(t *testing.T) {
	check := together(3, allows)
	slow := func() *checkHook { return &checkHook{slow: true, check: check} }
	got := both(t, slow(), &checkHook{check: allows}, slow(), slow())
	assert.Equal(t, map[string][2]string{"before": {"", ""}, "after": {"", "reply"}}, got,
		"and what they change is not the call's when they allow it")
}

// The first in order that does not allow the call decides, however soon another does, and
// its change to the call is the one used. The others are told.
func TestIndependentHooks_TheFirstInOrderDecides(t *testing.T) {
	late := func(ctx context.Context, h *checkHook) Decision {
		time.Sleep(20 * time.Millisecond)
		return denies(ctx, h)
	}
	for name, tc := range map[string]struct {
		hooks     []*checkHook
		want      string
		discarded string // the hook whose denial is not used
	}{
		"a later one is sooner": {
			[]*checkHook{{name: "a", slow: true, check: allows}, {name: "b", slow: true, check: late}, {name: "c", slow: true, check: denies}},
			"b", "c"},
		"a quick one after it is sooner": {
			[]*checkHook{{name: "a", slow: true, check: allows}, {name: "b", slow: true, check: late}, {name: "c", check: denies}},
			"b", "c"},
		"the quick one, when the slow ones allow": {
			[]*checkHook{{name: "a", slow: true, check: allows}, {name: "b", slow: true, check: allows}, {name: "c", check: denies}},
			"c", ""},
	} {
		t.Run(name, func(t *testing.T) {
			var hooks []ProviderHook
			for _, h := range tc.hooks {
				hooks = append(hooks, h)
			}
			assert.Equal(t, map[string][2]string{"before": {tc.want, tc.want}, "after": {tc.want, tc.want}}, both(t, hooks...))
			for _, h := range tc.hooks {
				var want []string
				if h.name == tc.discarded {
					want = []string{h.name, h.name}
				}
				assert.Eventually(t, func() bool { return assert.ObjectsAreEqual(want, h.told()) },
					2*time.Second, time.Millisecond, h.name)
			}
		})
	}
}

// A slow hook after a quick one that blocks the call could not decide, and does not run.
func TestIndependentHooks_AQuickBlockSparesTheSlowAfterIt(t *testing.T) {
	never := func(context.Context, *checkHook) Decision { panic("must not run") }
	got := both(t, &checkHook{name: "quick", check: denies},
		&checkHook{name: "s1", slow: true, check: never}, &checkHook{name: "s2", slow: true, check: never})
	assert.Equal(t, map[string][2]string{"before": {"quick", "quick"}, "after": {"quick", "quick"}}, got)
}

// A hook still working when one before it decides is canceled, and not waited for.
func TestIndependentHooks_TheRestAreCanceled(t *testing.T) {
	causes := make(chan error, 2)
	started := make(chan struct{}, 2)
	first := &checkHook{name: "first", slow: true, check: func(ctx context.Context, h *checkHook) Decision {
		<-started
		return denies(ctx, h)
	}}
	stuck := make(chan struct{})
	defer close(stuck)
	second := &checkHook{slow: true, check: func(ctx context.Context, _ *checkHook) Decision {
		started <- struct{}{}
		<-ctx.Done()
		causes <- context.Cause(ctx)
		<-stuck // slow to stop
		return Allow
	}}
	got := both(t, first, second)
	assert.Equal(t, "first", got["after"][0])
	for range 2 {
		select {
		case cause := <-causes:
			require.ErrorIs(t, cause, ErrSuperseded)
		case <-time.After(2 * time.Second):
			t.Fatal("the second hook was not canceled")
		}
	}
}

// orderedHook is no IndependentHook, and notes when it runs.
type orderedHook struct {
	checkHookBase
	ran func()
}

type checkHookBase struct{}

func (checkHookBase) Name() string                                          { return "ordered" }
func (checkHookBase) BeforeCall(context.Context, *ProviderRequest) Decision { return Allow }

func (h orderedHook) AfterCall(_ context.Context, _ *ProviderRequest, resp *ProviderResponse) Decision {
	h.ran()
	resp.Message.Content += "!"
	return Allow
}

// embeddingHook embeds an independent hook and overrides what it does.
type embeddingHook struct {
	*checkHook
	ran func()
}

func (h embeddingHook) AfterCall(_ context.Context, _ *ProviderRequest, resp *ProviderResponse) Decision {
	h.ran()
	resp.Message.Content += "?"
	return Allow
}

// Any other hook runs alone in its place in the order, on the call itself: after every
// hook before it, and before every hook after it.
func TestIndependentHooks_OthersKeepTheirPlace(t *testing.T) {
	var mu sync.Mutex
	var order []string
	note := func(what string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, what)
	}
	slow := func(name string) *checkHook {
		return &checkHook{name: name, slow: true, check: func(context.Context, *checkHook) Decision {
			note("slow")
			return Allow
		}}
	}
	r := NewRegistry(WithProviderHook(slow("a")), WithProviderHook(slow("b")),
		WithProviderHook(orderedHook{ran: func() { note("ordered") }}),
		WithProviderHook(embeddingHook{checkHook: slow("e"), ran: func() { note("embedding") }}),
		WithProviderHook(slow("c")), WithProviderHook(slow("d")))
	resp := &ProviderResponse{Message: types.Message{Content: "reply"}}
	require.True(t, r.RunAfterProviderCall(context.Background(), nil, resp).Allow)
	assert.Equal(t, []string{"slow", "slow", "ordered", "embedding", "slow", "slow"}, order)
	assert.Equal(t, "reply!?", resp.Message.Content)
}

// A hook that panics does so in the caller, as it does run in order.
func TestIndependentHooks_APanicIsTheCallers(t *testing.T) {
	boom := errors.New("boom")
	r := NewRegistry(WithProviderHook(&checkHook{slow: true, check: allows}),
		WithProviderHook(&checkHook{slow: true, check: func(context.Context, *checkHook) Decision { panic(boom) }}))
	assert.PanicsWithValue(t, boom, func() {
		r.RunAfterProviderCall(context.Background(), nil, &ProviderResponse{})
	})
}

// valueHook is an independent hook that cannot be compared.
type valueHook struct {
	checkHookBase
	words []string
}

func (h valueHook) AfterCall(_ context.Context, _ *ProviderRequest, resp *ProviderResponse) Decision {
	resp.Message.Content += h.words[0]
	return Allow
}

func (h valueHook) Independent(string) (ProviderHook, bool) { return h, true }

func TestIndependentHooks_AnUncomparableHookRunsInItsPlace(t *testing.T) {
	r := NewRegistry(WithProviderHook(valueHook{words: []string{"1"}}), WithProviderHook(valueHook{words: []string{"2"}}))
	resp := &ProviderResponse{}
	require.True(t, r.RunAfterProviderCall(context.Background(), nil, resp).Allow)
	assert.Equal(t, "12", resp.Message.Content)
}

// writingHook marks the first message it is given, wherever a message can be marked.
type writingHook struct{ checkHookBase }

func (h *writingHook) Independent(string) (ProviderHook, bool) { return h, true }

func (h *writingHook) AfterCall(_ context.Context, req *ProviderRequest, resp *ProviderResponse) Decision {
	for _, msg := range []*types.Message{&req.Messages[0], &resp.Message} {
		msg.Meta["seen"] = true
		msg.ToolCalls[0].Name = "changed"
	}
	req.Metadata["seen"] = true
	return Allow
}

// Hooks that run together may write to what they are given: each has its own (the race
// detector sees it otherwise), and the call's is as it was.
func TestIndependentHooks_EachHasItsOwnCopy(t *testing.T) {
	msg := func() types.Message {
		return types.Message{Meta: map[string]any{"a": 1}, ToolCalls: []types.MessageToolCall{{Name: "look"}}}
	}
	req := &ProviderRequest{Messages: []types.Message{msg()}, Metadata: map[string]any{"b": 2}}
	resp := &ProviderResponse{Message: msg()}
	r := NewRegistry(WithProviderHook(&writingHook{}), WithProviderHook(&writingHook{}), WithProviderHook(&writingHook{}))
	require.True(t, r.RunAfterProviderCall(context.Background(), req, resp).Allow)
	assert.Equal(t, &ProviderRequest{Messages: []types.Message{msg()}, Metadata: map[string]any{"b": 2}}, req)
	assert.Equal(t, &ProviderResponse{Message: msg()}, resp)
}
