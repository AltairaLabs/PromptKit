package sdk

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// The feature × entry-point matrix (matrix_test.go) runs every session
// feature through every way of running a model round. This file is the
// harness: the recording providers, the packs, and the cell each feature and
// entry point share.

// mxRound is what one model round was sent, by a unary provider or a realtime
// session.
type mxRound struct {
	// system is the request's system prompt; for a realtime session, the
	// instruction it was created with.
	system string
	// messages are the request's messages; nil for a realtime session.
	messages []types.Message
	// tools are the names of the tools offered, in order.
	tools []string
	// schemas are the offered tools' input schemas, by name.
	schemas map[string]string
	// format is the request's response format.
	format *providers.ResponseFormat
	// metadata is the request's metadata.
	metadata map[string]any
}

// mxProvider plays a script, one round's calls per round, then answers "ok",
// and records every round. It streams when asked to, so the streaming entry
// points take the streaming path.
type mxProvider struct {
	*mock.ToolProvider
	mu     sync.Mutex
	script [][]types.MessageToolCall
	rounds []mxRound
}

func newMxProvider(script ...[]types.MessageToolCall) *mxProvider {
	return &mxProvider{ToolProvider: mock.NewToolProvider("mx", "mx-model", false, nil), script: script}
}

func (p *mxProvider) SupportsStreaming() bool { return true }

func (p *mxProvider) record(req *providers.PredictionRequest, offered providers.ProviderTools) []types.MessageToolCall {
	round := mxRound{system: req.System, messages: slices.Clone(req.Messages), format: req.ResponseFormat,
		metadata: req.Metadata, schemas: map[string]string{}}
	if descs, ok := offered.([]*providers.ToolDescriptor); ok {
		for _, d := range descs {
			round.tools = append(round.tools, d.Name)
			round.schemas[d.Name] = string(d.InputSchema)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rounds = append(p.rounds, round)
	if n := len(p.rounds); n <= len(p.script) {
		return p.script[n-1]
	}
	return nil
}

// mxGoQuiet is the name of a scripted call that is not a call: a round whose
// script is mxGoQuietRound records the request, then the model goes quiet
// until the round's context ends, and the round fails with the context's
// error. A realtime session given it sends nothing.
const mxGoQuiet = "mx-go-quiet"

// mxGoQuietRound is a feature's calls for a round in which the model goes
// quiet (mxGoQuiet).
var mxGoQuietRound = []types.MessageToolCall{{ID: mxGoQuiet, Name: mxGoQuiet}}

// mxQuiet reports whether calls are mxGoQuietRound.
func mxQuiet(calls []types.MessageToolCall) bool {
	return len(calls) == 1 && calls[0].Name == mxGoQuiet
}

func (p *mxProvider) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, offered providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	calls := p.record(&req, offered)
	if mxQuiet(calls) {
		<-ctx.Done()
		return providers.PredictionResponse{}, nil, ctx.Err()
	}
	if len(calls) > 0 {
		return providers.PredictionResponse{ToolCalls: calls}, calls, nil
	}
	return providers.PredictionResponse{Content: "ok"}, nil, nil
}

func (p *mxProvider) Predict(ctx context.Context, req providers.PredictionRequest) (providers.PredictionResponse, error) {
	resp, _, err := p.PredictWithTools(ctx, req, nil, "")
	return resp, err
}

func (p *mxProvider) PredictStreamWithTools(
	ctx context.Context, req providers.PredictionRequest, offered providers.ProviderTools, _ string,
) (<-chan providers.StreamChunk, error) {
	calls := p.record(&req, offered)
	ch := make(chan providers.StreamChunk, 2)
	if mxQuiet(calls) {
		go func() {
			<-ctx.Done()
			ch <- providers.StreamChunk{Error: ctx.Err()}
			close(ch)
		}()
		return ch, nil
	}
	if len(calls) > 0 {
		finish := "tool_calls"
		ch <- providers.StreamChunk{ToolCalls: calls, FinishReason: &finish}
	} else {
		finish := "stop"
		ch <- providers.StreamChunk{Content: "ok", Delta: "ok", FinishReason: &finish}
	}
	close(ch)
	return ch, nil
}

func (p *mxProvider) PredictStream(ctx context.Context, req providers.PredictionRequest) (<-chan providers.StreamChunk, error) {
	return p.PredictStreamWithTools(ctx, req, nil, "")
}

func (p *mxProvider) recorded() []mxRound {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.rounds)
}

