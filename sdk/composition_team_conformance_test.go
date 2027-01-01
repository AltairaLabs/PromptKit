package sdk

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// teamFixtures is where make conformance-fixtures puts the spec's fixtures for RFC 0022. Their
// format is conformance/README.md in promptpack-spec.
var teamFixtures = cmp.Or(os.Getenv("TEAM_FIXTURES"), "../runtime/composition/team/teamtest/testdata/teams")

type teamGate struct {
	Output any  `yaml:"output"`
	Error  bool `yaml:"error"`
	Denied bool `yaml:"denied"`
	Held   bool `yaml:"held"`
}

type teamSees struct {
	Post        string `yaml:"post"`
	Author      string `yaml:"author"`
	Type        string `yaml:"type"`
	Withdrawn   bool   `yaml:"withdrawn"`
	WithdrawnBy string `yaml:"withdrawn_by"`
}

type teamOp struct {
	Member  string            `yaml:"member"`
	Do      string            `yaml:"do"`
	As      string            `yaml:"as"`
	Type    string            `yaml:"type"`
	Body    string            `yaml:"body"`
	Cites   []string          `yaml:"cites"`
	Expect  string            `yaml:"expect"`
	Sees    []teamSees        `yaml:"sees"`
	Post    string            `yaml:"post"`
	Task    string            `yaml:"task"`
	Outcome string            `yaml:"outcome"`
	Role    string            `yaml:"role"`
	Target  string            `yaml:"target"`
	Tool    string            `yaml:"tool"`
	Call    string            `yaml:"call"`
	Result  any               `yaml:"result"`
	Error   bool              `yaml:"error"`
	Denied  bool              `yaml:"denied"`
	Held    bool              `yaml:"held"`
	Output  any               `yaml:"output"`
	Gate    *teamGate         `yaml:"gate"`
	WokenBy map[string]string `yaml:"woken_by"`
}

type teamScript struct {
	Start     []string `yaml:"start"`
	SizeLimit int      `yaml:"size_limit"`
	Script    []teamOp `yaml:"script"`
}

type teamFixture struct {
	Description string                 `yaml:"description"`
	Pack        string                 `yaml:"pack"`
	Composition string                 `yaml:"composition"`
	AppliesTo   string                 `yaml:"applies_to"`
	Input       any                    `yaml:"input"`
	Team        map[string]*teamScript `yaml:"team"`
	Expect      struct {
		Status      string                           `yaml:"status"`
		FailedStep  string                           `yaml:"failed_step"`
		Started     []string                         `yaml:"started"`
		StepOutput  map[string]any                   `yaml:"step_output"`
		GateCalls   map[string][]any                 `yaml:"gate_calls"`
		Attempts    map[string][]string              `yaml:"attempts"`
		Organizers  map[string][]string              `yaml:"organizers"`
		MemberCalls map[string]map[string]*modelCall `yaml:"member_calls"`
	} `yaml:"expect"`
}

// teamEvent is something a team's script waits for: a member asks its model, or a command was
// done on its board.
type teamEvent struct {
	ask *teamAsk
	cmd *team.Command
	res *team.Result
}

// teamAsk is a member that waits for its model's reply.
type teamAsk struct {
	member string
	msgs   []types.Message
	reply  chan mock.Turn
}

// teamPlay plays the script of one team step.
type teamPlay struct {
	run    *teamRunner
	path   string
	script *teamScript
	events chan teamEvent

	id     string            // of the team that runs now
	ids    map[string]string // by label
	tasks  map[string]string // by member: the task it was added with
	number map[string]int
	asks   map[string]*teamAsk
	read   map[string]int  // how many of a member's messages were looked at
	runs   map[string]bool // the members that run, or are to
	ended  bool
	now    *teamOp // carried out now
	held   *teamOp // the call that waits
	gate   *teamGate
	ran    map[string]int // how often each call to search ran, by label
}

