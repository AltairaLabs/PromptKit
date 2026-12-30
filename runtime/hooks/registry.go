package hooks

import (
	"context"
	"errors"
	"fmt"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// Registry holds registered hooks and provides chain-execution methods.
// A nil *Registry is safe to use: all Run* methods return Allow / nil.
type Registry struct {
	providerHooks     []ProviderHook
	toolHooks         []ToolHook
	sessionHooks      []SessionHook
	chunkInterceptors []chunkInterceptor   // cached from providerHooks that intercept chunks
	resultRewriters   []ToolResultRewriter // cached from toolHooks that implement ToolResultRewriter
}

// EmitterAware is implemented by hooks that report their own events. A hook
// cannot build an emitter for itself: the session and conversation IDs the
// events must carry are only known once the conversation exists, long after
// hooks are compiled from the pack.
//
// The provider stage constructor holds both the emitter and the hook registry,
// so it joins the two.
type EmitterAware interface {
	SetEmitter(*events.Emitter)
}

// SetEmitter hands the emitter to every registered provider hook that wants
// one. Hooks that do not implement EmitterAware are untouched. Nil-safe on both
// the receiver and the emitter.
func (r *Registry) SetEmitter(e *events.Emitter) {
	if r == nil || e == nil {
		return
	}
	for _, h := range r.providerHooks {
		if aware, ok := h.(EmitterAware); ok {
			aware.SetEmitter(e)
		}
	}
}

// Option configures a Registry during construction.
type Option func(*Registry)

// WithProviderHook registers a provider hook.
func WithProviderHook(h ProviderHook) Option {
	return func(r *Registry) {
		r.providerHooks = append(r.providerHooks, h)
		if ci, ok := asChunkInterceptor(h); ok {
			r.chunkInterceptors = append(r.chunkInterceptors, ci)
		}
	}
}

// WithToolHook registers a tool hook.
func WithToolHook(h ToolHook) Option {
	return func(r *Registry) {
		r.toolHooks = append(r.toolHooks, h)
		if rw, ok := h.(ToolResultRewriter); ok {
			r.resultRewriters = append(r.resultRewriters, rw)
		}
	}
}

// WithSessionHook registers a session hook.
func WithSessionHook(h SessionHook) Option {
	return func(r *Registry) {
		r.sessionHooks = append(r.sessionHooks, h)
	}
}

// NewRegistry creates a Registry with the given options.
func NewRegistry(opts ...Option) *Registry {
	r := &Registry{}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// IsEmpty returns true if no hooks are registered.
func (r *Registry) IsEmpty() bool {
	if r == nil {
		return true
	}
	return len(r.providerHooks) == 0 && len(r.toolHooks) == 0 && len(r.sessionHooks) == 0
}

// BlockMessager is an optional ProviderHook interface for a hook that knows,
// before it fires, the messages it replaces a blocked turn with. A voice
// pipeline renders them as speech at session start, so the caller hears one
// without waiting.
type BlockMessager interface {
	BlockMessages() []string
}

// BlockMessages collects the messages of the provider hooks that implement
// BlockMessager, each once, in registration order. Messages a hook decides
// only when it fires are not among them.
func (r *Registry) BlockMessages() []string {
	if r == nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, h := range r.providerHooks {
		bm, ok := h.(BlockMessager)
		if !ok {
			continue
		}
		for _, msg := range bm.BlockMessages() {
			if msg != "" && !seen[msg] {
				seen[msg] = true
				out = append(out, msg)
			}
		}
	}
	return out
}

// HasProviderHooks reports whether any provider hook is registered.
func (r *Registry) HasProviderHooks() bool {
	return r != nil && len(r.providerHooks) > 0
}

// --- Provider hooks ---

// Log messages for a non-Allow provider hook decision. Enforced and Deny are
// different outcomes and must not read alike: Enforced is a guardrail doing its
// job (the provider call is skipped before the call, or the response is replaced
// after it), the round loop stops, and the pipeline continues. Deny aborts
// the pipeline with a HookDeniedError.
const (
	msgEnforcedBeforeCall = "provider hook enforced before-call: provider call skipped, canned turn substituted"
	msgDeniedBeforeCall   = "provider hook denied before-call"
	msgEnforcedAfterCall  = "provider hook enforced after-call: response replaced, pipeline continues"
	msgDeniedAfterCall    = "provider hook denied after-call"
)

// logProviderHookDecision logs a non-Allow provider hook decision at the level
// its outcome warrants. A graceful enforcement is routine policy work, so it
// logs at INFO; only a genuine denial, which aborts the pipeline, is a WARN.
func logProviderHookDecision(h ProviderHook, d Decision, enforcedMsg, deniedMsg string) {
	if d.Enforced {
		logger.Info(enforcedMsg, "hook", fmt.Sprintf("%T", h), "reason", d.Reason)
		return
	}
	logger.Warn(deniedMsg, "hook", fmt.Sprintf("%T", h), "reason", d.Reason)
}

// RunBeforeProviderCall runs the provider hooks' BeforeCall. The first in order that
// does not allow the call decides, and later ones have no effect. Neighboring slow ones
// that do not depend on each other run at the same time (IndependentHook).
func (r *Registry) RunBeforeProviderCall(ctx context.Context, req *ProviderRequest) Decision {
	if r == nil {
		return Allow
	}
	checks := make([]hookCheck, len(r.providerHooks))
	for i, h := range r.providerHooks {
		checks[i] = hookCheck{
			hook: h,
			run:  func(ctx context.Context) Decision { return h.BeforeCall(ctx, req) },
			runOwn: func() (check func(context.Context) Decision, adopt func()) {
				own := ownRequest(req)
				return func(ctx context.Context) Decision { return h.BeforeCall(ctx, own) }, func() {
					if req != nil {
						req.Replacement = own.Replacement
					}
				}
			},
		}
	}
	d, h := runHookChecks(ctx, DirectionInput, checks)
	if !d.Allow {
		logProviderHookDecision(h, d, msgEnforcedBeforeCall, msgDeniedBeforeCall)
	}
	return d
}

// RunAfterProviderCall runs the provider hooks' AfterCall. The first in order that does
// not allow the reply decides, and later ones have no effect. Neighboring slow ones that
// do not depend on each other run at the same time (IndependentHook).
func (r *Registry) RunAfterProviderCall(ctx context.Context, req *ProviderRequest, resp *ProviderResponse) Decision {
	if r == nil {
		return Allow
	}
	checks := make([]hookCheck, len(r.providerHooks))
	for i, h := range r.providerHooks {
		checks[i] = hookCheck{
			hook: h,
			run:  func(ctx context.Context) Decision { return h.AfterCall(ctx, req, resp) },
			runOwn: func() (check func(context.Context) Decision, adopt func()) {
				ownReq, ownResp := ownRequest(req), resp
				if resp != nil {
					copied := *resp
					copied.Message = ownMessage(&resp.Message)
					ownResp = &copied
				}
				return func(ctx context.Context) Decision { return h.AfterCall(ctx, ownReq, ownResp) }, func() {
					if resp != nil {
						resp.Message = ownResp.Message
					}
				}
			},
		}
	}
	d, h := runHookChecks(ctx, DirectionOutput, checks)
	if d.Allow {
		return Allow
	}
	logProviderHookDecision(h, d, msgEnforcedAfterCall, msgDeniedAfterCall)
	if d.Enforced && resp != nil {
		d.Content = enforcedContent(d, &resp.Message.Content)
	}
	return d
}

// enforcedContent reconciles the two ways an enforcing hook gives the text it
// leaves: its Decision.Content, which is then also written to target for
// callers that read the rewritten value, or else what it rewrote target to.
// It returns a copy, so a hook holding the pointer it returned cannot change a
// decision already acted on.
func enforcedContent(d Decision, target *string) *string {
	if d.Content != nil {
		*target = *d.Content
	}
	text := *target
	return &text
}

// chunkInterceptor is a provider hook's chunk entry point: InterceptChunk
// when it implements ChunkRequestInterceptor, else OnChunk.
type chunkInterceptor struct {
	hook any
	run  func(ctx context.Context, req ChunkRequest) Decision
}

// asChunkInterceptor returns h's chunk entry point, preferring the one that
// takes the caller. ok is false when h intercepts no chunks.
func asChunkInterceptor(h ProviderHook) (chunkInterceptor, bool) {
	if ci, ok := h.(ChunkRequestInterceptor); ok {
		return chunkInterceptor{hook: h, run: ci.InterceptChunk}, true
	}
	if ci, ok := h.(ChunkInterceptor); ok {
		return chunkInterceptor{hook: h, run: func(ctx context.Context, req ChunkRequest) Decision {
			return ci.OnChunk(ctx, req.Chunk)
		}}, true
	}
	return chunkInterceptor{}, false
}

// HasChunkInterceptors returns true if any registered provider hook implements
// ChunkInterceptor or ChunkRequestInterceptor.
func (r *Registry) HasChunkInterceptors() bool {
	if r == nil {
		return false
	}
	return len(r.chunkInterceptors) > 0
}

// RunOnChunk executes all chunk interceptors in order.
// First deny wins and short-circuits. It is RunOnChunkRequest for a chunk
// with no caller.
func (r *Registry) RunOnChunk(ctx context.Context, chunk *providers.StreamChunk) Decision {
	return r.RunOnChunkRequest(ctx, ChunkRequest{Chunk: chunk})
}

// RunOnChunkRequest executes all chunk interceptors in order: InterceptChunk
// for one that implements ChunkRequestInterceptor, OnChunk otherwise. It is
// JudgeChunk reduced to one decision, for callers that want the chunk
// rewritten in place.
//
// The decision returned is the last firing (ChunkJudgment.Firings): the deny
// that stopped the chain, or else the last enforcing interceptor, whose
// Content stands and is written to req.Chunk.Content. When every interceptor
// allows the chunk, the decision holds back the most any of them holds
// (Decision.Hold).
func (r *Registry) RunOnChunkRequest(ctx context.Context, req ChunkRequest) Decision {
	j := r.JudgeChunk(ctx, req)
	if len(j.Firings) == 0 {
		return Decision{Allow: true, Hold: j.MaxHold()}
	}
	d := j.Firings[len(j.Firings)-1]
	if d.Content != nil && req.Chunk != nil {
		req.Chunk.Content = *d.Content
	}
	return d
}

// ChunkJudgment is what the chunk interceptors decided about one chunk
// (Registry.JudgeChunk).
type ChunkJudgment struct {
	// Firings are the decisions of the interceptors that did not allow the
	// chunk, in order: every one is a guardrail firing to record. Each
	// enforcing one carries the text it left in Content. A deny ends the
	// list: no interceptor runs after it.
	Firings []Decision
	// Holds, when nothing fired, is each interceptor's Decision.Hold, in
	// registration order: how many bytes at the end of the chunk's Content it
	// has not cleared.
	Holds []int
}

// MaxHold is the most any interceptor holds back (Holds).
func (j ChunkJudgment) MaxHold() int {
	most := 0
	for _, h := range j.Holds {
		most = max(most, h)
	}
	return most
}

// JudgeChunk runs every chunk interceptor on req.Chunk and reports each one's
// decision, without changing req.Chunk: each interceptor is given its own copy.
//
// Every interceptor judges every chunk. One that enforces leaves its text
// (Decision.Content, or what it rewrote its copy to; a truncation or a
// replacement), and the interceptors after it judge that text, so a
// truncation cannot pass on text a later interceptor blocks. A deny (not
// enforced) ends the chain.
func (r *Registry) JudgeChunk(ctx context.Context, req ChunkRequest) ChunkJudgment {
	var j ChunkJudgment
	if r == nil || req.Chunk == nil {
		return j
	}
	content := req.Chunk.Content
	for _, ci := range r.chunkInterceptors {
		chunk := *req.Chunk
		chunk.Content = content
		d := ci.run(ctx, ChunkRequest{Chunk: &chunk, Caller: req.Caller, TurnIndex: req.TurnIndex})
		switch {
		case !d.Allow && !d.Enforced:
			logger.Warn("chunk interceptor denied",
				"interceptor", fmt.Sprintf("%T", ci.hook), "reason", d.Reason)
			j.Firings = append(j.Firings, d)
			return j
		case !d.Allow:
			logger.Warn("chunk interceptor enforced",
				"interceptor", fmt.Sprintf("%T", ci.hook), "reason", d.Reason)
			d.Content = enforcedContent(d, &chunk.Content)
			content = *d.Content
			j.Firings = append(j.Firings, d)
		default:
			j.Holds = append(j.Holds, d.Hold)
		}
	}
	if len(j.Firings) > 0 {
		j.Holds = nil
	}
	return j
}

// --- Tool hooks ---

// RunBeforeToolExecution executes all tool hooks' BeforeExecution in order.
// First deny wins and short-circuits.
func (r *Registry) RunBeforeToolExecution(ctx context.Context, req ToolRequest) Decision {
	if r == nil {
		return Allow
	}
	var lastAllow Decision
	lastAllow.Allow = true
	for _, h := range r.toolHooks {
		d := h.BeforeExecution(ctx, req)
		if !d.Allow {
			logger.Warn("tool hook denied before-execution",
				"hook", fmt.Sprintf("%T", h), "tool", req.Name, "reason", d.Reason)
			return d
		}
		if d.Metadata != nil {
			lastAllow = d
		}
	}
	return lastAllow
}

// RunAfterToolExecution executes all tool hooks' AfterExecution in order.
// First deny wins and short-circuits.
func (r *Registry) RunAfterToolExecution(ctx context.Context, req ToolRequest, resp ToolResponse) Decision {
	if r == nil {
		return Allow
	}
	for _, h := range r.toolHooks {
		if d := h.AfterExecution(ctx, req, resp); !d.Allow {
			logger.Warn("tool hook denied after-execution",
				"hook", fmt.Sprintf("%T", h), "tool", req.Name, "reason", d.Reason)
			return d
		}
	}
	return Allow
}

// HasToolResultRewriters reports whether any tool hook rewrites results.
func (r *Registry) HasToolResultRewriters() bool {
	return r != nil && len(r.resultRewriters) > 0
}

// RunToolResultRewriters passes a tool result's text through every tool hook
// that implements ToolResultRewriter, in order. The first error stops the
// chain and is returned.
func (r *Registry) RunToolResultRewriters(ctx context.Context, req ToolRequest, content string) (string, error) {
	if r == nil {
		return content, nil
	}
	for _, rw := range r.resultRewriters {
		out, err := rw.RewriteResult(ctx, req, content)
		if err != nil {
			return "", fmt.Errorf("rewriting the %s result: %w", req.Name, err)
		}
		content = out
	}
	return content, nil
}

// --- Session hooks ---

// RunSessionStart executes every session hook's OnSessionStart in order. See
// runSessionHooks for how failures are handled.
func (r *Registry) RunSessionStart(ctx context.Context, event SessionEvent) error {
	return r.runSessionHooks("start", event, func(h SessionHook) error {
		return h.OnSessionStart(ctx, event)
	})
}

// RunSessionUpdate executes every session hook's OnSessionUpdate in order. See
// runSessionHooks for how failures are handled.
func (r *Registry) RunSessionUpdate(ctx context.Context, event SessionEvent) error {
	return r.runSessionHooks("update", event, func(h SessionHook) error {
		return h.OnSessionUpdate(ctx, event)
	})
}

// RunSessionEnd executes every session hook's OnSessionEnd in order. See
// runSessionHooks for how failures are handled.
func (r *Registry) RunSessionEnd(ctx context.Context, event SessionEvent) error {
	return r.runSessionHooks("end", event, func(h SessionHook) error {
		return h.OnSessionEnd(ctx, event)
	})
}

// runSessionHooks calls fn for every session hook. Session hooks only observe,
// so a failing hook does not stop the ones after it: each failure is logged at
// WARN with the hook's name, and all of them are returned joined (nil when
// none failed). Callers that discard the error still leave a trace in the log.
func (r *Registry) runSessionHooks(eventName string, event SessionEvent, fn func(SessionHook) error) error {
	if r == nil {
		return nil
	}
	var errs []error
	for _, h := range r.sessionHooks {
		if err := fn(h); err != nil {
			logger.Warn("session hook failed",
				"hook", h.Name(), "event", eventName, "session_id", event.SessionID, "error", err)
			errs = append(errs, fmt.Errorf("session hook %s (%s): %w", h.Name(), eventName, err))
		}
	}
	return errors.Join(errs...)
}
