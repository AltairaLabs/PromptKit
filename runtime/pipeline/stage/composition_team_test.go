package stage

import (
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

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/guardrails"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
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
	noIDs bool   // its calls have none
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
	for i := range calls {
		if m.noIDs {
			calls[i].ID = ""
		}
	}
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

// teamTestTime is far more than any of these tests takes.
const teamTestTime = 15 * time.Second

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
	// A team that hangs would hold up every test after it, until the whole run's time is out.
	hung := time.AfterFunc(teamTestTime, func() { panic(t.Name() + ": the team hangs") })
	t.Cleanup(func() { hung.Stop() })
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
        - tool_calls: [{name: team__post, arguments: {type: task, body: Check the disk., cites: []}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - tool_calls: [{name: team__claim, arguments: {task_id: lead-1/post-1}}]
        - tool_calls: [{name: search, arguments: {path: /var}}]
        - tool_calls:
            - {name: team__post, arguments: {type: fact, body: The disk is full., cites: [{kind: call, id: worker-1/call-1}]}}
            - {name: team__post, arguments: {type: finding, body: It is done., cites: [{kind: post, id: lead-1/post-1}]}}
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
		"worker-1 team__post", "worker-1 team__post", "lead-1 team__finish"}, made)
	records := evals.ExtractToolCalls([]types.Message{*tt.reply})
	require.Len(t, records, 7)
	assert.Equal(t, &types.CallMaker{Step: "solve", Member: "worker-1", Role: "worker", Call: "worker-1/call-1"}, records[3].MadeBy)
	assert.Equal(t, `{"lines":3}`, tt.calls[3].Result, "as the tool gave it")
	assert.Len(t, tt.model.order, 7)
	assert.InDelta(t, 7*one.TotalCost, tt.reply.CostInfo.TotalCost, 1e-9, "what every member spent")

	lead, worker := "solve/lead-1", "solve/worker-1"
	first := tt.model.asked[lead][0]
	assert.Equal(t, "You lead.\n\n"+DefaultTeamPrompt(true), first.System)
	assert.Equal(t, "You look for faults.\n\n"+DefaultTeamPrompt(false), tt.model.asked[worker][0].System)
	require.Len(t, first.Messages, 2)
	assert.Equal(t, "Find the fault.", first.Messages[1].GetContent(), "last, for input guardrails to read")
	assert.JSONEq(t, `{"you":{"id":"lead-1","role":"lead","members":[{"id":"lead-1","role":"lead"},{"id":"worker-1","role":"worker"}],
		"roles_you_can_add":[{"name":"lead","description":"The lead."},{"name":"worker","description":"The worker."}]}}`,
		first.Messages[0].GetContent())
	assert.NotNil(t, first.Messages[0].Meta[types.MetaTeamDelivery])
	assert.JSONEq(t, `{"you":{"id":"worker-1","role":"worker","members":[{"id":"lead-1","role":"lead"},{"id":"worker-1","role":"worker"}]}}`,
		tt.model.asked[worker][0].Messages[0].GetContent())
	assert.Contains(t, tt.model.last(t, worker, 2), `{"call_id":"worker-1/call-1"}`, "what it can cite")

	assert.Contains(t, tt.model.tools[lead], "team__finish")
	assert.NotContains(t, tt.model.tools[worker], "team__finish")
	assert.Contains(t, tt.model.tools[worker], "search")

	woken := tt.model.asked[lead][2].Messages
	assert.Equal(t, "Find the fault.", woken[1].GetContent(), "it goes on with its own conversation")
	assert.JSONEq(t, `{"events":[{"kind":"cited","post":"worker-1/post-2"},{"kind":"stopped","post":"lead-1/post-1","holder":"worker-1"}],
		"posts":[{"id":"lead-1/post-1","position":1,"author":"lead-1","type":"task","body":"Check the disk.","status":"claimed",
		"holder":"worker-1"},{"id":"worker-1/post-2","position":3,"author":"worker-1","type":"finding","body":"It is done.",
		"cites":[{"kind":"post","id":"lead-1/post-1"}]}]}`, tt.model.last(t, lead, 2))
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

// A member that asks to wait in the round in which another of its calls failed goes on, and is
// told of the failure. It would wait for what never happened.
func TestTeam_WaitAfterACallThatFailed(t *testing.T) {
	for name, c := range map[string]struct{ call, told string }{
		"a post is refused": {
			`{name: team__post, arguments: {type: fact, body: Full., cites: [{kind: call, id: worker-1/call-9}]}}`,
			"cannot be cited",
		},
		"a tool of the pack fails": {`{name: search, arguments: {path: /var}}`, "the checker broke"},
	} {
		for order, round := range map[string]string{
			"before": c.call + ", {name: team__wait, arguments: {}}",
			"after":  "{name: team__wait, arguments: {}}, " + c.call,
		} {
			t.Run(name+" "+order, func(t *testing.T) {
				tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: team__assign, arguments: {member: worker-1, task: Look.}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - tool_calls: [`+round+`]
        - tool_calls:
            - {name: team__post, arguments: {type: finding, body: Done., cites: [{kind: post, id: lead-1/post-1}]}}
            - {name: team__wait, arguments: {}}
`, nil)
				tt.search.results = []string{"fails"}
				out, err := tt.run(t)
				require.NoError(t, err)
				assert.JSONEq(t, `{"answer":"disk"}`, out)
				assert.Equal(t, []string{"solve/lead-1", "solve/lead-1", "solve/worker-1", "solve/worker-1", "solve/lead-1"},
					tt.model.order, "the worker goes on at once, and then waits")
				var told []string
				for _, msg := range tt.model.asked["solve/worker-1"][1].Messages {
					if msg.ToolResult != nil {
						told = append(told, msg.ToolResult.Error)
					}
				}
				assert.Contains(t, strings.Join(told, "\n"), c.told)
			})
		}
	}
}

// Without a round left to be told in, it waits as it asked to, and is told when it is woken.
func TestTeam_WaitAfterACallThatFailedInTheLastRound(t *testing.T) {
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: team__assign, arguments: {member: worker-1, task: Look.}}]
        - tool_calls: [{name: search, arguments: {path: /var}}, {name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - tool_calls: [{name: team__post, arguments: {type: finding, body: Done., cites: [{kind: post, id: lead-1/post-1}]}}]
        - {type: text, content: Done.}
`, func(d *CompositionExecutorDeps) { d.Limits.AgentStepMaxRounds = 2 })
	tt.search.results = []string{"fails"}
	out, err := tt.run(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
	assert.Equal(t, []string{"solve/lead-1", "solve/lead-1", "solve/worker-1", "solve/worker-1", "solve/lead-1"}, tt.model.order)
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
        - tool_calls: [{name: team__post, arguments: {type: question, body: Anyone, cites: []}}]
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
        - tool_calls: [{name: team__assign, arguments: {member: worker-1, task: Look.}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: none}}}]
`
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), script, nil)
	tt.model.fails = "solve/worker-1"
	out, err := tt.run(t)
	require.NoError(t, err, "the team goes on without a worker")
	assert.JSONEq(t, `{"answer":"none"}`, out)
	assert.Contains(t, tt.model.last(t, "solve/lead-1", 2), `"status":"open"`, "its task is open again")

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
	require.Len(t, replies, 3)
	assert.Equal(t, "Waiting.", replies[0].Text)
	assert.Empty(t, replies[0].Messages)
	assert.Equal(t, "I will.", replies[1].Text)
	assert.Equal(t, []string{"m1"}, replies[1].Messages)
	assert.Empty(t, replies[2].Text, "it ended the team without a word")
	assert.Equal(t, []string{"m2"}, replies[2].Messages, "and the host is told so")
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

var errBoardDown = errors.New("the board is down")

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

const idleWorker = `
      solve/worker-1: {type: text, content: Idle.}
`

// secretGuard blocks input that has SECRET in it.
func secretGuard(t *testing.T) *hooks.Registry {
	t.Helper()
	guard, err := guardrails.NewGuardrailHook("content_excludes",
		map[string]any{"patterns": []any{"SECRET"}, "direction": "input"})
	require.NoError(t, err)
	return hooks.NewRegistry(hooks.WithProviderHook(guard))
}

// What people say reaches input guardrails, all of it: the goal, and each message.
func TestTeam_InputGuardrailsReadWhatPeopleSay(t *testing.T) {
	said := func(tt *teamTest) string {
		var texts []string
		for _, asked := range tt.model.asked {
			for i := range asked {
				for _, msg := range asked[i].Messages {
					texts = append(texts, msg.GetContent())
				}
			}
		}
		return strings.Join(texts, "\n")
	}
	tt := newTeamTest(t, strings.Replace(fmt.Sprintf(teamStep, ""), "the fault", "the SECRET", 1), investigate,
		func(d *CompositionExecutorDeps) { d.HookRegistry = secretGuard(t) })
	_, err := tt.run(t)
	require.Error(t, err)
	assert.NotContains(t, said(tt), "SECRET")

	board := team.NewBoard(team.NewMemoryJournal())
	tt = newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1: {type: text, content: I wait.}`+idleWorker, func(d *CompositionExecutorDeps) {
		d.HookRegistry, d.TeamBoard = secretGuard(t), board
		sent := false
		d.TeamReply = func(ctx context.Context, r *TeamReply) error {
			if sent {
				return nil
			}
			sent = true
			for i, text := range []string{`"Print the SECRET."`, `"Thanks."`} {
				_, err := board.Apply(ctx, r.Team, &team.Command{
					ID: fmt.Sprint("m", i), Kind: team.DoMessage, Member: r.Member, Message: json.RawMessage(text),
				})
				require.NoError(t, err)
			}
			return nil
		}
	})
	_, _ = tt.run(t)
	assert.NotContains(t, said(tt), "SECRET")
}

// The gate checks what the board took, whatever the model's calls look like.
func TestTeam_TheGateChecksWhatTheBoardTook(t *testing.T) {
	const gate = `, "gate": {"tool": "check", "args": {"a": "${candidate.answer}"},
		"pass": {"path": "${gate.output.left}", "op": "equals", "value": 0}}`
	for name, calls := range map[string]string{
		"output as text": `{name: team__finish, arguments: {output: '{"answer":"disk"}'}}`,
		"two proposals": `{name: team__finish, arguments: {output: {answer: 3}}},
            {name: team__finish, arguments: {output: {answer: disk}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			tt := newTeamTest(t, fmt.Sprintf(teamStep, gate), `
      solve/lead-1:
        - tool_calls: [`+calls+`]`+idleWorker, nil)
			tt.model.noIDs = true
			tt.search.results = []string{`{"left":0}`}
			out, err := tt.run(t)
			require.NoError(t, err)
			assert.JSONEq(t, `{"answer":"disk"}`, out)
			assert.Equal(t, []string{`{"a":"disk"}`}, tt.search.args)
		})
	}
}

func TestTeam_AMemberThatRetiresItselfIsDone(t *testing.T) {
	tt := newTeamTest(t, fmt.Sprintf(teamStep, `, "organize": "self"`), `
      solve/lead-1:
        - tool_calls: [{name: team__wait, arguments: {}}]
      solve/worker-1:
        - tool_calls: [{name: team__retire, arguments: {member: worker-1}}]
        - tool_calls: [{name: search, arguments: {}}]
`, nil)
	_, err := tt.run(t)
	require.ErrorIs(t, err, ErrTeamStalled)
	assert.Len(t, tt.model.asked["solve/worker-1"], 1)
	assert.Empty(t, tt.search.args)
}

func TestTeam_CanceledWithACause(t *testing.T) {
	left := errors.New("the user left")
	block := &blocking{started: make(chan struct{})}
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: search, arguments: {}}]
`, func(d *CompositionExecutorDeps) { d.ToolRegistry.RegisterExecutor(block) })
	ctx, cancel := context.WithCancelCause(t.Context())
	go func() {
		<-block.started
		cancel(left)
	}()
	in, out := make(chan StreamElement, 1), make(chan StreamElement, 16)
	in <- goMessage()
	close(in)
	err := tt.stage.Process(ctx, in, out)
	require.ErrorIs(t, err, context.Canceled)
	assert.ErrorIs(t, err, left)
	assert.NotErrorIs(t, err, errTeamWaits)
}

// failingBoard fails the commands of a kind, or reads.
type failingBoard struct {
	team.Board
	kind  team.Kind
	reads bool
}

func (b *failingBoard) Apply(ctx context.Context, id string, cmd *team.Command) (*team.Result, error) {
	if cmd.Kind == b.kind {
		return nil, errBoardDown
	}
	return b.Board.Apply(ctx, id, cmd)
}

func (b *failingBoard) Read(ctx context.Context, id string, by team.Reader, q *team.Query) ([]team.Post, error) {
	if b.reads {
		return nil, errBoardDown
	}
	return b.Board.Read(ctx, id, by, q)
}

// A board that is down is what the step fails with, and no member is lost for it.
func TestTeam_BoardThatIsDown(t *testing.T) {
	const lead = `
      solve/lead-1:
        - tool_calls: [{name: team__assign, arguments: {member: worker-1, task: Look.}}]
        - tool_calls: [{name: team__wait, arguments: {}}]`
	for name, board := range map[string]*failingBoard{
		"pausing": {kind: team.DoPause}, "reading": {reads: true}, "losing a member": {kind: team.DoGone},
	} {
		t.Run(name, func(t *testing.T) {
			board.Board = team.NewBoard(team.NewMemoryJournal())
			tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), lead+idleWorker,
				func(d *CompositionExecutorDeps) { d.TeamBoard = board })
			if board.kind == team.DoGone {
				tt.model.fails = "solve/worker-1"
			}
			_, err := tt.run(t)
			require.ErrorIs(t, err, errBoardDown)
			assert.NotContains(t, err.Error(), "was lost")
			assert.NotErrorIs(t, err, errTeamWaits)
		})
	}
}