// mxSession is a realtime session that plays its script, one model turn's
// calls for each text input and each batch of tool responses, then answers
// "done". It records the tools and instruction it held when the model made
// each call, and every response it was given.
type mxSession struct {
	*mock.MockStreamSession
	mu        sync.Mutex
	script    [][]types.MessageToolCall
	step      int
	system    string
	held      []string
	heldDefs  map[string]string
	turns     []mxRound
	responses []providers.ToolResponse
}

func (s *mxSession) next() {
	s.mu.Lock()
	var calls []types.MessageToolCall
	if s.step < len(s.script) {
		calls = s.script[s.step]
		s.step++
	}
	s.turns = append(s.turns, mxRound{system: s.system, tools: slices.Clone(s.held), schemas: maps.Clone(s.heldDefs)})
	s.mu.Unlock()
	if mxQuiet(calls) {
		return
	}
	if len(calls) > 0 {
		finish := "tool_calls"
		go s.EmitChunk(&providers.StreamChunk{ToolCalls: calls, FinishReason: &finish})
		return
	}
	stop := "stop"
	go s.EmitChunk(&providers.StreamChunk{Content: "done", Delta: "done", FinishReason: &stop})
}

func (s *mxSession) SendText(context.Context, string) error {
	s.next()
	return nil
}

func (s *mxSession) SendToolResponses(_ context.Context, rs []providers.ToolResponse) error {
	s.mu.Lock()
	s.responses = append(s.responses, rs...)
	s.mu.Unlock()
	s.next()
	return nil
}

func (s *mxSession) SendToolResponse(ctx context.Context, id, result string) error {
	return s.SendToolResponses(ctx, []providers.ToolResponse{{ToolCallID: id, Result: result}})
}

func (s *mxSession) UpdateTools(_ context.Context, defs []providers.StreamingToolDefinition) error {
	s.setHeld(defs)
	return nil
}

func (s *mxSession) setHeld(defs []providers.StreamingToolDefinition) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held = s.held[:0]
	s.heldDefs = map[string]string{}
	for _, d := range defs {
		s.held = append(s.held, d.Name)
		schema, _ := json.Marshal(d.Parameters)
		s.heldDefs[d.Name] = string(schema)
	}
}

func (s *mxSession) response(id string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.responses {
		if r.ToolCallID == id {
			return r.Result, true
		}
	}
	return "", false
}

func (s *mxSession) recorded() []mxRound {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.turns)
}

// mxDuplexProvider creates its one session with the tools and instruction it
// is given.
type mxDuplexProvider struct {
	*mock.StreamingProvider
	sess *mxSession
}

func (p *mxDuplexProvider) CreateStreamSession(
	_ context.Context, cfg *providers.StreamingInputConfig,
) (providers.StreamInputSession, error) {
	p.sess.setHeld(cfg.Tools)
	p.sess.mu.Lock()
	p.sess.system = cfg.SystemInstruction
	p.sess.mu.Unlock()
	return p.sess, nil
}

// mxRan is a call the cell's host executor ran.
type mxRan struct {
	Name string
	Args string
}

// mxHost is the host's executor. It holds every call to review (a pending
// AsyncCallExecutor result) and runs every other call, recording it.
type mxHost struct {
	mu  sync.Mutex
	ran []mxRan
}

func (*mxHost) Name() string { return "mx-host" }

func (e *mxHost) Execute(_ context.Context, d *tools.ToolDescriptor, args json.RawMessage) (json.RawMessage, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ran = append(e.ran, mxRan{Name: d.Name, Args: string(args)})
	return json.RawMessage(`{"host":"` + d.Name + `"}`), nil
}

func (e *mxHost) ExecuteCallAsync(
	ctx context.Context, d *tools.ToolDescriptor, call tools.ToolCall,
) (*tools.ToolExecutionResult, error) {
	if d.Name == "review" {
		return &tools.ToolExecutionResult{
			Status:      tools.ToolStatusPending,
			PendingInfo: &tools.PendingToolInfo{Reason: "review", ToolName: d.Name},
		}, nil
	}
	content, err := e.Execute(ctx, d, call.Args)
	return &tools.ToolExecutionResult{Status: tools.ToolStatusComplete, Content: content}, err
}

func (e *mxHost) runs() []mxRan {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.ran)
}

