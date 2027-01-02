package sdk

import (
	"cmp"
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"sync"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	"github.com/AltairaLabs/PromptKit/runtime/v2/audio"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
	a2aserver "github.com/AltairaLabs/PromptKit/server/a2a/v2"
)

// More ways of running a model round, beyond matrix_entries_test.go: the
// lower-level stream, the A2A server, multi-agent sessions, compositions
// opened directly, workflows reopened or in a later turn, and the voice paths
// (realtime audio, VAD, OpenVoice). The AG-UI adapter (sdk/agui) imports this
// package, so a test in package sdk cannot drive it; it runs its turns on the
// Conversation methods the entries here and in matrix_entries_test.go cover.

func init() { mxEntries = append(mxEntries, mxExEntries...) }

// mxExWorkflowToolsPack is mxWorkflowPack whose prompts offer the drivers'
// tools, so a workflow turn can be held on a client tool or an approval.
const mxExWorkflowToolsPack = `{
	"id": "mx-wf-tools", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {
		"triage": {"id": "triage", "name": "t", "version": "1.0.0", "system_template": "You help.",
			"tools": ["review", "locate", "approve"]},
		"work": {"id": "work", "name": "w", "version": "1.0.0", "system_template": "You help.",
			"tools": ["review", "locate", "approve"]}
	},
	"tools": {
		"locate": {"name": "locate", "description": "Client tool", "parameters": {"type": "object", "properties": {}}},
		"approve": {"name": "approve", "description": "Gated tool", "parameters": {"type": "object", "properties": {}}}
	},
	"workflow": {"version": 2, "entry": "triage", "states": {
		"triage": {"prompt_task": "triage", "on_event": {"Work": "work"}},
		"work": {"prompt_task": "work", "on_event": {"Back": "triage"}}
	}}
}`

// mxExTwoStepCompositionPack runs a composition whose second agent step takes
// the first's output.
const mxExTwoStepCompositionPack = `{
	"id": "mx-comp2", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {"work": {"id": "work", "name": "w", "version": "1.0.0", "system_template": "You help.", "tools": []}},
	"workflow": {"version": 1, "entry": "compose", "states": {
		"compose": {"orchestration": "composition", "composition": "flow", "terminal": true}}},
	"compositions": {"flow": {"version": 1,
		"steps": [
			{"id": "first", "kind": "agent", "prompt_task": "work", "input": "${input}",
				"tools": [], "termination": {"max_steps": 50}},
			{"id": "ag", "kind": "agent", "prompt_task": "work", "input": "${first}",
				"tools": [], "termination": {"max_steps": 50}, "depends_on": ["first"]}
		],
		"output": "ag"}}
}`

// mxExAgentsPack is mxChatPack as the entry agent of a multi-agent pack whose
// member helper it can call.
const mxExAgentsPack = `{
	"id": "mx-agents", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {
		"chat": {"id": "chat", "name": "Chat", "version": "1.0.0",
			"system_template": "You help.", "tools": ["review", "locate", "approve", "helper"]},
		"helper": {"id": "helper", "name": "Helper", "version": "1.0.0",
			"system_template": "You help.", "tools": ["review", "locate", "approve"]}
	},
	"tools": {
		"locate": {"name": "locate", "description": "Client tool", "parameters": {"type": "object", "properties": {}}},
		"approve": {"name": "approve", "description": "Gated tool", "parameters": {"type": "object", "properties": {}}}
	},
	"agents": {"entry": "chat", "members": {"chat": {}, "helper": {"description": "Helps"}}}
}`

var mxExHelperCall = types.MessageToolCall{ID: "mx-help", Name: "a2a__helper", Args: []byte(`{"query":"ada"}`)}

// mxExAudio is one 100 ms frame of 16 kHz PCM16 silence: what a microphone
// sends a realtime session, which starts the model's turn itself.
func mxExAudio() []byte { return make([]byte, 3200) }

// mxExAwaitRounds waits until the provider has run the round under test and,
// when the feature makes calls, the round its answers went to, or the one that re-asks.
func mxExAwaitRounds(c *mxCell, p *mxProvider, target int) {
	c.t.Helper()
	want := target + 1
	if len(c.f.calls) > 0 {
		want++
	}
	if c.f.reasks {
		want++
	}
	require.Eventually(c.t, func() bool { return len(p.recorded()) >= want }, mxWait, mxTick,
		"the model ran %d rounds, want %d", len(p.recorded()), want)
}

