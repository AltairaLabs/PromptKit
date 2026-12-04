package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/guardrails"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
)

// The guard group of the feature × entry-point matrix: what checks a round's
// input and reply (guardrails, pack validators, the guardrail timeout, the
// stream hold), the workflow's transition authorizer, and pack evals.

// mxGuardRec is one cell's record of what the guard features' host code saw.
type mxGuardRec struct {
	mu      sync.Mutex
	blocked []BlockedMessage
	budgets []time.Duration
	outputs []string
}

func (r *mxGuardRec) addBlocked(b BlockedMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blocked = append(r.blocked, b)
}

func (r *mxGuardRec) addBudget(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.budgets = append(r.budgets, d)
}

func (r *mxGuardRec) addOutput(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.outputs = append(r.outputs, s)
}

func (r *mxGuardRec) snapshot() (blocked []BlockedMessage, budgets []time.Duration, outputs []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]BlockedMessage(nil), r.blocked...), append([]time.Duration(nil), r.budgets...),
		append([]string(nil), r.outputs...)
}

// mxGuardRecs holds each cell's record, by the cell's env.
var mxGuardRecs sync.Map

func mxGuardRecOf(env *mxEnv) *mxGuardRec {
	r, _ := mxGuardRecs.LoadOrStore(env, &mxGuardRec{})
	return r.(*mxGuardRec)
}

// mxGuardModelReply is what the model answered on the round under test: the
// mxProvider says "ok", the mxSession "done".
func mxGuardModelReply(obs *mxObs) string {
	if obs.duplex {
		return "done"
	}
	return "ok"
}

// mxGuardLastAssistant is the last assistant message the state store holds
// for the conversation the entry point drove, once it has one whose content
// is want. It fails when the store never holds it.
func mxGuardLastAssistant(t *testing.T, obs *mxObs, want string) types.Message {
	t.Helper()
	var last types.Message
	ok := assert.Eventually(t, func() bool {
		state, err := obs.env.store.Load(context.Background(), obs.conv.ID())
		if err != nil || state == nil {
			return false
		}
		for i := len(state.Messages) - 1; i >= 0; i-- {
			if state.Messages[i].Role == "assistant" {
				last = state.Messages[i]
				return last.Content == want
			}
		}
		return false
	}, mxWait, mxTick)
	if !ok {
		t.Errorf("the store's last assistant message is %q, want %q", last.Content, want)
	}
	return last
}

// mxGuardCheckReply asserts the caller got want as the reply: the text the
// entry point returned (a realtime session returns none) and the stored
// assistant message.
func mxGuardCheckReply(t *testing.T, obs *mxObs, want string) types.Message {
	t.Helper()
	want = mxGuardAsReply(t, obs, want)
	if !obs.duplex && !obs.noText {
		assert.Equal(t, want, obs.text, "the reply the entry point returned")
	}
	return mxGuardLastAssistant(t, obs, want)
}

// mxGuardComposed reports a cell whose entry point is a composition: its reply
// is the composition's output, the JSON of the output step's result.
func mxGuardComposed(obs *mxObs) bool {
	return obs.env.is("composition")
}

// mxGuardStreamsText reports a cell whose entry point returns the text of a
// stream it read whole, rather than a Response's text.
func mxGuardStreamsText(obs *mxObs) bool {
	switch obs.env.entry {
	case "Stream", "StreamRaw", "ResumeStream after a client tool", "ResumeStream after an AsyncCallExecutor hold":
		return true
	}
	return false
}

// mxGuardAsReply is the reply the entry point returns for a round whose text
// is text.
func mxGuardAsReply(t *testing.T, obs *mxObs, text string) string {
	if !mxGuardComposed(obs) {
		return text
	}
	b, err := json.Marshal(text)
	require.NoError(t, err)
	return string(b)
}

// mxGuardValidators gives every prompt one validator, with an id of its own.
func mxGuardValidators(p mxPack, id string, v map[string]any) {
	for name, prompt := range p.objects("prompts") {
		def := map[string]any{"id": id + "-" + name, "enabled": true}
		for k, x := range v {
			def[k] = x
		}
		prompt["validators"] = []any{def}
	}
}

