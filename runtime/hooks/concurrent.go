package hooks

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/internal/superseded"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// IndependentHook is a provider hook whose check only reads what it is given, and
// depends on no other hook's. The Registry runs neighboring ones that are slow at the
// same time. The outcome is that of running them in order: the first in order that does
// not allow the call decides, and later ones have no effect.
//
// A hook is given its own copy of the request and the response, each message included.
// What it changes in them is used only when it decides (ProviderRequest.Replacement,
// ProviderResponse.Message). What the messages point to, such as media, is shared: it is
// only to be read.
type IndependentHook interface {
	ProviderHook
	// Independent returns the hook itself, and whether its check in direction
	// (DirectionInput or DirectionOutput) waits for a service, such as a judge model.
	//
	// A type that embeds an IndependentHook is one too, but is run on its own, in
	// order: self is then the embedded hook and not the one registered.
	//
	// A decision that is not used, because one before it in order decided, has its
	// OnDiscard called. A hook still working then has its context canceled, with the
	// cause ErrSuperseded.
	Independent(direction string) (self ProviderHook, slow bool)
}

// ErrSuperseded is the cause (context.Cause) of the canceled context of an
// IndependentHook whose decision is not needed: one before it in order has decided.
var ErrSuperseded = superseded.Err

// hookCheck is one provider hook's check of a call.
type hookCheck struct {
	hook ProviderHook
	// run checks the call itself, as a hook run in order does.
	run func(ctx context.Context) Decision
	// runOwn returns the check of a copy, and what makes the copy's changes the call's.
	runOwn func() (check func(ctx context.Context) Decision, adopt func())
}

// runHookChecks runs checks in order and returns the first decision that does not allow
// the call, with its hook, or Allow. Neighboring independent hooks run together when at
// least two are slow (runTogether).
func runHookChecks(ctx context.Context, direction string, checks []hookCheck) (Decision, ProviderHook) {
	for len(checks) > 0 {
		n, slow := independentRun(checks, direction)
		run := runInOrder
		if len(slow) > 1 {
			run = func(ctx context.Context, checks []hookCheck) (Decision, ProviderHook) {
				return runTogether(ctx, checks, slow)
			}
		}
		if d, h := run(ctx, checks[:n]); !d.Allow {
			return d, h
		}
		checks = checks[n:]
	}
	return Allow, nil
}

// independentRun is how many of checks, from the first, may run together, and which of
// them are slow. A first that may not run beside another is a run of one.
func independentRun(checks []hookCheck, direction string) (n int, slow map[int]bool) {
	slow = map[int]bool{}
	for i, c := range checks {
		independent, isSlow := independence(c.hook, direction)
		if !independent {
			return max(i, 1), slow
		}
		if isSlow {
			slow[i] = true
		}
	}
	return len(checks), slow
}

// runInOrder runs each check on the call itself, one after another.
func runInOrder(ctx context.Context, checks []hookCheck) (Decision, ProviderHook) {
	for _, c := range checks {
		if d := c.run(ctx); !d.Allow {
			return d, c.hook
		}
	}
	return Allow, nil
}

// independence reports whether h is an IndependentHook, and slow.
func independence(h ProviderHook, direction string) (independent, slow bool) {
	ih, ok := h.(IndependentHook)
	if !ok || !reflect.TypeOf(h).Comparable() {
		return false, false // a hook that cannot be compared with self runs in its place
	}
	self, slow := ih.Independent(direction)
	return self == h, slow
}

// ownCheck is a check running on its own copy of the call.
type ownCheck struct {
	hook   ProviderHook
	adopt  func()
	cancel context.CancelCauseFunc
	done   chan checkResult // has room for the result: the check never waits for a reader
}

type checkResult struct {
	d        Decision
	panicked any
}

// runTogether is runInOrder for independent hooks, of which slow are slow. The quick ones
// run first, in order. When one does not allow the call, the slow ones after it could not
// decide and do not run. Those before it all run at the same time.
func runTogether(ctx context.Context, checks []hookCheck, slow map[int]bool) (Decision, ProviderHook) {
	quick := firstQuickDenial(ctx, checks, slow)
	var running []*ownCheck
	for i := range checks[:quick.at] {
		if slow[i] {
			running = append(running, startOwn(ctx, checks[i]))
		}
	}
	for i, c := range running {
		result := <-c.done
		c.cancel(nil)
		if result.panicked == nil && result.d.Allow {
			continue
		}
		go discard(running[i+1:])
		if result.panicked != nil {
			panic(result.panicked) // as it would have, run in order
		}
		quick.d.discard()
		c.adopt()
		return result.d, c.hook
	}
	quick.adopt()
	return quick.d, quick.hook
}

// quickDenial is the first quick check that did not allow the call: its place, its
// decision, its hook, and what makes its changes the call's.
type quickDenial struct {
	at    int
	d     Decision
	hook  ProviderHook
	adopt func()
}

// firstQuickDenial runs the checks that are not slow, in order, until one does not allow
// the call. When all do, it is a denial of nothing, after the last check: Allow.
func firstQuickDenial(ctx context.Context, checks []hookCheck, slow map[int]bool) quickDenial {
	for i, c := range checks {
		if slow[i] {
			continue
		}
		check, adopt := c.runOwn()
		if d := check(ctx); !d.Allow {
			return quickDenial{at: i, d: d, hook: c.hook, adopt: adopt}
		}
	}
	return quickDenial{at: len(checks), d: Allow, adopt: func() { /* nothing was changed */ }}
}

// startOwn starts c on its own copy of the call.
func startOwn(ctx context.Context, c hookCheck) *ownCheck {
	check, adopt := c.runOwn()
	ownCtx, cancel := context.WithCancelCause(ctx)
	own := &ownCheck{hook: c.hook, adopt: adopt, cancel: cancel, done: make(chan checkResult, 1)}
	go func() {
		var result checkResult
		defer func() {
			result.panicked = recover()
			own.done <- result
		}()
		result.d = check(ownCtx)
	}()
	return own
}

// discard cancels checks whose decisions are not needed, and tells each hook that had
// one. The call does not wait for it: a check may be slow to notice.
func discard(checks []*ownCheck) {
	for _, c := range checks {
		c.cancel(ErrSuperseded)
	}
	for _, c := range checks {
		switch result := <-c.done; {
		case result.panicked != nil:
			logger.Error("provider hook panicked after another had decided",
				"hook", fmt.Sprintf("%T", c.hook), "panic", result.panicked)
		case !result.d.Allow:
			result.d.discard()
		}
	}
}

// discard tells the hook that made d that it is not used.
func (d *Decision) discard() {
	if d.OnDiscard != nil {
		d.OnDiscard()
	}
}

// ownRequest is a copy of req that a hook may change without another seeing it.
func ownRequest(req *ProviderRequest) *ProviderRequest {
	if req == nil {
		return nil
	}
	own := *req
	own.Messages = make([]types.Message, len(req.Messages))
	for i := range req.Messages {
		own.Messages[i] = ownMessage(&req.Messages[i])
	}
	own.Metadata = maps.Clone(req.Metadata)
	return &own
}

// ownMessage is a copy of msg that a hook may change without another seeing it.
func ownMessage(msg *types.Message) types.Message {
	own := *msg
	own.Parts = slices.Clone(msg.Parts)
	own.ToolCalls = slices.Clone(msg.ToolCalls)
	own.Validations = slices.Clone(msg.Validations)
	own.Meta = maps.Clone(msg.Meta)
	return own
}