// teamRunner is the model, the tools and the host of a fixture.
type teamRunner struct {
	*mock.ToolProvider
	t     *testing.T
	board team.Board
	conv  *Conversation

	paused chan *Response // the run waits for an answer
	goOn   chan struct{}  // and has it

	mu     sync.Mutex
	plays  map[string]*teamPlay
	first  map[string]*modelCall // by path and member ID
	system []string
	keys   []string
	gates  map[string][]any
	tried  map[string][]string
}

func (*teamRunner) SupportsStreaming() bool { return false }

func (*teamRunner) BuildTooling(offered []*providers.ToolDescriptor) (providers.ProviderTools, error) {
	names := []string{}
	for _, tool := range offered {
		names = append(names, tool.Name)
	}
	return names, nil
}

func (r *teamRunner) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, offered providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	step := stepOf(&req)
	path, member := step[:strings.LastIndex(step, "/")], step[strings.LastIndex(step, "/")+1:]
	names, _ := offered.([]string)
	r.mu.Lock()
	if r.first[step] == nil {
		r.first[step] = &modelCall{System: req.System, User: req.Messages[len(req.Messages)-1].GetContent(), Tools: names}
	}
	r.system = append(r.system, req.System)
	play := r.plays[path]
	r.mu.Unlock()
	ask := &teamAsk{member: member, msgs: slices.Clone(req.Messages), reply: make(chan mock.Turn, 1)}
	select {
	case play.events <- teamEvent{ask: ask}:
	case <-ctx.Done():
		return providers.PredictionResponse{}, nil, ctx.Err()
	}
	select {
	case turn := <-ask.reply:
		resp := providers.PredictionResponse{Content: turn.Content}
		for i, call := range turn.ToolCalls {
			raw, _ := json.Marshal(call.Arguments)
			resp.ToolCalls = append(resp.ToolCalls, types.MessageToolCall{ID: fmt.Sprint("c", i), Name: call.Name, Args: raw})
		}
		return resp, resp.ToolCalls, nil
	case <-ctx.Done():
		return providers.PredictionResponse{}, nil, ctx.Err()
	}
}

// Create, Apply and the others are the default board's, which tells the scripts what it does.
type scriptedBoard struct {
	team.Board
	run *teamRunner
}

func (b *scriptedBoard) Create(ctx context.Context, id string, cfg *team.Config) error {
	path := id[strings.Index(id, "/")+1 : strings.LastIndex(id, "#")]
	b.run.mu.Lock()
	play := b.run.plays[path]
	b.run.mu.Unlock()
	if play == nil {
		return fmt.Errorf("no team is scripted for %s", path)
	}
	play.begin(id, cfg)
	b.Watch(id, func(cmd *team.Command, res *team.Result) { play.events <- teamEvent{cmd: cmd, res: res} })
	return b.Board.Create(ctx, id, cfg)
}

func (b *scriptedBoard) Watch(id string, seen func(*team.Command, *team.Result)) func() {
	return b.Board.(team.Watcher).Watch(id, seen)
}

// begin names the members of a new team.
func (p *teamPlay) begin(id string, cfg *team.Config) {
	p.run.mu.Lock()
	defer p.run.mu.Unlock()
	p.id, p.ended = id, false
	p.ids, p.tasks, p.number = map[string]string{}, map[string]string{}, map[string]int{}
	p.asks, p.read, p.runs = map[string]*teamAsk{}, map[string]int{}, map[string]bool{}
	count := map[string]int{}
	for i, role := range cfg.Start {
		count[role]++
		if i < len(p.script.Start) {
			p.ids[p.script.Start[i]] = fmt.Sprintf("%s-%d", role, count[role])
			p.runs[p.ids[p.script.Start[i]]] = true
		}
	}
}

// next takes the next event, and reports whether there was one in time.
func (p *teamPlay) next(what string) *teamEvent {
	select {
	case e := <-p.events:
		if e.res != nil {
			p.follow(&e)
		}
		switch {
		case e.ask != nil:
			p.asks[e.ask.member] = e.ask
		case e.res.Refused == "" && e.cmd.Kind == team.DoStart:
			p.number[e.cmd.Member] = e.res.Number
		case e.res.End != nil:
			p.ended = true
		}
		return &e
	case <-time.After(10 * time.Second):
		assert.Fail(p.run.t, "nothing happened", "%s: %s", p.path, what)
		return nil
	}
}