// mxGuardBanned bans both models' replies.
var mxGuardBanned = []any{"ok", "done"}

const (
	mxGuardOutMessage = "Blocked by policy."
	mxGuardHostPrefix = "Host: "
)

// An output guardrail blocks the round's reply: the caller gets the text the
// host's WithBlockedMessage callback chose for it, the conversation stores
// that text with the guardrail's failed validation, and the callback is told
// the firing.
var _ = mxRegister(&mxFeature{
	name: "WithGuardrail output blocks the reply",
	opts: func(_ *testing.T, env *mxEnv) []Option {
		rec := mxGuardRecOf(env)
		return []Option{
			WithGuardrail(guardrails.Output("banned_words", map[string]any{"words": mxGuardBanned},
				guardrails.WithMessage(mxGuardOutMessage))),
			WithBlockedMessage(func(_ context.Context, b BlockedMessage) string {
				rec.addBlocked(b)
				return mxGuardHostPrefix + b.Text
			}),
		}
	},
	check: func(t *testing.T, obs *mxObs) {
		stored := mxGuardCheckReply(t, obs, mxGuardHostPrefix+mxGuardOutMessage)
		blocked, _, _ := mxGuardRecOf(obs.env).snapshot()
		require.NotEmpty(t, blocked, "WithBlockedMessage was called")
		last := blocked[len(blocked)-1]
		// In a multi-agent session the other agent's reply is blocked too:
		// the firing under test is the last in the driven conversation.
		for _, b := range blocked {
			if b.ConversationID == obs.conv.ID() {
				last = b
			}
		}
		assert.Equal(t, BlockedMessage{ValidatorType: "banned_words", Direction: "output",
			Reason: last.Reason, Text: mxGuardOutMessage, TurnIndex: last.TurnIndex,
			ConversationID: last.ConversationID}, last, "the callback is given the firing")
		assert.Contains(t, last.Reason, mxGuardModelReply(obs), "the firing's reason names the banned reply")
		if mxGuardComposed(obs) {
			return // a composition's output message carries no step's validations
		}
		assert.Equal(t, obs.conv.ID(), last.ConversationID, "the callback is told the conversation")
		var failed []string
		for _, v := range stored.Validations {
			if !v.Passed {
				failed = append(failed, v.ValidatorType)
			}
		}
		assert.Equal(t, []string{"banned_words"}, failed, "the stored reply carries the guardrail's failed validation")
	},
})

const mxGuardInMessage = "Not that."

// An input validator in the pack blocks the entry point's input: the model is
// never called for the round, and the caller gets the validator's message.
var _ = mxRegister(&mxFeature{
	name:       "pack input validator blocks the input",
	skipsRound: true,
	pack: func(p mxPack) {
		mxGuardValidators(p, "mx-guard-in", map[string]any{"type": "banned_words", "message": mxGuardInMessage,
			"params": map[string]any{"words": []any{"ada", "begin"}, "direction": "input"}})
	},
	check: func(t *testing.T, obs *mxObs) {
		switch obs.env.entry {
		case "duplex SendChunk audio", "OpenVoice Start, audio turn":
			// Speech reaches the realtime session as it is spoken; the input
			// guardrail judges its transcript, which the session produces, and
			// cuts the reply ("input guardrails judge the transcript of the
			// caller's speech ... a block cuts it when the check returns",
			// docs sdk/how-to/voice/choose-voice-mode.md, Guardrails in
			// realtime voice). The session is open: the caller gets the message.
		default:
			assert.Len(t, obs.rounds, obs.target, "the model is not called for a blocked input")
		}
		mxGuardCheckReply(t, obs, mxGuardInMessage)
	},
	notApplicable: mxGuardNoNewInput,
})