// mxExRealtime is a realtime provider that creates a fresh mxSession for
// each session it is asked for, playing that session's script. With audio,
// a session's first audio chunk starts a model turn, as a provider's
// server-side turn detection does.
type mxExRealtime struct {
	*mock.StreamingProvider
	audio    bool
	mu       sync.Mutex
	scripts  [][][]types.MessageToolCall
	sessions []*mxSession
}

func newMxExRealtime(audioTurns bool, scripts ...[][]types.MessageToolCall) *mxExRealtime {
	return &mxExRealtime{StreamingProvider: mock.NewStreamingProvider("rt", "rt", false), audio: audioTurns,
		scripts: scripts}
}

func (p *mxExRealtime) CreateStreamSession(
	_ context.Context, cfg *providers.StreamingInputConfig,
) (providers.StreamInputSession, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var script [][]types.MessageToolCall
	if n := len(p.sessions); n < len(p.scripts) {
		script = p.scripts[n]
	}
	s := &mxSession{MockStreamSession: mock.NewMockStreamSession(), script: script, system: cfg.SystemInstruction}
	s.setHeld(cfg.Tools)
	p.sessions = append(p.sessions, s)
	if p.audio {
		return &mxExAudioSession{mxSession: s}, nil
	}
	return s, nil
}

// session waits for the i'th session and returns it.
func (p *mxExRealtime) session(c *mxCell, i int) *mxSession {
	c.t.Helper()
	require.Eventually(c.t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.sessions) > i
	}, mxWait, mxTick, "session %d was never created", i)
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sessions[i]
}

// mxExAudioSession starts a model turn on its first audio chunk, after
// transcribing the caller's words as "ada" (a final input transcription, as
// a provider with input transcription delivers it).
type mxExAudioSession struct {
	*mxSession
	once sync.Once
}

func (s *mxExAudioSession) SendChunk(ctx context.Context, chunk *types.MediaChunk) error {
	if err := s.MockStreamSession.SendChunk(ctx, chunk); err != nil {
		return err
	}
	if chunk != nil && len(chunk.Data) > 0 {
		s.once.Do(func() {
			go func() {
				s.EmitChunk(&providers.StreamChunk{Metadata: map[string]any{
					"type": "input_transcription", "transcription": "ada", "transcription_final": true}})
				s.next()
			}()
		})
	}
	return nil
}

// realtimeOptions are the cell's options for a realtime conversation.
func (c *mxCell) mxExRealtimeOptions(p providers.Provider, extra ...Option) []Option {
	return c.options(p, append([]Option{WithStreamingConfig(convDuplexAudio), WithConversationID(c.env.convID)},
		extra...)...)
}

// mxExOpenRealtime opens the chat pack as a realtime conversation with open,
// and drains its responses.
func (c *mxCell) mxExOpenRealtime(
	p *mxExRealtime, open func(path string, opts ...Option) (*Conversation, error),
) *Conversation {
	c.t.Helper()
	conv, err := open(c.packPath(mxChatPack), c.mxExRealtimeOptions(p)...)
	require.NoError(c.t, err)
	c.t.Cleanup(func() { _ = conv.Close() })
	c.drain(conv)
	return conv
}

// mxExOpenVAD opens the chat pack as a VAD-mode voice conversation whose
// speech-to-text hears transcripts, on a provider that plays script.
func (c *mxCell) mxExOpenVAD(script [][]types.MessageToolCall, transcripts ...string) (*Conversation, *mxProvider) {
	c.t.Helper()
	p := newMxProvider(script...)
	conv, err := OpenDuplex(c.packPath(mxChatPack), "chat", c.options(p, WithConversationID(c.env.convID),
		WithVADMode(newScriptedSTT(transcripts...), newConvMockTTSService(), vadTestConfig()))...)
	require.NoError(c.t, err)
	c.t.Cleanup(func() { _ = conv.Close() })
	c.drain(conv)
	return conv, p
}

// mxExServeA2A serves conv, as A2AOpener's adapter serves the conversations
// it opens, to one A2A context.
func (c *mxCell) mxExServeA2A(conv *Conversation) *a2a.Client {
	var once sync.Once
	opener := func(string) (a2aserver.Conversation, error) {
		var served a2aserver.Conversation
		once.Do(func() { served = &streamConvAdapter{convAdapter: convAdapter{c: conv}} })
		if served == nil {
			c.t.Errorf("the A2A server opened a second conversation")
			return nil, ErrConversationClosed
		}
		return served, nil
	}
	ts := httptest.NewServer(NewA2AServer(opener).Handler())
	c.t.Cleanup(ts.Close)
	return a2a.NewClient(ts.URL)
}