// follow notes who runs, by what was done on the board.
func (p *teamPlay) follow(e *teamEvent) {
	for _, due := range e.res.Wake {
		p.runs[due.Member] = true
	}
	switch {
	case e.cmd.Kind == team.DoPause && e.res.Delivery == nil, e.cmd.Kind == team.DoGone:
		delete(p.runs, e.cmd.Member)
	case e.cmd.Kind == team.DoRetire:
		delete(p.runs, e.cmd.Target)
	}
}

// answer has the conversation answer the call it has paused for, as it does when nobody in
// the team can go on.
func (p *teamPlay) answer(op *teamOp, denied bool) bool {
	r := p.run
	var resp *Response
	select {
	case resp = <-r.paused:
	case <-time.After(10 * time.Second):
		return assert.Fail(r.t, "the run did not pause", op.Do)
	}
	defer func() { r.goOn <- struct{}{} }()
	if !assert.Len(r.t, resp.PendingTools(), 1) {
		return false
	}
	id, err := resp.PendingTools()[0].ID, error(nil)
	if denied {
		_, err = r.conv.RejectTool(r.t.Context(), id, "No.")
	} else {
		_, err = r.conv.ResolveTool(r.t.Context(), id)
	}
	return assert.NoError(r.t, err)
}

// play carries out the script, in order.
func (p *teamPlay) play() {
	for p.current() == "" {
		if p.next("the team to start") == nil {
			return
		}
	}
	for _, label := range p.script.Start { // so that all have started, whoever acts first
		for id := p.lookup(label); p.asks[id] == nil; {
			if p.next(label+" to start") == nil {
				return
			}
		}
	}
	for i := range p.script.Script {
		op := &p.script.Script[i]
		what := fmt.Sprintf("operation %d, %s by %q", i+1, op.Do, op.Member)
		p.run.mu.Lock()
		p.now = op
		p.run.mu.Unlock()
		ok := false
		switch {
		case op.Do == "lose":
			ok = p.lose(op)
		case op.Member == "" || op.Member == "host":
			ok = p.host(op, what)
		default:
			ok = p.member(op, what)
		}
		if !ok {
			assert.Fail(p.run.t, "it was not carried out", "%s: %s", p.path, what)
			return
		}
	}
	p.rest()
}

func (p *teamPlay) lookup(label string) string {
	p.run.mu.Lock()
	defer p.run.mu.Unlock()
	return p.ids[label]
}

func (p *teamPlay) name(label, id string) {
	p.run.mu.Lock()
	defer p.run.mu.Unlock()
	p.ids[label] = id
}

// rest has the members that still reply pause, until the team has ended.
func (p *teamPlay) rest() {
	reminded := map[string]bool{}
	for !p.ended {
		for id, ask := range p.asks {
			delete(p.asks, id)
			if news := p.told(ask); strings.Contains(news, `"kind":"unclosed"`) {
				assert.False(p.run.t, reminded[id], "%s was reminded again", id)
				reminded[id] = true
			}
			ask.reply <- mock.Turn{Content: "I wait."}
		}
		if p.next("the team to end") == nil {
			return
		}
	}
}

// told is what a member was given since its script last looked.
func (p *teamPlay) told(ask *teamAsk) string {
	var news []string
	for _, msg := range ask.msgs[min(p.read[ask.member], len(ask.msgs)):] {
		if msg.Role == "user" {
			news = append(news, msg.GetContent())
		}
	}
	p.read[ask.member] = len(ask.msgs)
	return strings.Join(news, "\n")
}

// turnOf waits until a member's model is asked.
func (p *teamPlay) turnOf(id, what string) *teamAsk {
	for p.asks[id] == nil {
		if p.ended && p.path != "" {
			// A retry has a team of its own.
			if e := p.next(what); e == nil {
				return nil
			}
			continue
		}
		if p.next(what) == nil {
			return nil
		}
	}
	ask := p.asks[id]
	delete(p.asks, id)
	return ask
}

