package teamtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/capability/capabilitytest"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
)

const (
	teamID   = "run/solve#1"
	leadID   = "lead-1"
	workerID = "worker-1"
)

var forAll = []string{PostTool, ReadTool, SearchTool, ReviseTool, ClaimTool, WaitTool}

// fixture is a team on a board, whose members call its tools as a step's tool loop does:
// from the step's toolset, through a registry that checks the arguments.
type fixture struct {
	t         *testing.T
	board     team.Board
	overrides []toolset.Override
	number    map[string]int
	output    json.RawMessage
	calls     int
}

func newFixture(t *testing.T, change func(*team.Config)) *fixture {
	t.Helper()
	cfg := &team.Config{
		Goal: json.RawMessage(`"Find the fault."`), Roles: []team.Role{{Name: "lead"}, {Name: "worker"}},
		Start: []string{"lead", "worker"},
	}
	if change != nil {
		change(cfg)
	}
	f := &fixture{t: t, board: team.NewBoard(team.NewMemoryJournal()), number: map[string]int{}}
	require.NoError(t, f.board.Create(t.Context(), teamID, cfg))
	f.startDue()
	return f
}

func (f *fixture) startDue() {
	f.t.Helper()
	due, err := f.board.Due(f.t.Context(), teamID)
	require.NoError(f.t, err)
	for _, d := range due {
		f.number[d.Member] = f.apply(&team.Command{Kind: team.DoStart, Member: d.Member, Number: d.Number}).Number
	}
}

func (f *fixture) apply(cmd *team.Command) *team.Result {
	f.t.Helper()
	f.calls++
	cmd.ID = fmt.Sprintf("test-%d", f.calls)
	res, err := f.board.Apply(f.t.Context(), teamID, cmd)
	require.NoError(f.t, err)
	require.Empty(f.t, res.Refused)
	return res
}

func (f *fixture) toolset(member string) *toolset.SessionToolset {
	f.t.Helper()
	cat, err := toolset.NewCatalog(toolset.Sources{
		Capabilities: []capability.Capability{NewCapability(CapabilityConfig{Board: f.board})}, Overrides: f.overrides,
	})
	require.NoError(f.t, err)
	return toolset.NewStepToolset(cat, toolset.StepInputs{Member: &capability.TeamMember{
		ID: member, Organizes: member == leadID, OutputSchema: f.output,
	}})
}

// call is a member's call of a tool: its result, or its error.
func (f *fixture) call(member, tool, args string) (map[string]any, error) {
	f.t.Helper()
	f.calls++
	return f.callAs(fmt.Sprintf("call-%d", f.calls), member, tool, args)
}

func (f *fixture) callAs(key, member, tool, args string) (map[string]any, error) {
	f.t.Helper()
	entry, ok := f.toolset(member).Lookup(tool)
	require.True(f.t, ok, "%s is not offered %s", member, tool)
	res, err := tools.NewRegistry().ExecuteCallWith(f.t.Context(), entry.Descriptor, entry.Executor, tools.ToolCall{
		Name: tool, Args: json.RawMessage(args), Origin: tools.CallOrigin{
			CallKey: key, Member: tools.MemberOrigin{Team: teamID, ID: member, Number: f.number[member]},
		},
	}, nil)
	if err != nil {
		return nil, err
	}
	if res.Error != "" {
		return nil, errors.New(res.Error)
	}
	var got map[string]any
	require.NoError(f.t, json.Unmarshal(res.Content, &got))
	return got, nil
}

func (f *fixture) ok(member, tool, args string) map[string]any {
	f.t.Helper()
	got, err := f.call(member, tool, args)
	require.NoError(f.t, err)
	return got
}

func (f *fixture) refused(why, member, tool, args string) {
	f.t.Helper()
	_, err := f.call(member, tool, args)
	require.Error(f.t, err)
	assert.Contains(f.t, err.Error(), why)
}