func mxExA2AMessage(text string) *a2a.SendMessageRequest {
	return &a2a.SendMessageRequest{
		Message: a2a.Message{Role: a2a.RoleUser, Parts: []a2a.Part{{Text: a2aTextPtr(text)}}},
	}
}

// mxExOpenAgents opens the multi-agent pack on a provider that plays script.
func (c *mxCell) mxExOpenAgents(script [][]types.MessageToolCall, extra ...Option) (*MultiAgentSession, *mxProvider) {
	c.t.Helper()
	p := newMxProvider(script...)
	sess, err := OpenMultiAgent(c.packPath(mxExAgentsPack), c.options(p, extra...)...)
	require.NoError(c.t, err)
	c.t.Cleanup(func() { _ = sess.Close() })
	return sess, p
}

var mxExEntries = []mxEntry{
	{"StreamRaw", func(c *mxCell) *mxObs {
		conv, p := c.openUnary(c.script())
		c.late(conv)
		ch, err := conv.StreamRaw(context.Background(), "ada")
		if err != nil && c.failed(err) {
			return c.errObs(p.recorded(), 0, conv)
		}
		var text string
		for chunk := range ch {
			if chunk.Error != nil && err == nil {
				err = chunk.Error
			}
			text += chunk.Text
		}
		if c.failed(err) {
			return c.errObs(p.recorded(), 0, conv)
		}
		return c.unaryObs(p, 0, conv, text)
	}},
	{"A2A message/send", func(c *mxCell) *mxObs {
		conv, p := c.openUnary(c.script())
		c.late(conv)
		task, err := c.mxExServeA2A(conv).SendMessage(context.Background(), mxExA2AMessage("ada"))
		if err == nil && task.Status.State == a2a.TaskStateFailed {
			err = mxExA2AFailure(task.Status)
		}
		if c.failed(err) {
			return c.errObs(p.recorded(), 0, conv)
		}
		return c.unaryObs(p, 0, conv, orchArtifactText(task.Artifacts))
	}},
	{"A2A message/stream", func(c *mxCell) *mxObs {
		conv, p := c.openUnary(c.script())
		c.late(conv)
		events, err := c.mxExServeA2A(conv).SendMessageStream(context.Background(), mxExA2AMessage("ada"))
		require.NoError(c.t, err)
		var arts []a2a.Artifact
		for ev := range events {
			if ev.Error != nil && err == nil {
				err = ev.Error
			}
			if u := ev.StatusUpdate; u != nil && u.Status.State == a2a.TaskStateFailed && err == nil {
				err = mxExA2AFailure(u.Status)
			}
			if ev.ArtifactUpdate != nil {
				arts = append(arts, ev.ArtifactUpdate.Artifact)
			}
		}
		if c.failed(err) {
			return c.errObs(p.recorded(), 0, conv)
		}
		return c.unaryObs(p, 0, conv, orchArtifactText(arts))
	}},
	{"MultiAgentSession.Send, entry round", func(c *mxCell) *mxObs {
		sess, p := c.mxExOpenAgents(c.script())
		entry, ok := sess.Entry().(*Conversation)
		require.True(c.t, ok, "the entry agent is a single-prompt conversation")
		c.env.convID = entry.ID()
		c.late(entry)
		resp, err := sess.Send(context.Background(), "ada")
		if c.failed(err) {
			return c.errObs(mxExOwnRounds(c, p, entry), 0, entry)
		}
		return c.roundsObs(mxExOwnRounds(c, p, entry), 0, entry, resp.Text())
	}},
	{"MultiAgentSession.Send, member round", func(c *mxCell) *mxObs {
		sess, p := c.mxExOpenAgents(c.script([]types.MessageToolCall{mxExHelperCall}))
		member, ok := sess.Members()["helper"].(*Conversation)
		require.True(c.t, ok, "the member agent is a single-prompt conversation")
		// The call has a conversation of its own, like the member's.
		c.env.convID = sess.Entry().(*Conversation).ID() + "/helper-1"
		c.late(member)
		_, err := sess.Send(context.Background(), "ada")
		own, openErr := member.anew(c.env.convID)
		require.NoError(c.t, openErr)
		c.t.Cleanup(func() { _ = own.Close() })
		if c.failed(err) {
			return c.errObs(mxExOwnRounds(c, p, own), 0, own)
		}
		return c.roundsObs(mxExOwnRounds(c, p, own), 0, own, mxExLastAssistantText(own))
	}},
	{"MultiAgentSession.Send, shared member round", func(c *mxCell) *mxObs {
		sess, p := c.mxExOpenAgents(c.script([]types.MessageToolCall{mxExHelperCall}), WithSharedAgentConversations())
		member, ok := sess.Members()["helper"].(*Conversation)
		require.True(c.t, ok, "the member agent is a single-prompt conversation")
		c.env.convID = member.ID()
		c.late(member)
		_, err := sess.Send(context.Background(), "ada")
		if c.failed(err) {
			return c.errObs(mxExOwnRounds(c, p, member), 0, member)
		}
		return c.roundsObs(mxExOwnRounds(c, p, member), 0, member, mxExLastAssistantText(member))
	}},
	{"OpenComposition then Send", func(c *mxCell) *mxObs {
		p := newMxProvider(c.script()...)
		conv, err := OpenComposition(c.packPath(mxCompositionPack), "flow",
			c.options(p, WithConversationID(c.env.convID))...)
		require.NoError(c.t, err)
		c.t.Cleanup(func() { _ = conv.Close() })
		c.late(conv)
		resp, err := conv.Send(context.Background(), "ada", c.sendOpts()...)
		if c.failed(err) {
			return c.errObs(p.recorded(), 0, conv)
		}
		return c.unaryObs(p, 0, conv, resp.Text())
	}},
	{"workflow composition, second step", func(c *mxCell) *mxObs {
		wc, p := c.openWorkflow(mxExTwoStepCompositionPack, c.script(nil))
		c.late(wc.ActiveConversation())
		resp, err := wc.Send(context.Background(), "ada", c.sendOpts()...)
		if c.failed(err) {
			return c.errObs(p.recorded(), 1, wc.ActiveConversation())
		}
		return c.unaryObs(p, 1, wc.ActiveConversation(), resp.Text())
	}},
	{"workflow Send, second turn in the work state", func(c *mxCell) *mxObs {
		wc, p := c.openWorkflow(mxWorkflowPack, c.script([]types.MessageToolCall{transitionCall("mx-t1", "Work")}, nil))
		_, err := wc.Send(context.Background(), "hello")
		require.NoError(c.t, err)
		require.Equal(c.t, "work", wc.CurrentState())
		c.late(wc.ActiveConversation())
		resp, err := wc.Send(context.Background(), "ada", c.sendOpts()...)
		if c.failed(err) {
			return c.errObs(p.recorded(), 2, wc.ActiveConversation())
		}
		return c.unaryObs(p, 2, wc.ActiveConversation(), resp.Text())
	}},
	{"ResumeWorkflow then Send", func(c *mxCell) *mxObs {
		path := c.packPath(mxWorkflowPack)
		p := newMxProvider(c.script([]types.MessageToolCall{transitionCall("mx-t1", "Work")}, nil)...)
		first, err := OpenWorkflow(path, c.options(p, WithConversationID(c.env.convID))...)
		require.NoError(c.t, err)
		_, err = first.Send(context.Background(), "hello")
		require.NoError(c.t, err)
		require.Equal(c.t, "work", first.CurrentState())
		require.NoError(c.t, first.Close())

		wc, err := ResumeWorkflow(c.env.convID, path, c.options(p)...)
		require.NoError(c.t, err)
		c.t.Cleanup(func() { _ = wc.Close() })
		require.Equal(c.t, "work", wc.CurrentState())
		c.late(wc.ActiveConversation())
		resp, err := wc.Send(context.Background(), "ada", c.sendOpts()...)
		if c.failed(err) {
			return c.errObs(p.recorded(), 2, wc.ActiveConversation())
		}
		return c.unaryObs(p, 2, wc.ActiveConversation(), resp.Text())
	}},
	{"workflow Resume after a client tool", func(c *mxCell) *mxObs {
		wc, p := c.openWorkflow(mxExWorkflowToolsPack, c.script([]types.MessageToolCall{mxLocateCall}))
		conv := wc.ActiveConversation()
		desc, err := conv.ToolRegistry().GetTool("locate")
		require.NoError(c.t, err)
		desc.Mode = "client"
		ctx := context.Background()
		resp, err := wc.Send(ctx, "ada")
		require.NoError(c.t, err)
		require.True(c.t, resp.HasPendingClientTools(), "the turn is held on locate")
		c.late(conv)
		require.NoError(c.t, conv.SendToolResult(ctx, mxLocateCall.ID, "Paris"))
		resp, err = wc.ActiveConversation().Resume(ctx)
		if c.failed(err) {
			return c.errObs(p.recorded(), 1, conv)
		}
		return c.unaryObs(p, 1, conv, resp.Text())
	}},
	{"workflow Continue after an approval hold", func(c *mxCell) *mxObs {
		wc, p := c.openWorkflow(mxExWorkflowToolsPack, c.script([]types.MessageToolCall{mxApproveCall}))
		conv := wc.ActiveConversation()
		conv.OnToolAsync("approve",
			func(map[string]any) sdktools.PendingResult {
				return sdktools.PendingResult{Reason: "requires_approval"}
			},
			func(map[string]any) (any, error) { return "approved", nil })
		ctx := context.Background()
		resp, err := wc.Send(ctx, "ada")
		require.NoError(c.t, err)
		require.Len(c.t, resp.PendingTools(), 1, "the turn is held on approve")
		c.late(conv)
		_, err = conv.ResolveTool(ctx, resp.PendingTools()[0].ID)
		require.NoError(c.t, err)
		resp, err = wc.ActiveConversation().Continue(ctx)
		if c.failed(err) {
			return c.errObs(p.recorded(), 1, conv)
		}
		return c.unaryObs(p, 1, conv, resp.Text())
	}},
	{"VAD voice turn", func(c *mxCell) *mxObs {
		conv, p := c.mxExOpenVAD(c.script(), "ada")
		c.late(conv)
		speakOneUtterance(c.t, conv)
		return c.mxExVADObs(conv, p, 0, 0)
	}},
	{"VAD voice turn, second utterance", func(c *mxCell) *mxObs {
		conv, p := c.mxExOpenVAD(c.script(nil), "hello", "ada")
		speakOneUtterance(c.t, conv)
		convWaitMessages(c.t, conv, 2)
		c.late(conv)
		speakOneUtterance(c.t, conv)
		return c.mxExVADObs(conv, p, 1, 2)
	}},
	{"duplex SendChunk audio", func(c *mxCell) *mxObs {
		p := newMxExRealtime(true, c.script())
		conv := c.mxExOpenRealtime(p, func(path string, opts ...Option) (*Conversation, error) {
			return OpenDuplex(path, "chat", opts...)
		})
		c.late(conv)
		c.sendFailed(conv.SendChunk(context.Background(), &providers.StreamChunk{
			MediaData: &providers.StreamMediaData{MIMEType: "audio/pcm", Data: mxExAudio()}}))
		return c.duplexObs(p.session(c, 0), 0, conv)
	}},
	{"PackTemplate.OpenDuplex then SendText", func(c *mxCell) *mxObs {
		p := newMxExRealtime(false, c.script())
		conv := c.mxExOpenRealtime(p, func(path string, opts ...Option) (*Conversation, error) {
			tmpl, err := LoadTemplate(path, WithSkipSchemaValidation())
			if err != nil {
				return nil, err
			}
			return tmpl.OpenDuplex("chat", opts...)
		})
		c.late(conv)
		c.sendFailed(conv.SendText(context.Background(), "ada"))
		return c.duplexObs(p.session(c, 0), 0, conv)
	}},
	{"duplex Fork then SendText", func(c *mxCell) *mxObs {
		p := newMxExRealtime(false, [][]types.MessageToolCall{nil}, c.script())
		parent := c.mxExOpenRealtime(p, func(path string, opts ...Option) (*Conversation, error) {
			return OpenDuplex(path, "chat", opts...)
		})
		require.NoError(c.t, parent.SendText(context.Background(), "hello"))
		convWaitMessages(c.t, parent, 2)
		fork, err := parent.Fork()
		require.NoError(c.t, err)
		c.t.Cleanup(func() { _ = fork.Close() })
		c.drain(fork)
		c.late(fork)
		c.sendFailed(fork.SendText(context.Background(), "ada"))
		return c.duplexObs(p.session(c, 1), 0, fork)
	}},
	{"ResumeDuplex then SendText", func(c *mxCell) *mxObs {
		p := newMxExRealtime(false, [][]types.MessageToolCall{nil}, c.script())
		path := c.packPath(mxChatPack)
		first, err := OpenDuplex(path, "chat", c.mxExRealtimeOptions(p)...)
		require.NoError(c.t, err)
		convDrain(c.t, first)
		require.NoError(c.t, first.SendText(context.Background(), "hello"))
		convWaitMessages(c.t, first, 2)
		require.NoError(c.t, first.Close())

		conv, err := ResumeDuplex(c.env.convID, path, "chat", c.mxExRealtimeOptions(p)...)
		require.NoError(c.t, err)
		c.t.Cleanup(func() { _ = conv.Close() })
		c.drain(conv)
		c.late(conv)
		c.sendFailed(conv.SendText(context.Background(), "ada"))
		return c.duplexObs(p.session(c, 1), 0, conv)
	}},
	{"OpenVoice Start, audio turn", func(c *mxCell) *mxObs {
		p := newMxExRealtime(true, c.script())
		src := audio.NewMemSource(audio.KindAudio, 4)
		voice := &fakeAudioSession{sources: []audio.Source{src}, sinks: []audio.Sink{audio.NewMemSink(audio.KindAudio)}}
		conv, err := OpenVoice(c.packPath(mxChatPack), "chat", c.mxExRealtimeOptions(p, WithAudioSession(voice),
			// Start owns the response stream; its observer sees a turn's error.
			WithVoiceObserver(func(chunk providers.StreamChunk) {
				if chunk.Error != nil {
					c.sawErr(chunk.Error)
				}
			}))...)
		require.NoError(c.t, err)
		c.t.Cleanup(func() { _ = conv.Close() })
		c.late(conv)
		ctx, cancel := context.WithCancel(context.Background())
		started := make(chan error, 1)
		go func() {
			err := conv.Start(ctx)
			if err != nil {
				c.sawErr(err) // a turn's error ends the voice session
			}
			started <- err
		}()
		c.t.Cleanup(func() {
			cancel()
			select {
			case <-started:
			case <-time.After(mxWait):
				c.t.Errorf("Start did not return after its context was canceled")
			}
		})
		src.Push(audio.MediaFrame{Kind: audio.KindAudio, Data: mxExAudio(),
			Format: audio.Format{SampleRate: 16000, Channels: 1}})
		return c.duplexObs(p.session(c, 0), 0, conv)
	}},
}