func (p *teamPlay) member(op *teamOp, what string) bool {
	t := p.run.t
	id := p.lookup(op.Member)
	if p.left(id) {
		return p.late(op, id)
	}
	if p.ended { // of the attempt that failed
		old := p.id
		for p.current() == old {
			if p.next(what) == nil {
				return false
			}
		}
		id = p.lookup(op.Member)
	}
	ask := p.turnOf(id, what+": nothing woke it")
	if ask == nil {
		return false
	}
	news := p.told(ask)
	for kind, label := range op.WokenBy {
		p.checkWoken(what, news, kind, label, op.WokenBy)
	}
	turn := p.reply(op, id)
	ask.reply <- turn
	return p.finish(t, op, id, what)
}

func (p *teamPlay) current() string {
	p.run.mu.Lock()
	defer p.run.mu.Unlock()
	return p.id
}

func (p *teamPlay) checkWoken(what, news, kind, label string, by map[string]string) {
	id := p.lookup(label)
	want := ""
	switch kind {
	case "outcome", "holder":
		return
	case "message":
		want = id // its text
	case "closed":
		if task := p.tasks[id]; task != "" {
			id = task
		}
		want = fmt.Sprintf(`{"kind":"closed","post":%q,"outcome":%q}`, id, by["outcome"])
	case "unclosed":
		want = fmt.Sprintf(`{"kind":"unclosed","post":%q`, id)
		if holder := by["holder"]; holder != "" {
			want += fmt.Sprintf(`,"holder":%q`, p.lookup(holder))
		}
	default:
		want = fmt.Sprintf(`{"kind":%q,"post":%q`, kind, id)
	}
	assert.Contains(p.run.t, news, want, what)
}

// left reports whether a member is no longer in the team.
func (p *teamPlay) left(id string) bool {
	posts, err := p.run.board.Read(p.run.t.Context(), p.current(), team.Reader{Host: true}, &team.Query{Types: []team.PostType{team.Notice}})
	assert.NoError(p.run.t, err)
	return slices.ContainsFunc(posts, func(post team.Post) bool { return strings.Contains(post.Body, "retired "+id+" ") })
}

// late is an operation that was on its way when its member was retired.
func (p *teamPlay) late(op *teamOp, id string) bool {
	assert.Equal(p.run.t, "refused", op.Expect)
	if op.Do == "read" {
		_, err := p.run.board.Read(p.run.t.Context(), p.id, team.Reader{Member: id, Number: p.number[id]}, &team.Query{})
		return errors.Is(err, team.ErrNotMember)
	}
	res, err := p.run.board.Apply(p.run.t.Context(), p.id, &team.Command{
		ID: "late-" + op.As, Kind: team.DoPost, Member: id, Number: p.number[id],
		Post: &team.NewPost{Type: team.PostType(op.Type), Body: op.Body},
	})
	p.next("the late command")
	return err == nil && res.Refused != ""
}

func (p *teamPlay) cites(labels []string) []any {
	cites := []any{}
	for _, label := range labels {
		id, kind := p.lookup(label), "post"
		if strings.Contains(id, "/call-") || id == "" {
			kind = "call"
		}
		if id == "" {
			id = "no-such-call"
		}
		cites = append(cites, map[string]any{"kind": kind, "id": id})
	}
	return cites
}

