package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// teamModel answers each member with the replies its step has in a mock file, and keeps
// what it was asked.
type teamModel struct {
	*mock.ToolProvider
	mu    sync.Mutex
	asked map[string][]providers.PredictionRequest // by step
	order []string
	tools map[string][]string
	fails string // the step that fails
}

func (*teamModel) SupportsStreaming() bool { return false }

func (m *teamModel) keep(req *providers.PredictionRequest, offered any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	step, _ := req.Metadata[compositionStepIDKey].(string)
	m.asked[step] = append(m.asked[step], *req)
	m.order = append(m.order, step)
	raw, _ := json.Marshal(offered)
	var named []struct{ Name string }
	_ = json.Unmarshal(raw, &named)
	m.tools[step] = nil
	for _, n := range named {
		m.tools[step] = append(m.tools[step], n.Name)
	}
	if step == m.fails {
		return errors.New("the model is down")
	}
	return nil
}

func (m *teamModel) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, offered providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	if err := m.keep(&req, offered); err != nil {
		return providers.PredictionResponse{}, nil, err
	}
	res, calls, err := m.ToolProvider.PredictWithTools(ctx, req, offered, choice)
	res.CostInfo = &one
	return res, calls, err
}

// one is what each of its answers costs.
var one = types.CostInfo{InputTokens: 1, TotalCost: 0.01}

// last is the last message of a step's nth request.
func (m *teamModel) last(t *testing.T, step string, n int) string {
	t.Helper()
	require.Greater(t, len(m.asked[step]), n, "%s was asked %d times", step, len(m.asked[step]))
	msgs := m.asked[step][n].Messages
	return msgs[len(msgs)-1].GetContent()
}

const teamStep = `{"id": "solve", "kind": "team", "goal": "Find the fault.", "roles": ["lead", "worker"],
	"start": ["lead", "worker"], "output_schema": "s.json"%s}`

type teamTest struct {
	model  *teamModel
	search *checkTool
	stage  *CompositionStage
	reply  *types.Message         // of the last run
	calls  []types.NestedToolCall // that it carries
	deps   CompositionExecutorDeps
}

// newTeamTest is a composition of the steps, whose members reply as script, the steps of a
// mock file, has it.
func newTeamTest(t *testing.T, steps, script string, change func(*CompositionExecutorDeps)) *teamTest {
	t.Helper()
	file := filepath.Join(t.TempDir(), "mock.yaml")
	require.NoError(t, os.WriteFile(file, []byte("scenarios:\n  s:\n    steps:\n"+script), 0o600))
	repo, err := mock.NewFileMockRepository(file)
	require.NoError(t, err)
	model := &teamModel{
		ToolProvider: mock.NewToolProviderWithRepository("m", "m", false, repo),
		asked:        map[string][]providers.PredictionRequest{}, tools: map[string][]string{},
	}
	prompts := prompt.NewRegistryWithRepository(newMockRepo())
	for role, template := range map[string]string{"lead": "You lead.", "worker": "You look for faults."} {
		require.NoError(t, prompts.RegisterConfig(role, &prompt.Config{Spec: prompt.Spec{
			TaskType: role, Description: "The " + role + ".", SystemTemplate: template, AllowedTools: []string{"search"},
		}}))
	}
	search := &checkTool{results: slices.Repeat([]string{`{"lines":3}`}, 20)}
	reg := tools.NewRegistry()
	reg.RegisterExecutor(search)
	for _, name := range []string{"search", "check"} {
		require.NoError(t, reg.Register(&tools.ToolDescriptor{
			Name: name, Description: name, Mode: "checker", InputSchema: json.RawMessage(`{"type":"object"}`),
		}))
	}
	var comp composition.Composition
	require.NoError(t, json.Unmarshal([]byte(`{"version": 1, "steps": [`+steps+`]}`), &comp))
	tt := &teamTest{model: model, search: search, deps: CompositionExecutorDeps{
		PromptRegistry: prompts, Provider: model, ToolRegistry: reg,
		BaseMetadata: map[string]any{"mock_scenario_id": "s"}, Limits: limits.Limits{TeamConcurrency: 1},
		SchemaResolver: func(string) (json.RawMessage, error) {
			return json.RawMessage(`{"type":"object","required":["answer"],"properties":{"answer":{"type":"string"}}}`), nil
		},
	}}
	if change != nil {
		change(&tt.deps)
	}
	tt.stage = NewCompositionStage("comp", &comp, tt.deps)
	return tt
}