func (f *fixture) posts() []team.Post {
	f.t.Helper()
	posts, err := f.board.Read(f.t.Context(), teamID, team.Reader{Host: true}, &team.Query{})
	require.NoError(f.t, err)
	return posts
}

func (f *fixture) post(id string) team.Post {
	f.t.Helper()
	posts, err := f.board.Read(f.t.Context(), teamID, team.Reader{Host: true}, &team.Query{IDs: []string{id}})
	require.NoError(f.t, err)
	require.Len(f.t, posts, 1)
	return posts[0]
}

func TestWhoIsOfferedWhat(t *testing.T) {
	c := NewCapability(CapabilityConfig{})
	offered := func(m *capability.TeamMember) []string {
		return capability.Names(c.OfferInStep(capability.StepView{Member: m, StepTools: []string{PostTool}}))
	}
	assert.Equal(t, forAll, offered(&capability.TeamMember{ID: workerID}))
	assert.Equal(t, []string{PostTool, ReadTool, SearchTool, ReviseTool, ClaimTool, CloseTool, WaitTool, AssignTool, AddTool, RetireTool,
		FinishTool}, offered(&capability.TeamMember{ID: leadID, Organizes: true}))
	assert.Empty(t, offered(nil), "a step that is no member's, though it lists one")
	assert.Empty(t, c.Offer(capability.SessionView{PromptTools: []string{PostTool}}))
	capabilitytest.Contract(t, c, []capability.SessionView{{}}, []capability.StepView{
		{}, {Member: &capability.TeamMember{}},
		{Member: &capability.TeamMember{Organizes: true, OutputSchema: json.RawMessage(`{"type":"object"}`)}},
	})
}

// Only a member that organizes the team is shown that it can post a task.
func TestWhoIsOfferedATask(t *testing.T) {
	c := NewCapability(CapabilityConfig{})
	types := func(organizes bool, templates ...*tools.ToolDescriptor) []string {
		view := capability.StepView{Member: &capability.TeamMember{ID: workerID, Organizes: organizes}}
		if len(templates) > 0 {
			view.Templates = func(name string) *tools.ToolDescriptor {
				if name == templates[0].Name {
					return templates[0]
				}
				return nil
			}
		}
		var in struct {
			Properties struct{ Type struct{ Enum []string } }
		}
		require.NoError(t, json.Unmarshal(c.OfferInStep(view)[0].InputSchema, &in))
		return in.Properties.Type.Enum
	}
	assert.Equal(t, []string{"fact", "finding", "question", "task"}, types(true))
	assert.Equal(t, []string{"fact", "finding", "question"}, types(false))
	assert.Equal(t, []string{"fact", "finding", "question", "task"}, types(true), "the one is not the other's")
	own := &tools.ToolDescriptor{Name: PostTool, InputSchema: json.RawMessage(`{"type":"object"}`)}
	assert.Empty(t, types(false, own), "a host's own schema")
}

func TestPostAndRead(t *testing.T) {
	f := newFixture(t, nil)
	got := f.ok(workerID, PostTool, `{"type":"question","body":"Which host?","cites":[]}`)
	assert.Equal(t, map[string]any{"post_id": "worker-1/post-1"}, got)
	f.ok(leadID, PostTool, `{"type":"finding","body":"Host A.","cites":[{"kind":"post","id":"worker-1/post-1"}]}`)
	assert.Equal(t, []team.Cite{{Kind: team.CitePost, ID: "worker-1/post-1"}}, f.post("lead-1/post-1").Cites)
	assert.Equal(t, map[string]any{"more": false, "posts": []any{
		map[string]any{"id": "worker-1/post-1", "position": 1.0, "author": workerID, "type": "question", "body": "Which host?"},
		map[string]any{"id": "lead-1/post-1", "position": 2.0, "author": leadID, "type": "finding", "body": "Host A.",
			"cites": []any{map[string]any{"kind": "post", "id": "worker-1/post-1"}}},
	}}, f.ok(leadID, ReadTool, `{}`))

	ids := func(tool, args string) (ids []string) {
		for _, p := range f.ok(workerID, tool, args)["posts"].([]any) {
			ids = append(ids, p.(map[string]any)["id"].(string))
		}
		return ids
	}
	assert.Equal(t, []string{"lead-1/post-1"}, ids(ReadTool, `{"after":1}`))
	assert.Equal(t, []string{"lead-1/post-1"}, ids(ReadTool, `{"types":["finding"]}`))
	assert.Equal(t, []string{"worker-1/post-1"}, ids(ReadTool, `{"author":"worker-1"}`))
	assert.Equal(t, []string{"lead-1/post-1"}, ids(ReadTool, `{"ids":["lead-1/post-1"]}`))
	assert.Equal(t, []string{"lead-1/post-1"}, ids(SearchTool, `{"text":"host a"}`))
	assert.Empty(t, ids(SearchTool, `{"text":"host","types":["task"]}`))
	f.refused("cite", workerID, PostTool, `{"type":"fact","body":"Full.","cites":[]}`)
	f.refused("args_invalid", workerID, PostTool, `{"type":"notice","body":"Full.","cites":[]}`)
}