// mxGuardNoNewInput are the entry points whose round under test carries no
// new input: it continues a turn whose input was judged, and passed, on the
// turn's first round. An input guardrail is skipped on such a round:
// "The function runs once per user turn: it is skipped on tool-loop rounds,
// where the last message is a tool result rather than user input"
// (runtime/hooks/guardrails/spec.go, InputFunc; BeforeCall gates on
// lastUserTurn for func and eval-backed guardrails alike). Banning the
// prelude's input instead would block the turn before it reaches the round.
var mxGuardNoNewInput = map[string]string{
	"kind:resumed": "no new input: the resumed round answers a tool call (guardrails/spec.go InputFunc)",
	"workflow round after a mid-turn transition": "no new input: the round answers the transition call " +
		"(guardrails/spec.go InputFunc)",
	"workflow composition, second step": "the step's input is the first step's output, not the caller's input " +
		"(mxExTwoStepCompositionPack: \"input\": \"${first}\"), so the validator has nothing of the caller's to block",
	"MultiAgentSession.Send, member round": "the entry agent is given the same input first, and the validator, " +
		"which every prompt of the pack carries, blocks it there: the member is never called",
}

const mxGuardTimeout = 50 * time.Millisecond

// A guardrail slower than WithGuardrailTimeout fails closed at that timeout:
// its check is given the configured budget, and the caller gets the default
// blocked message instead of the reply nothing judged.
var _ = mxRegister(&mxFeature{
	name: "WithGuardrailTimeout fails a slow guardrail closed",
	opts: func(_ *testing.T, env *mxEnv) []Option {
		rec := mxGuardRecOf(env)
		slow := func(ctx context.Context, out *hooks.OutputRequest) hooks.Decision {
			if out.Content == "" {
				return hooks.Allow // a tool-call round: nothing to judge
			}
			if deadline, ok := ctx.Deadline(); ok {
				rec.addBudget(time.Until(deadline))
			}
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
			return hooks.Allow
		}
		return []Option{WithGuardrail(guardrails.OutputFunc("mx-slow", slow)), WithGuardrailTimeout(mxGuardTimeout)}
	},
	check: func(t *testing.T, obs *mxObs) {
		switch {
		case mxGuardStreamsText(obs):
			// A func guardrail holds nothing, so the reply streams as it
			// arrives and the message follows it, replacing it (WithStreamHold
			// doc; TestStreamHold_NoneFailureEndsWithAReplacingMessage). The
			// stream's text, read whole, is both.
			assert.Equal(t, mxGuardModelReply(obs)+prompt.DefaultBlockedMessage, obs.text,
				"the stream shows the reply, then the message replacing it")
			mxGuardLastAssistant(t, obs, prompt.DefaultBlockedMessage)
		case obs.env.is("vad"):
			// A voice turn stores what the caller heard: the reply, spoken as
			// it streamed, then the message ("A reply a guardrail replaced
			// after some of it was spoken is the spoken segments, then the
			// guardrail's message", replySpeech, runtime/pipeline/stage/
			// internal/voice/reply_speech.go:30-32).
			mxGuardLastAssistant(t, obs, mxGuardModelReply(obs)+" "+prompt.DefaultBlockedMessage)
		default:
			mxGuardCheckReply(t, obs, prompt.DefaultBlockedMessage)
		}
		_, budgets, _ := mxGuardRecOf(obs.env).snapshot()
		require.NotEmpty(t, budgets, "the guardrail judged the reply")
		assert.LessOrEqual(t, budgets[len(budgets)-1], mxGuardTimeout, "the check is given the configured timeout")
	},
})

const mxGuardHeldMessage = "Held back."