// register registers the host's tools names on reg, run by e.
func (e *mxHost) register(t *testing.T, reg *tools.Registry, names ...string) {
	t.Helper()
	reg.RegisterExecutor(e)
	for _, name := range names {
		if _, err := reg.GetTool(name); err == nil {
			continue
		}
		require.NoError(t, reg.Register(&tools.ToolDescriptor{
			Name: name, Description: "Host tool " + name, Mode: e.Name(),
			InputSchema: json.RawMessage(`{"type":"object","properties":{"who":{"type":"string"}}}`),
		}))
	}
}

// The packs. Every prompt's tools list names the drivers' tools: locate (a
// client tool when a driver makes it one), review (held by the host),
// approve (gated on approval). A feature adds its own tools with mxPack.

const mxChatPack = `{
	"id": "mx-chat", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {"chat": {"id": "chat", "name": "Chat", "version": "1.0.0",
		"system_template": "You help.", "tools": ["review", "locate", "approve"]}},
	"tools": {
		"locate": {"name": "locate", "description": "Client tool", "parameters": {"type": "object", "properties": {}}},
		"approve": {"name": "approve", "description": "Gated tool", "parameters": {"type": "object", "properties": {}}}
	}
}`

// mxWorkflowPack moves from triage to work.
const mxWorkflowPack = `{
	"id": "mx-wf", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {
		"triage": {"id": "triage", "name": "t", "version": "1.0.0", "system_template": "You help.", "tools": []},
		"work": {"id": "work", "name": "w", "version": "1.0.0", "system_template": "You help.", "tools": []}
	},
	"workflow": {"version": 2, "entry": "triage", "states": {
		"triage": {"prompt_task": "triage", "on_event": {"Work": "work"}},
		"work": {"prompt_task": "work", "on_event": {"Back": "triage"}}
	}}
}`

// mxCompositionPack runs a composition with one agent step.
const mxCompositionPack = `{
	"id": "mx-comp", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {"work": {"id": "work", "name": "w", "version": "1.0.0", "system_template": "You help.", "tools": []}},
	"workflow": {"version": 1, "entry": "compose", "states": {
		"compose": {"orchestration": "composition", "composition": "flow", "terminal": true}}},
	"compositions": {"flow": {"version": 1,
		"steps": [{"id": "ag", "kind": "agent", "prompt_task": "work", "input": "${input}",
			"tools": [], "termination": {"max_steps": 50}}],
		"output": "ag"}}
}`

// mxPack is a pack document a feature edits.
type mxPack map[string]any

// addTools adds names to every prompt's tools list and every composition
// agent step's tools list.
func (p mxPack) addTools(names ...string) {
	for _, v := range p.objects("prompts") {
		v["tools"] = mxAppend(v["tools"], names)
	}
	for _, comp := range p.objects("compositions") {
		steps, _ := comp["steps"].([]any)
		for _, s := range steps {
			if step, ok := s.(map[string]any); ok {
				step["tools"] = mxAppend(step["tools"], names)
			}
		}
	}
}

// defineTool adds a tool definition to the pack's tools.
func (p mxPack) defineTool(name string, def map[string]any) {
	all, _ := p["tools"].(map[string]any)
	if all == nil {
		all = map[string]any{}
		p["tools"] = all
	}
	def["name"] = name
	all[name] = def
}

// setSystem replaces every prompt's system template.
func (p mxPack) setSystem(tmpl string) {
	for _, v := range p.objects("prompts") {
		v["system_template"] = tmpl
	}
}

func (p mxPack) objects(key string) map[string]map[string]any {
	out := map[string]map[string]any{}
	all, _ := p[key].(map[string]any)
	for k, v := range all {
		if m, ok := v.(map[string]any); ok {
			out[k] = m
		}
	}
	return out
}

func mxAppend(v any, names []string) []any {
	list, _ := v.([]any)
	for _, n := range names {
		list = append(list, n)
	}
	return list
}

// mxEnv is what a cell's feature and entry point share.
type mxEnv struct {
	store  statestore.Store
	bus    *events.EventBus
	host   *mxHost
	convID string
	// entry is the name of the entry point the cell runs.
	entry string

	evMu   sync.Mutex
	events []*events.Event
}

// is reports whether the cell's entry point is of kind (mxEntryKinds).
func (e *mxEnv) is(kind string) bool {
	return slices.Contains(mxEntryKinds[e.entry], kind)
}

