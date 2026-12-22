package duplex

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// These drive processResponseChunk with a typed turn already queued: the state
// the response loop is in when the turn is queued just after its look at the
// queue and its select then takes a chunk. The transcript must come out as it
// would had the loop seen the turn first.

// orderRun is a stage whose output is read back as the messages it emitted.
type orderRun struct {
	t      *testing.T
	stage  *DuplexProviderStage
	output chan core.StreamElement
}

func newOrderRun(t *testing.T) *orderRun {
	t.Helper()
	return &orderRun{t: t, stage: newDuplexStageForUnit(), output: make(chan core.StreamElement, 64)}
}

// typed queues a typed turn, as the input goroutine does.
func (r *orderRun) typed(text string) {
	r.t.Helper()
	r.stage.typedTurn = r.stage.callers.typed()
	r.stage.pendingTypedUser = &types.Message{Role: core.RoleUser, Content: text}
	require.NoError(r.t, r.stage.queueTypedUserTurn(context.Background()))
}

func (r *orderRun) chunk(c providers.StreamChunk) {
	r.t.Helper()
	require.NoError(r.t, r.stage.processResponseChunk(context.Background(), &c, r.output))
}

// reply streams a reply in one chunk and completes it.
func (r *orderRun) reply(text string) {
	r.t.Helper()
	r.chunk(providers.StreamChunk{Content: text, Delta: text})
	r.finish()
}

func (r *orderRun) finish() {
	r.t.Helper()
	stop := "stop"
	r.chunk(providers.StreamChunk{FinishReason: &stop})
}

// look is the loop's look at the queue, on its next pass.
func (r *orderRun) look() {
	r.t.Helper()
	require.NoError(r.t, r.stage.emitWaitingBlockedTurns(context.Background(), r.output))
}

func (r *orderRun) transcript() []string {
	var got []string
	for len(r.output) > 0 {
		if e := <-r.output; e.Message != nil {
			got = append(got, e.Message.Role+":"+e.Message.GetContent())
		}
	}
	return got
}

func inputTranscript(text string, final bool) providers.StreamChunk {
	return providers.StreamChunk{Metadata: map[string]any{
		"type": "input_transcription", "transcription": text, "transcription_final": final}}
}

func TestTypedTurn_GoesBeforeItsReply(t *testing.T) {
	first := map[string]providers.StreamChunk{
		"text":      {Content: "one", Delta: "one"},
		"reasoning": {Reasoning: "let me think"},
	}
	for name, chunk := range first {
		t.Run(name, func(t *testing.T) {
			r := newOrderRun(t)
			r.typed("first")
			r.chunk(chunk)
			if name == "reasoning" {
				r.chunk(first["text"])
			}
			r.finish()
			r.look()
			assert.Equal(t, []string{"user:first", "assistant:one"}, r.transcript())
		})
	}
}

// Each reply brings out only the turn it answers.
func TestTypedTurn_LaterTurnsStayQueued(t *testing.T) {
	r := newOrderRun(t)
	r.typed("first")
	r.typed("second")
	r.reply("one")
	r.reply("two")
	assert.Equal(t, []string{"user:first", "assistant:one", "user:second", "assistant:two"}, r.transcript())
}

// A turn typed while a reply is streaming waits for that reply to end.
func TestTypedTurn_MidReplyWaitsForIt(t *testing.T) {
	r := newOrderRun(t)
	r.typed("first")
	r.chunk(providers.StreamChunk{Content: "o", Delta: "o"})
	r.typed("second")
	r.chunk(providers.StreamChunk{Content: "ne", Delta: "ne"})
	r.finish()
	r.look()
	assert.Equal(t, []string{"user:first", "assistant:one", "user:second"}, r.transcript())
}

// A turn typed as the reply to speech starts is not that reply's: the spoken
// turn and its reply come first.
func TestTypedTurn_WaitsForTheReplyToSpeech(t *testing.T) {
	r := newOrderRun(t)
	r.chunk(inputTranscript("spoken", false))
	r.typed("typed")
	r.reply("one")
	r.look()
	assert.Equal(t, []string{"user:spoken", "assistant:one", "user:typed"}, r.transcript())
}