func (tt *teamTest) run(t *testing.T) (string, error) {
	t.Helper()
	sent, err := process(t, tt.stage, NewMessageElement(&types.Message{Role: "user", Content: `{"items":["one","two"]}`}))
	if err != nil {
		return "", err
	}
	tt.reply = sent[len(sent)-1].Message
	tt.calls = tt.reply.NestedToolCalls()
	return tt.reply.GetContent(), nil
}

const investigate = `
      solve/lead-1:
        - tool_calls: [{name: team__post, arguments: {type: task, body: Check the disk.}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - tool_calls: [{name: team__claim, arguments: {task: lead-1/post-1}}]
        - tool_calls: [{name: search, arguments: {path: /var}}]
        - tool_calls:
            - {name: team__post, arguments: {type: fact, body: The disk is full., cites: [{kind: call, id: worker-1/call-1}]}}
            - {name: team__close, arguments: {task: lead-1/post-1, outcome: done}}
        - content: Done.
          type: text
`

func TestTeam_WorksTogether(t *testing.T) {
	var team1 team.Board
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), investigate, func(d *CompositionExecutorDeps) {
		team1 = &watched{Board: team.NewBoard(team.NewMemoryJournal())}
		d.TeamBoard = team1
	})
	out, err := tt.run(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
	assert.Equal(t, []string{`{"path":"/var"}`}, tt.search.args)
	var made []string
	for _, call := range tt.calls {
		made = append(made, call.MadeBy.Member+" "+call.Name)
	}
	assert.Equal(t, []string{"lead-1 team__post", "lead-1 team__wait", "worker-1 team__claim", "worker-1 search",
		"worker-1 team__post", "worker-1 team__close", "lead-1 team__finish"}, made)
	records := evals.ExtractToolCalls([]types.Message{*tt.reply})
	require.Len(t, records, 7)
	assert.Equal(t, &types.CallMaker{Step: "solve", Member: "worker-1", Role: "worker"}, records[3].MadeBy)
	assert.Len(t, tt.model.order, 7)
	assert.InDelta(t, 7*one.TotalCost, tt.reply.CostInfo.TotalCost, 1e-9, "what every member spent")

	lead, worker := "solve/lead-1", "solve/worker-1"
	first := tt.model.asked[lead][0]
	assert.Equal(t, "You lead.", first.System)
	require.Len(t, first.Messages, 2)
	assert.Equal(t, "Find the fault.", first.Messages[0].GetContent())
	assert.JSONEq(t, `{"you":{"id":"lead-1","role":"lead","members":[{"id":"lead-1","role":"lead"},{"id":"worker-1","role":"worker"}],
		"roles_you_can_add":[{"name":"lead","description":"The lead."},{"name":"worker","description":"The worker."}]}}`,
		tt.model.last(t, lead, 0))
	assert.NotNil(t, first.Messages[1].Meta[types.MetaTeamDelivery])
	assert.JSONEq(t, `{"you":{"id":"worker-1","role":"worker","members":[{"id":"lead-1","role":"lead"},{"id":"worker-1","role":"worker"}]}}`,
		tt.model.last(t, worker, 0))
	assert.Contains(t, tt.model.last(t, worker, 2), `{"call_id":"worker-1/call-1"}`, "what it can cite")

	assert.Contains(t, tt.model.tools[lead], "team__finish")
	assert.NotContains(t, tt.model.tools[worker], "team__finish")
	assert.Contains(t, tt.model.tools[worker], "search")

	woken := tt.model.asked[lead][2].Messages
	assert.Equal(t, "Find the fault.", woken[0].GetContent(), "it goes on with its own conversation")
	assert.JSONEq(t, `{"events":[{"kind":"closed","post":"lead-1/post-1","outcome":"done"}],"posts":[{"id":"lead-1/post-1",
		"position":1,"author":"lead-1","type":"task","body":"Check the disk.","status":"done"}]}`, tt.model.last(t, lead, 2))
	for step, asked := range tt.model.asked {
		for i := range asked {
			assert.NotContains(t, asked[i].System, "disk", "no post is in a system prompt: %s", step)
			if step == lead {
				for _, msg := range asked[i].Messages {
					assert.NotContains(t, msg.GetContent(), "/var", "nor what another member's call was given")
				}
			}
		}
	}
}