func TestALongBoardIsReadInParts(t *testing.T) {
	f := newFixture(t, nil)
	for range DefaultLimit + 1 {
		f.ok(workerID, PostTool, `{"type":"question","body":"?","cites":[]}`)
	}
	first := f.ok(leadID, ReadTool, `{}`)
	assert.Len(t, first["posts"], DefaultLimit)
	assert.Equal(t, true, first["more"])
	rest := f.ok(leadID, ReadTool, fmt.Sprintf(`{"after":%d}`, DefaultLimit))
	assert.Len(t, rest["posts"], 1)
	assert.Equal(t, false, rest["more"])
	two := f.ok(leadID, SearchTool, `{"text":"?","limit":2}`)
	assert.Len(t, two["posts"], 2)
	assert.Equal(t, true, two["more"])
}

func TestRevise(t *testing.T) {
	f := newFixture(t, nil)
	f.ok(workerID, PostTool, `{"type":"question","body":"Which host?","cites":[]}`)
	const id = "worker-1/post-1"
	f.ok(workerID, ReviseTool, `{"post_id":"`+id+`","body":"Which disk?"}`)
	assert.Equal(t, "Which disk?", f.post(id).Body)
	f.refused("only its author", leadID, ReviseTool, `{"post_id":"`+id+`","withdraw":true}`)
	// A model that is not told which argument is missing sends the same call again.
	f.refused("give what the post says now in body, or set withdraw to true to withdraw it",
		workerID, ReviseTool, `{"post_id":"`+id+`","withdraw":false,"reason":"It names no disk."}`)
	f.refused("not both", workerID, ReviseTool, `{"post_id":"`+id+`","withdraw":true,"body":"New."}`)
	f.ok(workerID, ReviseTool, `{"post_id":"`+id+`","withdraw":true,"reason":"Answered."}`)
	assert.True(t, f.post(id).Withdrawn)
	read := f.ok(leadID, ReadTool, `{}`)["posts"].([]any)[0].(map[string]any)
	assert.Equal(t, true, read["withdrawn"])
	assert.Equal(t, "Answered.", read["reason"])
}

func TestTasks(t *testing.T) {
	f := newFixture(t, nil)
	f.ok(leadID, PostTool, `{"type":"task","body":"Check the disk.","cites":[]}`)
	const id = "lead-1/post-1"
	f.ok(workerID, ClaimTool, `{"task_id":"`+id+`"}`)
	assert.Equal(t, workerID, f.post(id).Holder)
	read := f.ok(leadID, ReadTool, `{}`)["posts"].([]any)[0].(map[string]any)
	assert.Equal(t, []any{"claimed", workerID}, []any{read["status"], read["holder"]})
	f.ok(leadID, CloseTool, `{"task_id":"`+id+`","outcome":"dropped"}`)
	assert.Equal(t, team.TaskDropped, f.post(id).Status)
}