// Speech heard after the typed turn stays after it, whichever is emitted at
// the start of the reply.
func TestTypedTurn_GoesBeforeLaterSpeech(t *testing.T) {
	r := newOrderRun(t)
	r.typed("typed")
	r.chunk(inputTranscript("spoken", false))
	r.reply("one")
	assert.Equal(t, []string{"user:typed", "user:spoken", "assistant:one"}, r.transcript())
}

// The reply to a tool round answers the turn that made it, so a turn typed
// meanwhile comes after that reply.
func TestTypedTurn_WaitsForTheReplyToAToolRound(t *testing.T) {
	r := newOrderRun(t)
	r.typed("first")
	r.reply("checking")
	r.stage.callers.toolResults()
	r.typed("second")
	r.reply("done")
	r.look()
	assert.Equal(t, []string{"user:first", "assistant:checking", "assistant:done", "user:second"}, r.transcript())
}

// A transcript answers nothing, so it brings no typed turn out ahead of it:
// a late one would then be taken for a turn that is over, and dropped.
func TestTypedTurn_DoesNotOvertakeATranscript(t *testing.T) {
	r := newOrderRun(t)
	r.typed("typed")
	r.chunk(inputTranscript("spoken words", true))
	r.look()
	assert.Equal(t, []string{"user:spoken words", "user:typed"}, r.transcript())
}

// A blocked turn queued ahead of the one the reply answers goes out first,
// with its blocked message, and the reply is placed at the later turn.
func TestTypedTurn_BlockedTurnAheadKeepsItsPlace(t *testing.T) {
	r := newOrderRun(t)
	blocked := r.stage.callers.typed()
	r.stage.callers.setQueued(blocked, true)
	r.stage.blockedTurns <- &duplexBlockedTurn{
		user: &types.Message{Role: core.RoleUser, Content: "secret"},
		msg:  types.Message{Role: core.RoleAssistant, Content: "No.", FinishReason: "safety"},
		turn: blocked,
	}
	r.typed("second")
	r.chunk(providers.StreamChunk{Content: "two", Delta: "two"})
	assert.Equal(t, 1, r.stage.callers.current(), "the reply answers the second turn")
	r.finish()
	assert.Equal(t, []string{"user:secret", "assistant:No.", "user:second", "assistant:two"}, r.transcript())
}

// Which turn a reply answers can come from the provider, by the ID of the
// caller's input: only a reply to the queued typed turn waits for it.
func TestReplyAwaitsTurn(t *testing.T) {
	tests := []struct {
		name  string
		setup func(c *callerTurns)
		input string
		want  bool
	}{
		{"nothing waits", func(*callerTurns) {}, "", false},
		{"typed turn emitted already", func(c *callerTurns) { c.typed() }, "", false},
		{"typed turn queued", func(c *callerTurns) { c.setQueued(c.typed(), true) }, "", true},
		{"typed turn queued, reply names a new input",
			func(c *callerTurns) { c.setQueued(c.typed(), true) }, "item-1", false},
		{"reply names speech heard after the typed turn", func(c *callerTurns) {
			c.setQueued(c.typed(), true)
			c.heardSpeech("item-1", true)
		}, "item-1", false},
		{"a further reply to the input just answered", func(c *callerTurns) {
			c.heardSpeech("item-1", true)
			c.replyBegins("item-1")
			c.replyEnds()
			c.setQueued(c.typed(), true)
		}, "item-1", false},
		{"the reply to a tool round", func(c *callerTurns) {
			c.typed()
			c.replyBegins("")
			c.replyEnds()
			c.toolResults()
			c.setQueued(c.typed(), true)
		}, "", false},
		{"an older turn, emitted already, waits", func(c *callerTurns) {
			c.typed()
			c.setQueued(c.typed(), true)
		}, "", false},
		{"a reply is in progress", func(c *callerTurns) {
			c.replyBegins("")
			c.setQueued(c.typed(), true)
		}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var c callerTurns
			tt.setup(&c)
			assert.Equal(t, tt.want, c.replyAwaitsTurn(tt.input))
		})
	}
}