// watched keeps the ID of the last team.
type watched struct {
	team.Board
	mu  sync.Mutex
	ids []string
}

func (w *watched) Create(ctx context.Context, id string, cfg *team.Config) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ids = append(w.ids, id)
	return w.Board.Create(ctx, id, cfg)
}

// One at a time, the members run in an order that hangs on nothing but their replies.
func TestTeam_OneAtATimeRunsTheSameEveryTime(t *testing.T) {
	var first []string
	for i := range 20 {
		tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), investigate, nil)
		_, err := tt.run(t)
		require.NoError(t, err)
		if i == 0 {
			first = tt.model.order
		}
		assert.Equal(t, first, tt.model.order)
	}
	assert.Equal(t, []string{
		"solve/lead-1", "solve/lead-1", "solve/worker-1", "solve/worker-1", "solve/worker-1", "solve/worker-1", "solve/lead-1",
	}, first)
}

// Two turns of one conversation, on a board that serves both, have a team each.
func TestTeam_EachExecutionHasItsOwn(t *testing.T) {
	board := &watched{Board: team.NewBoard(team.NewMemoryJournal())}
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), investigate, func(d *CompositionExecutorDeps) { d.TeamBoard = board })
	for range 2 {
		out, err := tt.run(t)
		require.NoError(t, err)
		assert.JSONEq(t, `{"answer":"disk"}`, out)
	}
	require.Len(t, board.ids, 2)
	assert.NotEqual(t, board.ids[0], board.ids[1])
}

func TestTeam_InAForeach(t *testing.T) {
	script := ""
	for _, item := range []string{"one", "two"} {
		script += `
      "solve[` + item + `]/lead-1":
        - tool_calls: [{name: team__post, arguments: {type: question, body: Anyone}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: ` + item + `}}}]
      "solve[` + item + `]/worker-1": {type: text, content: Idle.}`
	}
	tt := newTeamTest(t, `{"id": "solve", "kind": "foreach", "items": "${input.items}", "as": "it", "key": "${it}",
		"step": {"kind": "team", "goal": "Find ${it}.", "roles": ["lead", "worker"], "start": ["lead", "worker"],
		"output_schema": "s.json"}, "reduce": {"strategy": "append", "into": "o"}}`, script+"\n", func(d *CompositionExecutorDeps) { d.Limits.TeamConcurrency = 2 })
	out, err := tt.run(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"o":[{"answer":"one"},{"answer":"two"}]}`, out)
	assert.Contains(t, tt.model.last(t, "solve[two]/lead-1", 1), `"lead-1/post-1"`, "the first post of its own board")
}

func TestTeam_Gate(t *testing.T) {
	const gate = `, "gate": {"tool": "check", "args": {"a": "${candidate.answer}"},
		"pass": {"path": "${gate.output.left}", "op": "equals", "value": 0}}`
	const script = `
      solve/lead-1:
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: network}}}]
      solve/worker-1: {type: text, content: Idle.}