// reply is an operation as its member's model gives it.
func (p *teamPlay) reply(op *teamOp, id string) mock.Turn {
	tool, args := "team__"+op.Do, map[string]any{}
	switch op.Do {
	case "reply":
		return mock.Turn{Content: op.Body}
	case "wait", "read":
	case "post":
		args = map[string]any{"type": op.Type, "body": op.Body, "cites": p.cites(op.Cites)}
	case "withdraw":
		tool, args = "team__revise", map[string]any{"post_id": p.lookup(op.Post), "withdraw": true}
	case "claim":
		args["task_id"] = p.lookup(op.Task)
	case "close":
		task := p.tasks[id]
		if op.Task != "" {
			task = p.lookup(op.Task)
		}
		args = map[string]any{"task_id": task, "outcome": op.Outcome}
	case "add":
		args["role"] = op.Role
		if op.Task != "" {
			args["tasks"] = []any{op.Task}
		}
	case "retire":
		args["member"] = p.lookup(op.Target)
	case "finish":
		args["output"] = op.Output
		if op.Gate != nil {
			p.run.mu.Lock()
			p.gate = op.Gate
			p.run.mu.Unlock()
		}
	case "call":
		tool, args = op.Tool, map[string]any{"label": op.As}
	default:
		assert.Fail(p.run.t, "no such operation", op.Do)
	}
	return mock.Turn{ToolCalls: []mock.ToolCall{{Name: tool, Arguments: args}}}
}

// finish waits until an operation has been done, and checks what came of it.
func (p *teamPlay) finish(t *testing.T, op *teamOp, id, what string) bool {
	for {
		if p.ended && op.Expect == "" {
			return true
		}
		e := p.next(what + " to be done")
		if e == nil {
			return false
		}
		if e.ask != nil && e.ask.member == id {
			return p.checkResult(t, op, e.ask, what)
		}
		if e.cmd == nil || e.cmd.Member != id {
			continue
		}
		switch {
		case e.cmd.Kind == team.DoPause && e.res.Delivery == nil:
			return op.Expect == ""
		case e.cmd.Kind == team.DoCalls && e.cmd.Calls[0].Status == team.CallHeld:
			p.name(op.As, e.cmd.Calls[0].ID)
			if op.Denied {
				p.apply(&team.Command{ID: "deny-" + op.As, Kind: team.DoDecide, Target: e.cmd.Calls[0].ID,
					Decision: &team.Decision{Denied: true, Reason: "No."}})
			}
		case e.cmd.Kind == team.DoGate && e.cmd.Gate == team.GateHeld && op.Gate != nil && op.Gate.Denied:
			p.apply(&team.Command{ID: "deny-gate", Kind: team.DoDecide, Decision: &team.Decision{Denied: true, Reason: "No."}})
		}
	}
}

// checkResult checks what a member was told of its operation, as it goes on.
func (p *teamPlay) checkResult(t *testing.T, op *teamOp, ask *teamAsk, what string) bool {
	var last *types.MessageToolResult
	for i := range ask.msgs {
		if ask.msgs[i].ToolResult != nil {
			last = ask.msgs[i].ToolResult
		}
	}
	switch {
	case op.Do == "wait" || op.Do == "reply":
		return true // told something at once
	case last == nil:
		return assert.Fail(t, "no result", what)
	case op.Expect == "refused":
		return assert.NotEmpty(t, last.Error, "%s: want a refusal, got %s", what, last.GetTextContent())
	case op.Do == "call":
		var is struct {
			ID string `json:"call_id"`
		}
		_ = json.NewDecoder(strings.NewReader(last.GetTextContent())).Decode(&is)
		if is.ID != "" {
			p.name(op.As, is.ID)
		}
		return true
	case last.Error != "":
		return assert.Fail(t, "refused", "%s: %s", what, last.Error)
	}
	var got struct {
		PostID  string   `json:"post_id"`
		Members []string `json:"members"`
		Posts   []struct {
			teamSees
			ID          string `json:"id"`
			WithdrawnBy string `json:"withdrawn_by"`
		} `json:"posts"`
	}
	if !assert.NoError(t, json.Unmarshal([]byte(last.GetTextContent()), &got), what) {
		return false
	}
	switch op.Do {
	case "post":
		p.name(op.As, got.PostID)
	case "add":
		p.name(op.As, got.Members[0])
		posts, err := p.run.board.Read(t.Context(), p.id, team.Reader{Host: true}, &team.Query{Types: []team.PostType{team.Task}})
		assert.NoError(t, err)
		for _, post := range posts {
			if post.Holder == got.Members[0] {
				p.tasks[got.Members[0]] = post.ID
			}
		}
	case "read":
		seen := []teamSees{}
		for _, post := range got.Posts {
			if post.Author == "runtime" {
				continue
			}
			post.teamSees.Post, post.teamSees.Author = p.label(post.ID), p.label(post.Author)
			post.teamSees.WithdrawnBy = post.WithdrawnBy
			seen = append(seen, post.teamSees)
		}
		assert.Equal(t, append([]teamSees{}, op.Sees...), seen, what)
	}
	return true
}