func TestTeam_ABudgetThatIsSpentEndsIt(t *testing.T) {
	for name, kind := range map[string]team.Kind{"told to the board": "", "though the board is down": team.DoEnd} {
		t.Run(name, func(t *testing.T) {
			tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), idleWorker, func(d *CompositionExecutorDeps) {
				d.TeamBoard = &failingBoard{Board: team.NewBoard(team.NewMemoryJournal()), kind: kind}
				d.ResolveProvider = func(*composition.Step) (providers.Provider, error) {
					return nil, fmt.Errorf("max_cost_usd: %w", limits.ErrBudgetExhausted)
				}
			})
			_, err := tt.run(t)
			require.ErrorIs(t, err, limits.ErrBudgetExhausted)
			assert.Empty(t, tt.model.order)
		})
	}
}

func TestTeam_AReplyThatCannotBeHandedOver(t *testing.T) {
	down := errors.New("the chat is down")
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1: {type: text, content: Hello.}`+idleWorker, func(d *CompositionExecutorDeps) {
		d.TeamReply = func(context.Context, *TeamReply) error { return down }
	})
	_, err := tt.run(t)
	require.ErrorIs(t, err, down)
	assert.NotContains(t, err.Error(), "was lost")
	assert.Len(t, tt.model.order, 1, "nobody goes on")
}

// A wake that came for a start that has been is not one for the member again.
func TestTeam_AStaleWakeStartsNobody(t *testing.T) {
	r := &teamRun{limit: 1, running: map[string]context.CancelFunc{}, changed: make(chan struct{}, 1)}
	r.members = map[string]*teamMember{"worker-1": {team: r, id: "worker-1", number: 2}}
	r.enqueue([]team.Due{{Member: "worker-1", Number: 1}, {Member: "worker-2"}, {Member: "worker-1", Number: 1}})
	require.Len(t, r.queue, 2)
	next := r.next()
	require.NotNil(t, next)
	assert.Equal(t, "worker-2", next.Member)
	assert.Nil(t, r.next())
	r.enqueue([]team.Due{{Member: "worker-1", Number: 2}})
	assert.Equal(t, &team.Due{Member: "worker-1", Number: 2}, r.next())
}

// The calls a member may make in a turn are counted from when it was last woken.
func TestTeam_CallsAreCountedByTurn(t *testing.T) {
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), investigate, func(d *CompositionExecutorDeps) {
		d.ToolPolicy = &pipeline.ToolPolicy{MaxToolCallsPerTurn: 4}
	})
	out, err := tt.run(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)

	tt = newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [{name: team__assign, arguments: {member: worker-1, task: Look.}}]
        - tool_calls: [{name: team__wait, arguments: {}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]
      solve/worker-1:
        - tool_calls: [{name: team__post, arguments: {type: finding, body: It is done., cites: [{kind: post, id: lead-1/post-1}]}}]
        - {type: text, content: Done.}
`, func(d *CompositionExecutorDeps) { d.ToolPolicy = &pipeline.ToolPolicy{MaxToolCallsPerTurn: 2} })
	out, err = tt.run(t)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, out)
}