// A streaming entry point holds the reply of an output guardrail with
// stream_hold: turn until the guardrail has judged it: a reply it fails
// reaches the caller as the guardrail's message only, none of the model's
// text before it.
var _ = mxRegister(&mxFeature{
	name: "WithStreamHold holds a streamed reply",
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{
			// mx_guard_no_reply judges only the completed reply (it reads no
			// chunk), so without the hold the reply would stream before its
			// verdict.
			mxGuardNoReplyRegistry(),
			WithGuardrail(guardrails.Output("mx_guard_no_reply", map[string]any{"stream_hold": "turn"},
				guardrails.WithMessage(mxGuardHeldMessage))),
			WithStreamHold(StreamHoldConfig{MinChars: 1, Realtime: RealtimeHoldTurn}),
		}
	},
	check: func(t *testing.T, obs *mxObs) {
		mxGuardCheckReply(t, obs, mxGuardHeldMessage)
	},
	notApplicable: map[string]string{
		"Send":                                       mxGuardNoStream,
		"Send, second turn":                          mxGuardNoStream,
		"Resume after a client tool":                 mxGuardNoStream,
		"Resume after an AsyncCallExecutor hold":     mxGuardNoStream,
		"Resume reopened from the state store":       mxGuardNoStream,
		"Continue after an approval hold":            mxGuardNoStream,
		"Fork then Send":                             mxGuardNoStream,
		"PackTemplate.Open then Send":                mxGuardNoStream,
		"workflow Send":                              mxGuardNoStream,
		"workflow round after a mid-turn transition": mxGuardNoStream,
		"workflow Send after a host Transition":      mxGuardNoStream,
		"workflow composition step":                  mxGuardNoStream,
	},
})

// mxGuardNoReply is an eval type that fails the models' replies ("ok",
// "done") and passes anything else, a tool-call round's empty text included.
// It judges the completed reply only: it implements no chunk or partial
// judging.
type mxGuardNoReply struct{}

func (mxGuardNoReply) Type() string { return "mx_guard_no_reply" }

func (mxGuardNoReply) Eval(_ context.Context, ec *evals.EvalContext, _ map[string]any) (*evals.EvalResult, error) {
	score := 1.0
	if ec.CurrentOutput == "ok" || ec.CurrentOutput == "done" {
		score = 0
	}
	return &evals.EvalResult{Score: &score}, nil
}

func mxGuardNoReplyRegistry() Option {
	reg := evals.NewEvalTypeRegistry()
	reg.Register(mxGuardNoReply{})
	return WithEvalRegistry(reg)
}

const mxGuardNoStream = "returns the completed reply, not a stream: WithStreamHold sets how guardrails " +
	"judge a streamed reply (options.go WithStreamHold); the blocked reply is WithGuardrail's feature"

// mxGuardPolicy refuses the event Back.
type mxGuardPolicy struct{}

func (mxGuardPolicy) AuthorizeTransition(_ context.Context, req workflow.TransitionRequest) error {
	if req.Event == "Back" {
		return errors.New("not now")
	}
	return nil
}

// A transition the host's authorizer refuses is refused on the round the
// model requests it: the model is told why. Triage gets a Back event too, so
// the model can request Back in either state.
var _ = mxRegister(&mxFeature{
	name: "WithTransitionAuthorizer refuses a model transition",
	pack: func(p mxPack) {
		wf, _ := p["workflow"].(map[string]any)
		states, _ := wf["states"].(map[string]any)
		if triage, ok := states["triage"].(map[string]any); ok {
			triage["on_event"].(map[string]any)["Back"] = "triage"
		}
	},
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{WithTransitionAuthorizer(mxGuardPolicy{})}
	},
	calls: []types.MessageToolCall{transitionCall("mx-guard-back", "Back")},
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).tools, workflow.TransitionToolName, "the transition tool is offered")
		assert.JSONEq(t, `{"status":"transition_refused","event":"Back","reason":"not now"}`,
			obs.results["mx-guard-back"], "the model is told the transition was refused, and why")
	},
	notApplicable: mxGuardNotWorkflow,
})

const mxGuardNoWorkflow = "the entry point's pack (the chat or agents pack) has no workflow, so no transition to authorize (WithTransitionAuthorizer " +
	"applies to OpenWorkflow; workflow__transition is a workflow state's tool)"