`
	for name, c := range map[string]struct {
		results []string
		args    []string
		output  string
		failed  string
	}{
		"fails, then passes": {[]string{`{"left":1}`, `{"left":0}`}, []string{`{"a":"disk"}`, `{"a":"network"}`}, `{"answer":"network"}`, ""},
		"breaks":             {[]string{"fails"}, []string{`{"a":"disk"}`}, "", "the checker broke"},
	} {
		t.Run(name, func(t *testing.T) {
			tt := newTeamTest(t, fmt.Sprintf(teamStep, gate), script, nil)
			tt.search.results = c.results
			out, err := tt.run(t)
			assert.Equal(t, c.args, tt.search.args)
			if c.failed != "" {
				require.ErrorContains(t, err, c.failed)
				assert.ErrorIs(t, err, errToolFailed)
				return
			}
			require.NoError(t, err)
			assert.JSONEq(t, c.output, out)
			assert.JSONEq(t, `{"gate":"check","passed":false,"output":{"left":1}}`, tt.model.last(t, "solve/lead-1", 1))
		})
	}
}

// An output of another shape is refused, and the member goes on.
func TestTeam_ProposalOfAnotherShape(t *testing.T) {
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: team__finish, arguments: {output: {answer: 3}}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1: {type: text, content: Idle.}
`, nil)
	out, err := tt.run(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
	assert.Contains(t, tt.model.last(t, "solve/lead-1", 1), "answer")
}

func TestTeam_Stalls(t *testing.T) {
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1: {type: text, content: I wait.}
      solve/worker-1: {type: text, content: So do I.}
`, nil)
	_, err := tt.run(t)
	require.ErrorIs(t, err, ErrTeamStalled)
}

func TestTeam_LostMembers(t *testing.T) {
	const script = `
      solve/lead-1:
        - tool_calls: [{name: team__assign, arguments: {member: worker-1, body: Look.}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: none}}}]
`
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), script, nil)
	tt.model.fails = "solve/worker-1"
	out, err := tt.run(t)
	require.NoError(t, err, "the team goes on without a worker")
	assert.JSONEq(t, `{"answer":"none"}`, out)
	assert.Contains(t, tt.model.last(t, "solve/lead-1", 2), "open_task", "its task is open again")

	tt = newTeamTest(t, fmt.Sprintf(teamStep, ""), script, nil)
	tt.model.fails = "solve/lead-1"
	_, err = tt.run(t)
	require.ErrorContains(t, err, "the model is down")
}

func TestTeam_Limits(t *testing.T) {
	const adds = `
      solve/lead-1:
        - tool_calls: [{name: team__add, arguments: {role: worker, count: 5}}]
        - tool_calls: [{name: team__add, arguments: {role: worker}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: none}}}]
      solve/worker-1: {type: text, content: Idle.}
`
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), adds, func(d *CompositionExecutorDeps) { d.Limits.TeamMembers = 3 })
	_, err := tt.run(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"members":["worker-2"]}`, tt.model.last(t, "solve/lead-1", 1))
	assert.Contains(t, tt.model.last(t, "solve/lead-1", 2), "3 members")

	tt = newTeamTest(t, fmt.Sprintf(teamStep, ""), adds, func(d *CompositionExecutorDeps) { d.Limits.AgentStepMaxRounds = 1 })
	_, err = tt.run(t)
	require.ErrorIs(t, err, limits.ErrBudgetExhausted, "the lead's own limit ends it")
}