func TestOrganizing(t *testing.T) {
	f := newFixture(t, nil)
	assert.Equal(t, map[string]any{"task_id": "lead-1/post-1"},
		f.ok(leadID, AssignTool, `{"member":"worker-1","task":"Check the disk."}`))
	assert.Equal(t, workerID, f.post("lead-1/post-1").Holder)
	open := f.ok(leadID, PostTool, `{"type":"task","body":"Check the network.","cites":[]}`)["post_id"].(string)
	assert.Equal(t, map[string]any{"task_id": open},
		f.ok(leadID, AssignTool, `{"member":"worker-1","task_id":"`+open+`"}`))
	assert.Equal(t, workerID, f.post(open).Holder)
	f.refused("not both", leadID, AssignTool, `{"member":"worker-1","task":"x","task_id":"y"}`)
	f.refused("give a new task in task, or the ID of an open one in task_id", leadID, AssignTool, `{"member":"worker-1"}`)

	assert.Equal(t, map[string]any{"members": []any{"worker-2", "worker-3"}},
		f.ok(leadID, AddTool, `{"role":"worker","count":2,"tasks":["Check the logs."]}`))
	f.refused("not a role", leadID, AddTool, `{"role":"writer"}`)
	f.ok(leadID, RetireTool, `{"member":"worker-1"}`)
	_, err := f.call(workerID, PostTool, `{"type":"question","body":"?","cites":[]}`)
	assert.ErrorContains(t, err, "no longer in the team")
}

func TestWaitPausesNobodyItself(t *testing.T) {
	f := newFixture(t, nil)
	assert.Equal(t, map[string]any{"waiting": true}, f.ok(leadID, WaitTool, `{}`))
	f.ok(leadID, PostTool, `{"type":"question","body":"It still runs.","cites":[]}`)
}

func TestFinish(t *testing.T) {
	f := newFixture(t, nil)
	assert.Equal(t, map[string]any{"status": StatusFinished}, f.ok(leadID, FinishTool, `{"output":{"answer":"disk"}}`))
	end, err := f.board.Ended(t.Context(), teamID)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"disk"}`, string(end.Output))
	_, err = f.call(leadID, PostTool, `{"type":"question","body":"?","cites":[]}`)
	assert.ErrorContains(t, err, team.ErrEnded.Error())

	gated := newFixture(t, func(c *team.Config) { c.Gated = true })
	assert.Equal(t, map[string]any{"status": StatusChecking}, gated.ok(leadID, FinishTool, `{"output":1}`))
	gated.refused("being checked", leadID, FinishTool, `{"output":2}`)
}

// The model sees what the output has to be, and one that is not is refused before the board
// has it.
func TestFinishTakesTheTeamsOutputOnly(t *testing.T) {
	for name, c := range map[string]struct{ schema, good, bad string }{
		"plain":   {`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`, `{"answer":"disk"}`, `{"answer":3}`},
		"defs":    {`{"$ref":"#/$defs/a","$defs":{"a":{"type":"string"}}}`, `"disk"`, `3`},
		"itself":  {`{"type":"object","properties":{"next":{"$ref":"#"}},"additionalProperties":false}`, `{"next":{"next":{}}}`, `{"next":{"other":1}}`},
		"a place": {`{"type":"object","properties":{"a":{"type":"string"},"b":{"$ref":"#/properties/a"}}}`, `{"b":"x"}`, `{"b":1}`},
		"a property called default": {
			`{"type":"object","properties":{"default":{"$ref":"#/properties/n"},"n":{"type":"number"}},"default":{"$ref":"#/x"}}`,
			`{"default":1}`, `{"default":"x"}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, nil)
			f.output = json.RawMessage(c.schema)
			_, err := f.call(leadID, FinishTool, `{"output":`+c.bad+`}`)
			require.Error(t, err)
			_, err = f.call(leadID, FinishTool, `{}`)
			require.Error(t, err)
			end, err := f.board.Ended(t.Context(), teamID)
			require.NoError(t, err)
			require.Nil(t, end)
			f.ok(leadID, FinishTool, `{"output":`+c.good+`}`)
		})
	}
}