func (e *mxEnv) seen() []*events.Event {
	e.evMu.Lock()
	defer e.evMu.Unlock()
	return slices.Clone(e.events)
}

// mxFeature is a session feature. It configures the cell, and asserts on the
// round the entry point runs.
type mxFeature struct {
	name string
	// pack edits the pack before Open.
	pack func(p mxPack)
	// opts are options added at Open.
	opts func(t *testing.T, env *mxEnv) []Option
	// late runs on the conversation the entry point drives, after Open and
	// any turn the entry point needs first, before the round under test.
	late func(t *testing.T, env *mxEnv, conv *Conversation)
	// calls are the model's calls on the round under test.
	calls []types.MessageToolCall
	// check asserts on what the cell observed.
	check func(t *testing.T, obs *mxObs)
	// sendOpts are options for the call that starts the round under test.
	// Entry points whose call takes none (mxSendOptEntries) do not apply.
	sendOpts func(t *testing.T, env *mxEnv) []SendOption
	// skipsRound marks a feature that ends the round under test before the
	// model is called, such as an input guardrail that blocks it.
	skipsRound bool
	// reasks marks a feature whose turn ends by asking the model once more for the answer.
	reasks bool
	// wantErr marks a feature that ends the turn of the round under test with
	// an error: the entry point's call, or a realtime or VAD session's
	// response stream, must report one, and check reads it in mxObs.err.
	wantErr bool
	// notApplicable names the entry points the feature cannot apply to, with
	// why. Every other entry point runs.
	notApplicable map[string]string
}

// mxObs is what a cell observed.
type mxObs struct {
	env *mxEnv
	// rounds are every model round the conversation ran; target is the
	// index of the one the entry point ran.
	rounds []mxRound
	target int
	// results are the answers the model got to the target round's calls,
	// by call ID.
	results map[string]string
	// text is the reply the entry point returned.
	text string
	// conv is the conversation the entry point drove.
	conv *Conversation
	// duplex reports a realtime session.
	duplex bool
	// resp is the Response the entry point returned, when it returns one.
	resp *Response
	// noText reports an entry point that returns no reply text: a VAD voice
	// turn's reply is spoken, on the response channel the harness drains.
	noText bool
	// err is the error the turn ended with, for a feature with wantErr.
	err error
}

// round is the round under test.
func (o *mxObs) round(t *testing.T) mxRound {
	t.Helper()
	require.Greater(t, len(o.rounds), o.target, "the model was called for the round under test")
	return o.rounds[o.target]
}

// mxCell is one feature run through one entry point.
type mxCell struct {
	t   *testing.T
	f   *mxFeature
	env *mxEnv

	errMu sync.Mutex
	err   error // the error the turn under test ended with (wantErr)
}

// failed takes the error of the call that starts the round under test. A
// feature without wantErr requires none. One with wantErr requires one:
// failed records it and reports true, and the entry point returns
// c.errObs at once.
func (c *mxCell) failed(err error) bool {
	c.t.Helper()
	if !c.f.wantErr {
		require.NoError(c.t, err)
		return false
	}
	require.Error(c.t, err, "the call that starts the round under test fails")
	c.sawErr(err)
	return true
}

// sendFailed is failed for a realtime or VAD session's input call, whose
// turn reports its error on the response stream: with wantErr the call may
// succeed, and duplexObs or mxExVADObs then waits for the stream's error.
func (c *mxCell) sendFailed(err error) bool {
	c.t.Helper()
	if err == nil || !c.f.wantErr {
		require.NoError(c.t, err)
		return false
	}
	c.sawErr(err)
	return true
}

// sawErr records the first error the turn under test reported.
func (c *mxCell) sawErr(err error) {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	if c.err == nil {
		c.err = err
	}
}

// awaitErr waits for the turn under test to report an error.
func (c *mxCell) awaitErr() error {
	c.t.Helper()
	var err error
	require.Eventually(c.t, func() bool {
		c.errMu.Lock()
		defer c.errMu.Unlock()
		err = c.err
		return err != nil
	}, 5*time.Second, 5*time.Millisecond, "the turn under test never reported an error")
	return err
}

// errObs is the observation of a turn that failed: the rounds the model
// ran, and the error.
func (c *mxCell) errObs(rounds []mxRound, target int, conv *Conversation) *mxObs {
	obs := c.roundsObs(rounds, target, conv, "")
	obs.err = c.awaitErr()
	return obs
}