func (p *teamPlay) label(id string) string {
	p.run.mu.Lock()
	defer p.run.mu.Unlock()
	for label, known := range p.ids {
		if known == id {
			return label
		}
	}
	return id
}

// apply gives the board a command of the host's.
func (p *teamPlay) apply(cmd *team.Command) bool {
	res, err := p.run.board.Apply(p.run.t.Context(), p.current(), cmd)
	return assert.NoError(p.run.t, err) && assert.Empty(p.run.t, res.Refused)
}

func (p *teamPlay) host(op *teamOp, what string) bool {
	cmd := &team.Command{ID: "host-" + what}
	switch op.Do {
	case "withdraw":
		cmd.Kind, cmd.Target = team.DoHostWithdraw, p.lookup(op.Post)
	case "message":
		p.name(op.As, op.Body)
		cmd.Kind, cmd.Member = team.DoMessage, p.lookup(op.Target)
		cmd.Message, _ = json.Marshal(op.Body)
	case "decide":
		p.run.mu.Lock()
		p.held = op
		p.run.mu.Unlock()
		if len(p.runs) == 0 {
			return p.answer(op, op.Denied)
		}
		cmd.Kind, cmd.Target, cmd.Decision = team.DoDecide, p.lookup(op.Call), &team.Decision{Denied: op.Denied}
	case "decide_gate":
		p.run.mu.Lock()
		p.gate = op.Gate
		p.run.mu.Unlock()
		if len(p.runs) == 0 {
			return p.answer(op, op.Gate.Denied)
		}
		cmd.Kind, cmd.Decision = team.DoDecide, &team.Decision{Denied: op.Gate.Denied}
	default:
		return assert.Fail(p.run.t, "no such operation", op.Do)
	}
	if !p.apply(cmd) {
		return false
	}
	for op.Do == "decide" && !op.Denied { // it is done once the call has run
		e := p.next(what + ": the call to run")
		if e == nil {
			return false
		}
		if e.cmd != nil && e.cmd.Kind == team.DoCalls && e.cmd.Calls[0].ID == cmd.Target &&
			e.cmd.Calls[0].Status == team.CallReturned {
			break
		}
	}
	return true
}

// lose is the end of a member's executor.
func (p *teamPlay) lose(op *teamOp) bool {
	id := p.lookup(op.Member)
	return p.apply(&team.Command{ID: "lose-" + id, Kind: team.DoGone, Member: id, Number: p.number[id], Lost: true, Reason: "gone"})
}

// place is the play, and the operation, that a tool's call belongs to.
func (r *teamRunner) place(call *ToolCall) *teamPlay {
	r.mu.Lock()
	defer r.mu.Unlock()
	path := call.StepAttempt[strings.Index(call.StepAttempt, "/")+1:]
	return r.plays[path[:strings.Index(path, "#")]]
}

// holds is asked without the attempt that makes a call: a fixture that holds one has one team.
func (r *teamRunner) holds(_ context.Context, call ToolCall) sdktools.PendingResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.plays) > 1 {
		return sdktools.PendingResult{}
	}
	var p *teamPlay
	for _, p = range r.plays {
	}
	if call.Name == "check_answer" {
		if p.gate != nil && (p.gate.Held || p.gate.Denied) {
			return sdktools.PendingResult{Reason: "held"}
		}
	} else if p.now.Held || p.now.Denied {
		return sdktools.PendingResult{Reason: "held"}
	}
	return sdktools.PendingResult{}
}