func TestACallThatIsSentAgainCountsOnce(t *testing.T) {
	f := newFixture(t, nil)
	for range 2 {
		got, err := f.callAs("same", workerID, PostTool, `{"type":"question","body":"?","cites":[]}`)
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"post_id": "worker-1/post-1"}, got)
	}
	assert.Len(t, f.posts(), 1)
	_, err := f.callAs("", workerID, PostTool, `{"type":"question","body":"?","cites":[]}`)
	assert.ErrorContains(t, err, "call key")
}

func TestACallOfNoMember(t *testing.T) {
	execs, err := NewCapability(CapabilityConfig{Board: team.NewBoard(team.NewMemoryJournal())}).Bind(capability.SessionView{})
	require.NoError(t, err)
	require.Len(t, execs, 1)
	assert.Equal(t, ExecutorMode, execs[0].Name())
	_, err = execs[0].Execute(t.Context(), &tools.ToolDescriptor{Name: PostTool}, json.RawMessage(`{}`))
	assert.ErrorIs(t, err, errNoMember)
}

func TestAnInstanceThatWasReplacedDoesNothing(t *testing.T) {
	f := newFixture(t, nil)
	f.number[workerID] = 0
	for _, tool := range []string{ReadTool, ClaimTool} {
		_, err := f.call(workerID, tool, `{"task_id":"x"}`)
		assert.ErrorContains(t, err, team.ErrStale.Error(), tool)
	}
}

// recording is a host's own board: it reads arguments the host added, and has a tool.
type recording struct {
	team.Board
	extras []map[string]any
	tool   string
}

func (r *recording) Apply(ctx context.Context, id string, cmd *team.Command) (*team.Result, error) {
	r.extras = append(r.extras, cmd.Extras)
	return r.Board.Apply(ctx, id, cmd)
}

func (r *recording) Read(ctx context.Context, id string, by team.Reader, q *team.Query) ([]team.Post, error) {
	r.extras = append(r.extras, q.Extras)
	return r.Board.Read(ctx, id, by, q)
}

func (r *recording) RegisterTools(reg *tools.Registry) {
	reg.RegisterExecutor(votes{})
	_ = reg.Register(&tools.ToolDescriptor{
		Name: r.tool, Mode: votes{}.Name(), Description: "Vote.", InputSchema: json.RawMessage(`{"type":"object"}`),
	})
}

type votes struct{}

func (votes) Name() string { return "votes" }
func (votes) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"voted":true}`), nil
}

func TestAHostExtendsTheTools(t *testing.T) {
	f := newFixture(t, nil)
	own := &recording{Board: f.board, tool: "board__vote"}
	f.board = own
	addPriority := func(d *tools.ToolDescriptor) {
		d.Description = "Post, as we do it here."
		d.InputSchema = json.RawMessage(`{"type":"object"}`)
	}
	f.overrides = []toolset.Override{{Name: PostTool, Patch: addPriority}, {Name: ReadTool, Patch: addPriority}}
	entry, _ := f.toolset(workerID).Lookup(PostTool)
	assert.Equal(t, "Post, as we do it here.", entry.Descriptor.Description)
	f.ok(workerID, PostTool, `{"type":"question","body":"?","priority":"high","cites":[]}`)
	f.ok(workerID, ReadTool, `{"floor":2}`)
	assert.Equal(t, []map[string]any{{"priority": "high"}, {"floor": 2.0}}, own.extras)
	assert.Equal(t, map[string]any{"voted": true}, f.ok(workerID, "board__vote", `{}`), "every member has the board's own")
}

func TestABoardsToolMayNotLookLikeOneOfTheTeams(t *testing.T) {
	_, err := NewCapability(CapabilityConfig{Board: &recording{tool: "team__vote"}}).Tools(capability.CatalogConfig{})
	assert.ErrorContains(t, err, "team__vote")
}