// messaging has a person's messages reach the lead when it first waits, and keeps its replies.
func messaging(t *testing.T, d *CompositionExecutorDeps, messages ...string) *[]TeamReply {
	t.Helper()
	board, replies, sent := team.NewBoard(team.NewMemoryJournal()), &[]TeamReply{}, false
	d.TeamBoard = board
	d.TeamReply = func(ctx context.Context, r *TeamReply) error {
		if r.Member != "lead-1" {
			return nil
		}
		*replies = append(*replies, *r)
		if sent {
			return nil
		}
		sent = true
		for i, message := range messages {
			_, err := board.Apply(ctx, r.Team, &team.Command{
				ID: fmt.Sprint("m", i+1), Kind: team.DoMessage, Member: r.Member, Message: json.RawMessage(message),
			})
			require.NoError(t, err)
		}
		return nil
	}
	return replies
}

// A member that ends the team in the turn it was asked something has its reply handed over.
func TestTeam_AnswersAsItEndsTheTeam(t *testing.T) {
	const gate = `, "gate": {"tool": "check", "args": {"a": "${candidate.answer}"},
		"pass": {"path": "${gate.output.left}", "op": "equals", "value": 0}}`
	for name, with := range map[string]string{"no gate": "", "a gate that passes": gate} {
		t.Run(name, func(t *testing.T) {
			var replies *[]TeamReply
			tt := newTeamTest(t, fmt.Sprintf(teamStep, with), `
      solve/lead-1:
        - {type: text, content: I wait.}
        - content: Nearly done.
          tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]`+idleWorker,
				func(d *CompositionExecutorDeps) { replies = messaging(t, d, `"How is it going?"`) })
			tt.search.results = []string{`{"left":0}`}
			_, err := tt.run(t)
			require.NoError(t, err)
			require.Len(t, *replies, 2)
			assert.Equal(t, "Nearly done.", (*replies)[1].Text)
			assert.Equal(t, []string{"m1"}, (*replies)[1].Messages)
		})
	}
}