// streamText reads a stream to its end and returns its text and the first
// error chunk's error.
func (c *mxCell) streamText(ch <-chan StreamChunk) (string, error) {
	var text, reasoning string
	var err error
	for chunk := range ch {
		if chunk.Error != nil && err == nil {
			err = chunk.Error
		}
		text += chunk.Text
		if chunk.Type == ChunkReasoning {
			reasoning += chunk.Reasoning
		}
	}
	mxStreamedReasoning.Store(c.t, reasoning)
	return text, err
}

// drain reads a duplex conversation's responses, recording an error the
// turn reports.
func (c *mxCell) drain(conv *Conversation) {
	c.t.Helper()
	ch, err := conv.Response()
	require.NoError(c.t, err)
	go func() {
		for chunk := range ch {
			if chunk.Error != nil {
				c.sawErr(chunk.Error)
			}
		}
	}()
}

func newMxCell(t *testing.T, f *mxFeature) *mxCell {
	env := &mxEnv{store: statestore.NewMemoryStore(), bus: events.NewEventBus(), host: &mxHost{},
		convID: "mx-" + t.Name()}
	t.Cleanup(env.bus.Close)
	env.bus.SubscribeAll(func(e *events.Event) {
		env.evMu.Lock()
		env.events = append(env.events, e)
		env.evMu.Unlock()
	})
	return &mxCell{t: t, f: f, env: env}
}

// packPath writes base, edited by the feature, and returns its path.
func (c *mxCell) packPath(base string) string {
	c.t.Helper()
	var p mxPack
	require.NoError(c.t, json.Unmarshal([]byte(base), &p))
	if c.f.pack != nil {
		c.f.pack(p)
	}
	b, err := json.Marshal(p)
	require.NoError(c.t, err)
	return writeWorkflowTestPack(c.t, string(b))
}

// options are the cell's options: provider, state store, event bus, and the
// feature's.
func (c *mxCell) options(provider providers.Provider, extra ...Option) []Option {
	opts := []Option{WithProvider(provider), WithSkipSchemaValidation(), WithStateStore(c.env.store),
		WithEventBus(c.env.bus)}
	opts = append(opts, extra...)
	if c.f.opts != nil {
		opts = append(opts, c.f.opts(c.t, c.env)...)
	}
	return opts
}

// sendOpts are the feature's options for the call that starts the round.
func (c *mxCell) sendOpts() []SendOption {
	if c.f.sendOpts == nil {
		return nil
	}
	return c.f.sendOpts(c.t, c.env)
}

// respObs records the Response the entry point returned.
func (c *mxCell) respObs(obs *mxObs, resp *Response) *mxObs {
	obs.resp = resp
	return obs
}

// late runs the feature's late setup on conv.
func (c *mxCell) late(conv *Conversation) {
	if c.f.late != nil {
		c.f.late(c.t, c.env, conv)
	}
}

// script is the provider script: the prelude's rounds, then the feature's
// calls on the round under test.
func (c *mxCell) script(prelude ...[]types.MessageToolCall) [][]types.MessageToolCall {
	return append(slices.Clone(prelude), c.f.calls)
}

// unaryObs builds the observation of a unary conversation whose round under
// test is target.
func (c *mxCell) unaryObs(p *mxProvider, target int, conv *Conversation, text string) *mxObs {
	return c.roundsObs(p.recorded(), target, conv, text)
}

// roundsObs builds the observation of a unary conversation that ran rounds,
// whose round under test is target.
func (c *mxCell) roundsObs(rounds []mxRound, target int, conv *Conversation, text string) *mxObs {
	obs := &mxObs{env: c.env, rounds: rounds, target: target, conv: conv, text: text, results: map[string]string{}}
	if target+1 < len(rounds) {
		for _, m := range rounds[target+1].messages {
			if m.ToolResult != nil {
				obs.results[m.ToolResult.ID] = m.ToolResult.GetTextContent()
			}
		}
	}
	return obs
}