var mxGuardNotWorkflow = map[string]string{
	"kind:realtime":  mxGuardNoWorkflow,
	"kind:vad":       mxGuardNoWorkflow,
	"kind:ingestion": mxGuardNoWorkflow,
	"kind:remote":    mxGuardNoWorkflow,
	"kind:composition": "a composition agent step is offered no workflow__transition: the composition's " +
		"workflow state is terminal (no on_event), and OpenComposition runs the composition outside a workflow",
	"StreamRaw":                                    mxGuardNoWorkflow,
	"MultiAgentSession.Send, entry round":          mxGuardNoWorkflow,
	"MultiAgentSession.Send, member round":         mxGuardNoWorkflow,
	"Send":                                         mxGuardNoWorkflow,
	"Send, second turn":                            mxGuardNoWorkflow,
	"Stream":                                       mxGuardNoWorkflow,
	"StreamWithCallback":                           mxGuardNoWorkflow,
	"Resume after a client tool":                   mxGuardNoWorkflow,
	"ResumeStream after a client tool":             mxGuardNoWorkflow,
	"Resume after an AsyncCallExecutor hold":       mxGuardNoWorkflow,
	"ResumeStream after an AsyncCallExecutor hold": mxGuardNoWorkflow,
	"Resume reopened from the state store":         mxGuardNoWorkflow,
	"Continue after an approval hold":              mxGuardNoWorkflow,
	"Fork then Send":                               mxGuardNoWorkflow,
	"PackTemplate.Open then Send":                  mxGuardNoWorkflow,
}

// mxGuardEcho is an eval type that records the output it is given and
// measures nothing.
type mxGuardEcho struct{ rec *mxGuardRec }

func (mxGuardEcho) Type() string { return "mx_guard_echo" }

func (h mxGuardEcho) Eval(_ context.Context, ec *evals.EvalContext, _ map[string]any) (*evals.EvalResult, error) {
	h.rec.addOutput(ec.CurrentOutput)
	return &evals.EvalResult{Value: map[string]any{"reply": ec.CurrentOutput}}, nil
}

// mxGuardEvalPack adds an every_turn pack eval of the echo type.
func mxGuardEvalPack(p mxPack) {
	p["evals"] = []any{map[string]any{"id": "mx-guard-eval", "type": "mx_guard_echo", "trigger": "every_turn"}}
}

func mxGuardEvalOpts(env *mxEnv) Option {
	reg := evals.NewEvalTypeRegistry() // the built-in types too: pack validators resolve against it
	reg.Register(mxGuardEcho{rec: mxGuardRecOf(env)})
	return WithEvalRegistry(reg)
}

// A pack's every_turn eval runs on the turn the round completes, given the
// round's reply. Closing the conversation waits for its in-flight evals.
var _ = mxRegister(&mxFeature{
	name: "pack every_turn eval judges the round's reply",
	pack: mxGuardEvalPack,
	opts: func(_ *testing.T, env *mxEnv) []Option { return []Option{mxGuardEvalOpts(env)} },
	check: func(t *testing.T, obs *mxObs) {
		require.NoError(t, obs.conv.Close())
		_, _, outputs := mxGuardRecOf(obs.env).snapshot()
		require.NotEmpty(t, outputs, "the turn's eval ran")
		assert.Equal(t, mxGuardAsReply(t, obs, mxGuardModelReply(obs)), outputs[len(outputs)-1],
			"the eval is given the round's reply")
	},
})

// WithEvalsDisabled turns the pack's evals off and leaves its guardrails on:
// the output validator still blocks the reply, and no eval runs.
var _ = mxRegister(&mxFeature{
	name: "WithEvalsDisabled keeps guardrails and drops evals",
	pack: func(p mxPack) {
		mxGuardEvalPack(p)
		mxGuardValidators(p, "mx-guard-out", map[string]any{"type": "banned_words", "message": mxGuardOutMessage,
			"params": map[string]any{"words": mxGuardBanned}})
	},
	opts: func(_ *testing.T, env *mxEnv) []Option {
		return []Option{mxGuardEvalOpts(env), WithEvalsDisabled()}
	},
	check: func(t *testing.T, obs *mxObs) {
		mxGuardCheckReply(t, obs, mxGuardOutMessage)
		require.NoError(t, obs.conv.Close())
		_, _, outputs := mxGuardRecOf(obs.env).snapshot()
		assert.Empty(t, outputs, "no eval runs")
	},
})