// A reply goes to the host before the member pauses, with the messages it answers.
func TestTeam_AnswersAPerson(t *testing.T) {
	board := &watched{Board: team.NewBoard(team.NewMemoryJournal())}
	var replies []TeamReply
	sent := false
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - {type: text, content: Waiting.}
        - {type: text, content: I will.}
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - {type: text, content: ""}
`, func(d *CompositionExecutorDeps) {
		d.TeamBoard = board
		d.TeamReply = func(ctx context.Context, r *TeamReply) error {
			replies = append(replies, *r)
			if r.Member != "lead-1" {
				return nil
			}
			id := fmt.Sprintf("m%d", len(replies))
			if sent = len(replies) < 3; sent {
				_, err := board.Apply(ctx, r.Team, &team.Command{
					ID: id, Kind: team.DoMessage, Member: r.Member, Message: json.RawMessage(`"Check the disk too."`),
				})
				return err
			}
			return nil
		}
	})
	out, err := tt.run(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
	replies = slices.DeleteFunc(replies, func(r TeamReply) bool { return r.Member != "lead-1" })
	require.Len(t, replies, 2)
	assert.Equal(t, "Waiting.", replies[0].Text)
	assert.Empty(t, replies[0].Messages)
	assert.Equal(t, "I will.", replies[1].Text)
	assert.Equal(t, []string{"m1"}, replies[1].Messages)
	msgs := tt.model.asked["solve/lead-1"][1].Messages
	person := msgs[len(msgs)-1]
	assert.Equal(t, "Check the disk too.", person.GetContent())
	assert.False(t, person.FromRuntime(), "input guardrails read it")
}

// blocking is a tool that runs until its call is canceled.
type blocking struct{ started chan struct{} }

func (*blocking) Name() string { return "checker" }
func (b *blocking) Execute(ctx context.Context, _ *tools.ToolDescriptor, _ json.RawMessage) (json.RawMessage, error) {
	close(b.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

// When the team has ended, the members that still run are stopped, and the step does not
// return before they are.
func TestTeam_StopsTheOthersAtTheEnd(t *testing.T) {
	block := &blocking{started: make(chan struct{})}
	var tt *teamTest
	tt = newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - tool_calls: [{name: search, arguments: {}}]
`, func(d *CompositionExecutorDeps) {
		d.Limits.TeamConcurrency = 2
		d.ToolRegistry.RegisterExecutor(block)
		d.ResolveProvider = func(step *composition.Step) (providers.Provider, error) {
			if step.PromptTask == "lead" {
				<-block.started
			}
			return tt.model, nil
		}
	})
	out, err := tt.run(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
	assert.Len(t, tt.model.asked["solve/worker-1"], 1)
	assert.ElementsMatch(t, []types.NestedToolCall{
		{Name: "search", Args: json.RawMessage(`{}`), Ran: true, Error: "the call was cut off, and may have run",
			ErrorType: types.ToolErrorUnknown, MadeBy: &types.CallMaker{Step: "solve", Member: "worker-1", Role: "worker"}},
		{Name: "team__finish", Args: json.RawMessage(`{"output":{"answer":"disk"}}`), Ran: true,
			Result: `{"status":"finished"}`, MadeBy: &types.CallMaker{Step: "solve", Member: "lead-1", Role: "lead"}},
	}, tt.calls)
}

func TestTeam_Canceled(t *testing.T) {
	block := &blocking{started: make(chan struct{})}
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: search, arguments: {}}]
`, func(d *CompositionExecutorDeps) { d.ToolRegistry.RegisterExecutor(block) })
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-block.started
		cancel()
	}()
	in, out := make(chan StreamElement, 1), make(chan StreamElement, 16)
	in <- goMessage()
	close(in)
	require.ErrorIs(t, tt.stage.Process(ctx, in, out), context.Canceled)
}

// brokenBoard fails once the team is under way.
type brokenBoard struct{ team.Board }

var errBoardDown = errors.New("the board is down")

func (b *brokenBoard) Apply(ctx context.Context, id string, cmd *team.Command) (*team.Result, error) {
	if cmd.Kind == team.DoPause {
		return nil, errBoardDown
	}
	return b.Board.Apply(ctx, id, cmd)
}

func TestTeam_BoardThatFails(t *testing.T) {
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1: {type: text, content: I wait.}
      solve/worker-1: {type: text, content: So do I.}
`, func(d *CompositionExecutorDeps) { d.TeamBoard = &brokenBoard{team.NewBoard(team.NewMemoryJournal())} })
	_, err := tt.run(t)
	require.ErrorIs(t, err, errBoardDown)
}

// The blocklist of a prompt or a host takes a member's tools, but not its team's.
func TestTeam_BlockedTools(t *testing.T) {
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), investigate, nil)
	cfg, err := tt.deps.PromptRegistry.LoadConfig("worker")
	require.NoError(t, err)
	cfg.Spec.ToolPolicy = &prompt.ToolPolicyPack{Blocklist: []string{"search", "team__post"}}
	_, _ = tt.run(t)
	assert.NotContains(t, tt.model.tools["solve/worker-1"], "search")
	assert.Contains(t, tt.model.tools["solve/worker-1"], "team__post")
}