// duplexObs builds the observation of a realtime conversation whose turn
// under test is target, once the session has answered the feature's calls.
func (c *mxCell) duplexObs(sess *mxSession, target int, conv *Conversation) *mxObs {
	c.t.Helper()
	obs := &mxObs{env: c.env, target: target, conv: conv, duplex: true, results: map[string]string{}}
	if c.f.wantErr {
		obs.err = c.awaitErr()
		obs.rounds = sess.recorded()
		return obs
	}
	for _, call := range c.f.calls {
		require.Eventually(c.t, func() bool { _, ok := sess.response(call.ID); return ok },
			5*time.Second, 5*time.Millisecond, "the session was never answered for %s", call.Name)
		obs.results[call.ID], _ = sess.response(call.ID)
	}
	if len(c.f.calls) > 0 {
		// The session's next turn, which carries the answers, is recorded
		// just after they are.
		require.Eventually(c.t, func() bool { return len(sess.recorded()) > target+1 },
			5*time.Second, 5*time.Millisecond, "the session's turn after the answers never ran")
	}
	if len(c.f.calls) == 0 && !c.f.skipsRound {
		require.Eventually(c.t, func() bool { return len(sess.recorded()) > target },
			5*time.Second, 5*time.Millisecond, "the session's turn under test never ran")
	}
	obs.rounds = sess.recorded()
	return obs
}

// openDuplex opens the chat pack as a realtime conversation whose session
// plays script, and returns the calls it holds as they are reported.
func (c *mxCell) openDuplex(script ...[]types.MessageToolCall) (
	*Conversation, *mxSession, <-chan []tools.PendingToolExecution,
) {
	c.t.Helper()
	sess := &mxSession{MockStreamSession: mock.NewMockStreamSession(), script: script}
	provider := &mxDuplexProvider{StreamingProvider: mock.NewStreamingProvider("rt", "rt", false), sess: sess}
	conv, err := OpenDuplex(c.packPath(mxChatPack), "chat",
		c.options(provider, WithStreamingConfig(convDuplexAudio), WithConversationID(c.env.convID))...)
	require.NoError(c.t, err)
	c.t.Cleanup(func() { _ = conv.Close() })
	ch, err := conv.Response()
	require.NoError(c.t, err)
	held := make(chan []tools.PendingToolExecution, 4)
	go func() {
		for chunk := range ch {
			if chunk.Error != nil {
				c.sawErr(chunk.Error)
			}
			if len(chunk.PendingTools) > 0 {
				held <- chunk.PendingTools
			}
		}
	}()
	return conv, sess, held
}

// openUnary opens the chat pack on a provider that plays script.
func (c *mxCell) openUnary(script [][]types.MessageToolCall, extra ...Option) (*Conversation, *mxProvider) {
	c.t.Helper()
	p := newMxProvider(script...)
	conv, err := Open(c.packPath(mxChatPack), "chat",
		c.options(p, append([]Option{WithConversationID(c.env.convID)}, extra...)...)...)
	require.NoError(c.t, err)
	c.t.Cleanup(func() { _ = conv.Close() })
	return conv, p
}

// openWorkflow opens a workflow pack on a provider that plays script.
func (c *mxCell) openWorkflow(pack string, script [][]types.MessageToolCall) (*WorkflowConversation, *mxProvider) {
	c.t.Helper()
	p := newMxProvider(script...)
	wc, err := OpenWorkflow(c.packPath(pack), c.options(p, WithConversationID(c.env.convID))...)
	require.NoError(c.t, err)
	c.t.Cleanup(func() { _ = wc.Close() })
	return wc, p
}

// mxStreamedReasoning is the reasoning each cell's stream carried (its
// ChunkReasoning chunks), by the cell's test.
var mxStreamedReasoning sync.Map

// mxStreamText reads a stream to its end, fails on an error chunk, and
// returns the text. The reasoning it carried is kept in mxStreamedReasoning.
func mxStreamText(t *testing.T, ch <-chan StreamChunk) string {
	t.Helper()
	var text, reasoning string
	for chunk := range ch {
		require.NoError(t, chunk.Error)
		text += chunk.Text
		if chunk.Type == ChunkReasoning {
			reasoning += chunk.Reasoning
		}
	}
	mxStreamedReasoning.Store(t, reasoning)
	return text
}

// mxAwaitHeld waits for the realtime conversation to report a held call.
func mxAwaitHeld(t *testing.T, held <-chan []tools.PendingToolExecution, id string) {
	t.Helper()
	select {
	case pending := <-held:
		require.Len(t, pending, 1)
		require.Equal(t, id, pending[0].CallID)
	case <-time.After(5 * time.Second):
		t.Fatalf("the held call %s was never reported", id)
	}
}