func (r *teamRunner) tool(_ context.Context, call ToolCall) (any, error) {
	p := r.place(&call)
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.NotContains(r.t, r.keys, call.CallKey, "another call has this call key")
	assert.True(r.t, strings.HasPrefix(call.CallKey, call.StepAttempt+"/"), call.CallKey)
	r.keys = append(r.keys, call.CallKey)
	if call.Name == "check_answer" {
		r.gates[p.path] = append(r.gates[p.path], any(call.Args))
		if p.gate == nil {
			return nil, errors.New("no gate is scripted")
		}
		if p.gate.Error {
			return nil, errors.New("the check broke")
		}
		return p.gate.Output, nil
	}
	op := p.now
	label, _ := call.Args["label"].(string)
	if p.held != nil && p.held.Call == label {
		op = p.held
	} else {
		assert.False(r.t, op.Held, "%s ran before it was approved", label)
	}
	p.ran[label]++
	assert.Equal(r.t, 1, p.ran[label], "%s ran more than once", label)
	if op.Error {
		return nil, errors.New("the search broke")
	}
	return op.Result, nil
}

// The runner is a host's step executor too, which notes how each attempt ended.
func (r *teamRunner) StepStarted(context.Context, string) (bool, error) { return true, nil }

func (r *teamRunner) ExecuteStep(
	ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	result, err := inProcess(ctx)
	if err == nil && result.Status != steps.StatusPending {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.tried[req.StepID] = append(r.tried[req.StepID],
			strings.Replace(string(result.Status), string(steps.StatusComplete), "succeeded", 1))
	}
	return result, err
}