// mxExVADObs waits for the VAD voice turn under test, the conversation's
// turn index turn, to end, and observes it: the model ran its round (and the
// round its answers went to), or, for a feature that ends the round before
// the model is called, the turn stored its reply. heldBefore is how many
// messages the conversation held before the turn.
func (c *mxCell) mxExVADObs(conv *Conversation, p *mxProvider, target, heldBefore int) *mxObs {
	c.t.Helper()
	if c.f.wantErr {
		obs := c.errObs(p.recorded(), target, conv)
		obs.noText = true
		return obs
	}
	if c.f.skipsRound {
		convWaitMessages(c.t, conv, heldBefore+2)
	} else {
		mxExAwaitRounds(c, p, target)
	}
	obs := c.unaryObs(p, target, conv, "")
	obs.noText = true
	return obs
}

// mxExA2AFailure is the error a failed A2A task reports: its status message.
func mxExA2AFailure(status a2a.TaskStatus) error {
	if status.Message != nil {
		for _, part := range status.Message.Parts {
			if part.Text != nil {
				return errors.New("A2A task failed: " + *part.Text)
			}
		}
	}
	return errors.New("A2A task failed")
}

// mxExOwnRounds are the rounds conv ran of those p recorded, in order. The
// agents of a multi-agent session share one provider, so its recorded rounds
// interleave theirs; each round's provider call event names the conversation
// that made it.
func mxExOwnRounds(c *mxCell, p *mxProvider, conv *Conversation) []mxRound {
	c.t.Helper()
	rounds := p.recorded()
	var calls []*events.Event
	require.Eventually(c.t, func() bool {
		calls = calls[:0]
		for _, e := range c.env.seen() {
			if e.Type == events.EventProviderCallCompleted || e.Type == events.EventProviderCallFailed {
				calls = append(calls, e)
			}
		}
		return len(calls) >= len(rounds)
	}, mxWait, mxTick, "a provider call event for each of the %d rounds", len(rounds))
	require.Len(c.t, calls, len(rounds), "one provider call event per round")
	slices.SortFunc(calls, func(a, b *events.Event) int { return cmp.Compare(a.Sequence, b.Sequence) })
	var own []mxRound
	for i, e := range calls {
		if e.ConversationID == conv.ID() {
			own = append(own, rounds[i])
		}
	}
	return own
}

// mxExLastAssistantText is the text of conv's last assistant message.
func mxExLastAssistantText(conv *Conversation) string {
	msgs := conv.Messages(context.Background())
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" {
			return msgs[i].GetContent()
		}
	}
	return ""
}