func TestTeam_ALastReplyThatCannotBeHandedOver(t *testing.T) {
	down := errors.New("the chat is down")
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - content: Done.
          tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]`+idleWorker,
		func(d *CompositionExecutorDeps) {
			d.TeamReply = func(context.Context, *TeamReply) error { return down }
		})
	_, err := tt.run(t)
	require.ErrorIs(t, err, down)
}

const twoTurns = `
      solve/lead-1:
        - {type: text, content: I wait.}
        - {type: text, content: Seen.}
        - {type: text, content: Once too often.}` + idleWorker

// A host that keeps a person's words itself sends where they are, and is asked for them.
func TestTeam_MessagesThatTheHostKeeps(t *testing.T) {
	var asked []TeamMessage
	var replies *[]TeamReply
	url := "https://example.com/disk.png"
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), twoTurns, func(d *CompositionExecutorDeps) {
		replies = messaging(t, d, `{"at":7}`, `{"at":8}`, `{"at":9}`)
		d.TeamMessage = func(_ context.Context, m *TeamMessage) ([]types.ContentPart, error) {
			asked = append(asked, *m)
			switch string(m.Message) {
			case `{"at":7}`:
				return []types.ContentPart{types.NewTextPart("Look at this."), {
					Type: types.ContentTypeImage, Media: &types.MediaContent{URL: &url, MIMEType: "image/png"},
				}}, nil
			case `{"at":8}`:
				return nil, nil // erased
			}
			return []types.ContentPart{types.NewTextPart("And hurry.")}, nil
		}
	})
	_, err := tt.run(t)
	require.ErrorIs(t, err, ErrTeamStalled)
	require.Len(t, asked, 3)
	assert.Equal(t, TeamMessage{Team: (*replies)[0].Team, Member: "lead-1", ID: "m1", Message: json.RawMessage(`{"at":7}`)}, asked[0])
	msgs := tt.model.asked["solve/lead-1"][1].Messages
	said := msgs[len(msgs)-1]
	assert.Equal(t, "Look at this.\n\nAnd hurry.", said.GetContent())
	require.Len(t, said.Parts, 4, "with what parts the two messages")
	assert.Equal(t, &url, said.Parts[1].Media.URL)
	assert.Equal(t, []string{"m1", "m3"}, (*replies)[1].Messages, "nobody waits for an answer to the erased one")
}

// A member that is woken for a message that is gone by then has nothing to do.
func TestTeam_AMessageThatIsGone(t *testing.T) {
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), twoTurns, func(d *CompositionExecutorDeps) {
		messaging(t, d, `{"at":7}`)
		d.TeamMessage = func(context.Context, *TeamMessage) ([]types.ContentPart, error) { return nil, nil }
	})
	_, err := tt.run(t)
	require.ErrorIs(t, err, ErrTeamStalled)
	assert.Len(t, tt.model.asked["solve/lead-1"], 1)
}

func TestTeam_AMessageThatCannotBeLookedUp(t *testing.T) {
	down := errors.New("the store is down")
	tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), twoTurns, func(d *CompositionExecutorDeps) {
		messaging(t, d, `{"at":7}`)
		d.TeamMessage = func(context.Context, *TeamMessage) ([]types.ContentPart, error) { return nil, down }
	})
	_, err := tt.run(t)
	require.ErrorIs(t, err, down)
	assert.NotContains(t, err.Error(), "was lost")
}

// A host has its own words for how its teams work, or none.
func TestTeam_AHostsPrompt(t *testing.T) {
	for _, text := range []string{"Be brief.", ""} {
		tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), investigate, func(d *CompositionExecutorDeps) {
			d.TeamPrompt = func(m *capability.TeamMember) string {
				if m.Organizes {
					return text
				}
				return ""
			}
		})
		_, err := tt.run(t)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace("You lead.\n\n"+text), tt.model.asked["solve/lead-1"][0].System)
		assert.Equal(t, "You look for faults.", tt.model.asked["solve/worker-1"][0].System)
	}
}

// The calls to the team's tools in one reply are done in the order they were made, so that
// what they make has the same IDs every time.
func TestTeam_CallsOfOneReplyAreInOrder(t *testing.T) {
	const n = 8
	posts := make([]string, n)
	for i := range posts {
		posts[i] = fmt.Sprintf(`{name: team__post, arguments: {type: question, body: "%d", cites: []}}`, i+1)
	}
	for range 30 {
		tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), `
      solve/lead-1:
        - tool_calls: [`+strings.Join(posts, ", ")+`, {name: search, arguments: {}}]
        - tool_calls: [{name: team__finish, arguments: {output: {answer: disk}}}]`+idleWorker, nil)
		_, err := tt.run(t)
		require.NoError(t, err)
		for i := range n {
			assert.Equal(t, fmt.Sprintf(`{"post_id":"lead-1/post-%d"}`, i+1), tt.calls[i].Result)
		}
	}
}