func runTeamFixture(t *testing.T, fx *teamFixture, packJSON []byte) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.CopyFS(filepath.Join(dir, "schemas"), os.DirFS(filepath.Join(teamFixtures, "schemas"))))
	path := filepath.Join(dir, "fixture.pack.json")
	require.NoError(t, os.WriteFile(path, packJSON, 0o600))
	r := &teamRunner{
		ToolProvider: mock.NewToolProvider("m", "m", false, nil), t: t, plays: map[string]*teamPlay{},
		first: map[string]*modelCall{}, gates: map[string][]any{}, tried: map[string][]string{},
		paused: make(chan *Response, 1), goOn: make(chan struct{}),
	}
	r.board = &scriptedBoard{Board: team.NewBoard(team.NewMemoryJournal()), run: r}
	most := limits.Limits{TeamConcurrency: 10, RetryAttempts: 2}
	for step, script := range fx.Team {
		r.plays[step] = &teamPlay{
			run: r, path: step, script: script, events: make(chan teamEvent, 1000), ran: map[string]int{},
		}
		most.TeamMembers = script.SizeLimit
	}
	conv, err := OpenComposition(path, fx.Composition, WithProvider(r), WithStepExecutor(r), WithLimits(most),
		WithTeam(r.board, WithTeamPrompt(func(*capability.TeamMember) string { return "" })))
	require.NoError(t, err)
	defer func() { _ = conv.Close() }()
	r.conv = conv
	conv.OnToolAsyncCall("search", r.holds, r.tool)
	conv.OnToolAsyncCall("check_answer", r.holds, r.tool)
	none := fx.Expect.MemberCalls != nil
	for _, calls := range fx.Expect.MemberCalls {
		for _, call := range calls {
			none = none && call == nil
		}
	}
	var plays sync.WaitGroup
	if !none {
		for _, p := range r.plays {
			plays.Go(p.play)
		}
	}
	input, err := json.Marshal(fx.Input)
	require.NoError(t, err)
	ctx := boundedContext(t)
	resp, err := conv.Send(ctx, string(input))
	for err == nil && len(resp.PendingTools()) > 0 {
		r.paused <- resp
		select {
		case <-r.goOn:
			resp, err = conv.Continue(ctx)
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	plays.Wait()

	if fx.Expect.Status == "failed" {
		require.ErrorContains(t, err, `step "`+fx.Expect.FailedStep+`": `)
	} else {
		require.NoError(t, err)
		for _, output := range fx.Expect.StepOutput {
			want, err := json.Marshal(output)
			require.NoError(t, err)
			assert.JSONEq(t, string(want), string(resp.CompositionOutput()))
		}
	}
	r.check(t, fx, none)
}

// check checks what a fixture expects of the models, the gate and the attempts.
func (r *teamRunner) check(t *testing.T, fx *teamFixture, none bool) {
	t.Helper()
	if none {
		assert.Empty(t, r.first, "no member is to start")
		return
	}
	for step, want := range fx.Expect.GateCalls {
		got, _ := json.Marshal(append([]any{}, r.gates[step]...))
		expected, _ := json.Marshal(want)
		assert.JSONEq(t, string(expected), string(got), "gate calls")
	}
	for step, want := range fx.Expect.Attempts {
		assert.Equal(t, want, r.tried[step])
	}
	for step, want := range fx.Expect.Organizers {
		for _, label := range r.plays[step].script.Start {
			call := r.first[step+"/"+r.plays[step].ids[label]]
			for _, tool := range []string{"team__add", "team__assign", "team__retire", "team__finish"} {
				assert.Equal(t, slices.Contains(want, label), slices.Contains(call.Tools, tool), "%s for %s", tool, label)
			}
		}
	}
	for step, calls := range fx.Expect.MemberCalls {
		for label, want := range calls {
			got := r.first[step+"/"+r.plays[step].ids[label]]
			assert.Equal(t, want.System, got.System)
			if text, ok := want.User.(string); ok {
				assert.Equal(t, text, got.User)
			} else {
				expected, _ := json.Marshal(want.User)
				assert.JSONEq(t, string(expected), got.User.(string))
			}
			assert.ElementsMatch(t, want.Tools, slices.DeleteFunc(slices.Clone(got.Tools), func(name string) bool {
				return strings.HasPrefix(name, "team__")
			}))
		}
	}
	for _, p := range r.plays {
		for i := range p.script.Script {
			if body := p.script.Script[i].Body; body != "" {
				for _, system := range r.system {
					assert.NotContains(t, system, body, "a post in a member's system prompt")
				}
			}
		}
	}
}

// The PromptPack spec's own fixtures for RFC 0022 (make conformance-fixtures).
func TestTeamConformance(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(teamFixtures, "*.yaml"))
	require.NoError(t, err)
	files = slices.DeleteFunc(files, func(f string) bool { return filepath.Base(f) == "pack.yaml" })
	require.NotEmpty(t, files)
	raw, err := os.ReadFile(filepath.Join(teamFixtures, "pack.yaml"))
	require.NoError(t, err)
	var pack map[string]any
	require.NoError(t, yaml.Unmarshal(raw, &pack))
	packJSON, err := json.Marshal(pack)
	require.NoError(t, err)
	for _, file := range files {
		t.Run(strings.TrimSuffix(filepath.Base(file), ".yaml"), func(t *testing.T) {
			if filepath.Base(file) == "user-post.yaml" {
				t.Skip("people do not post on this board")
			}
			content, err := os.ReadFile(file)
			require.NoError(t, err)
			var fx teamFixture
			dec := yaml.NewDecoder(bytes.NewReader(content))
			dec.KnownFields(true) // a field this runner does not know is a rule it does not check
			require.NoError(t, dec.Decode(&fx))
			if fx.AppliesTo == "without_teams" {
				comps, err := composition.ParseConfig(pack["compositions"])
				require.NoError(t, err)
				available := composition.Available{Prompts: []string{"lead", "worker"}, Tools: []string{"search"},
					Supports: composition.RuntimeSupport{Gates: true}}
				assert.Contains(t, composition.Validate(fx.Composition, comps[fx.Composition], available).Errors,
					`compositions["led"].steps["solve"]: kind "team" is not supported by this runtime (RFC 0022)`)
				return
			}
			require.Empty(t, fx.AppliesTo)
			runTeamFixture(t, &fx, packJSON)
		})
	}
}
