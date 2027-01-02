package sdk

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

const teamPack = `{
  "id": "t", "name": "t", "version": "1.0.0", "template_engine": {"version": "v1", "syntax": "{{variable}}"},
  "prompts": {
    "lead": {"id": "lead", "name": "Lead", "version": "1.0.0", "description": "Leads.", "system_template": "You lead."},
    "worker": {"id": "worker", "name": "Worker", "version": "1.0.0", "description": "Works.",
      "system_template": "You work.", "tools": ["look"]}
  },
  "tools": {"look": {"name": "look", "description": "Look.", "parameters": {"type": "object", "properties": {}}}},
  "compositions": {"c": {"version": 1, "output": "solve", "steps": [{"id": "solve", "kind": "team", "goal": "${input.goal}",
    "roles": ["lead", "worker"], "start": ["lead", "worker"], "output_schema": "out.json"}]}}
}`

// teamScripts is a model whose members say what is scripted, by step and round.
type teamScripts struct {
	*mock.ToolProvider
	turns map[string][]mock.Turn
	asked map[string][]providers.PredictionRequest
	tools map[string][]string
}

func newTeamScripts(turns map[string][]mock.Turn) *teamScripts {
	return &teamScripts{ToolProvider: mock.NewToolProvider("m", "m", false, nil), turns: turns,
		asked: map[string][]providers.PredictionRequest{}, tools: map[string][]string{}}
}

func (*teamScripts) SupportsStreaming() bool { return false }

func (*teamScripts) BuildTooling(offered []*providers.ToolDescriptor) (providers.ProviderTools, error) {
	return offered, nil
}

func (m *teamScripts) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, offered providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	step := stepOf(&req)
	n := len(m.asked[step])
	m.asked[step] = append(m.asked[step], req)
	m.tools[step] = nil
	descriptors, _ := offered.([]*providers.ToolDescriptor)
	for _, d := range descriptors {
		m.tools[step] = append(m.tools[step], d.Name+": "+d.Description)
	}
	turns := m.turns[step]
	turn := turns[min(n, len(turns)-1)]
	resp := providers.PredictionResponse{Content: turn.Content}
	for i, call := range turn.ToolCalls {
		raw, _ := json.Marshal(call.Arguments)
		resp.ToolCalls = append(resp.ToolCalls, types.MessageToolCall{ID: string(rune('a' + i)), Name: call.Name, Args: raw})
	}
	return resp, resp.ToolCalls, nil
}

func does(name string, args map[string]any) mock.Turn {
	return mock.Turn{ToolCalls: []mock.ToolCall{{Name: name, Arguments: args}}}
}

// reports is a holder's post that its task is done, which tells who created the task.
func reports(task string) mock.Turn {
	return does("team__post", map[string]any{"type": "finding", "body": "It is done.",
		"cites": []any{map[string]any{"kind": "post", "id": task}}})
}

func heldLook() map[string][]mock.Turn {
	return map[string][]mock.Turn{
		"solve/lead-1": {
			does("team__assign", map[string]any{"member": "worker-1", "task": "Look."}), does("team__wait", nil),
			does("team__finish", map[string]any{"output": map[string]any{"answer": "seen"}}),
		},
		"solve/worker-1": {
			does("look", nil), {Content: "To see it."},
			reports("lead-1/post-1"), {Content: "Done."},
		},
	}
}

func openTeam(t *testing.T, opts ...Option) *Conversation {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "p.pack.json"), []byte(teamPack), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "out.json"), []byte(
		`{"type":"object","required":["answer"],"properties":{"answer":{"type":"string"}}}`), 0o600))
	conv, err := OpenComposition(filepath.Join(dir, "p.pack.json"), "c",
		append([]Option{WithLimits(limits.Limits{TeamConcurrency: 1})}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	return conv
}

// A team that waits for an approval is stored with its conversation. Another process answers
// it, after its member said why it wants the call, which then runs once.
func TestTeam_WaitsForAnApprovalAcrossProcesses(t *testing.T) {
	model, store, pending, ran := newTeamScripts(heldLook()), statestore.NewMemoryStore(), sdktools.NewMemoryPendingStore(), 0
	open := func() *Conversation {
		conv := openTeam(t, WithProvider(model), WithStateStore(store), WithPendingStore(pending), WithConversationID("c-1"))
		conv.OnToolAsync("look", func(map[string]any) sdktools.PendingResult {
			return sdktools.PendingResult{Reason: "ask"}
		}, func(map[string]any) (any, error) {
			ran++
			return "a disk", nil
		})
		return conv
	}
	resp, err := open().Send(t.Context(), `{"goal":"Find it."}`)
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 1)
	assert.Equal(t, "worker-1", resp.PendingTools()[0].Member)
	maker := &types.CallMaker{Step: "solve", Member: "worker-1", Role: "worker", Call: "worker-1/call-1"}
	require.Len(t, resp.ToolCalls(), 1)
	assert.Equal(t, maker, resp.ToolCalls()[0].MadeBy)

	resp, err = open().Send(t.Context(), "Why?", ForTeamMember("worker-1"))
	require.NoError(t, err)
	assert.Equal(t, "To see it.", resp.Text())
	require.Len(t, resp.PendingTools(), 1)
	assert.Zero(t, ran)

	conv := open()
	_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
	require.NoError(t, err)
	resp, err = conv.Continue(t.Context())
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"seen"}`, string(resp.CompositionOutput()))
	assert.Equal(t, 1, ran)
	assert.Len(t, model.asked["solve/lead-1"], 3)
	assert.Len(t, model.asked["solve/worker-1"], 4)
	stored := conv.Messages(t.Context())
	var looks []evals.ToolCallRecord
	for _, r := range evals.ExtractToolCalls(stored) {
		if r.ToolName == "look" {
			looks = append(looks, r)
		}
	}
	require.Len(t, looks, 1, "the stored conversation has the call once")
	assert.Equal(t, maker, looks[0].MadeBy)
	assert.Empty(t, looks[0].Error)
}

// lostTouch is a board that a process cannot reach any more once it is dead.
type lostTouch struct {
	team.Board
	dead bool
	last map[string]int
}

func (b *lostTouch) Apply(ctx context.Context, id string, cmd *team.Command) (*team.Result, error) {
	if b.dead {
		return nil, context.DeadlineExceeded
	}
	res, err := b.Board.Apply(ctx, id, cmd)
	if err == nil && res.Number > 0 {
		b.last[cmd.Member] = res.Number
	}
	return res, err
}

// A process dies as a member answers. Another one, on the same board and store, is handed the
// answer, and the member goes on where it was.
func TestTeam_GoesOnInAnotherProcess(t *testing.T) {
	model := newTeamScripts(map[string][]mock.Turn{
		"solve/lead-1": {
			does("team__assign", map[string]any{"member": "worker-1", "task": "Look."}), does("team__wait", nil),
			does("team__finish", map[string]any{"output": map[string]any{"answer": "seen"}}),
		},
		"solve/worker-1": {
			reports("lead-1/post-1"), {Content: "I closed it."},
		},
	})
	board := &lostTouch{Board: team.NewBoard(team.NewMemoryJournal()), last: map[string]int{}}
	store := teamhost.NewMemoryConversations()
	var id string
	var replies []string
	open := func() *Conversation {
		return openTeam(t, WithProvider(model), WithTeam(board, WithTeamConversations(store),
			WithTeamReplies(func(_ context.Context, r *stage.TeamReply) error {
				id, replies = r.Team, append(replies, r.Member+": "+r.Text)
				if len(replies) == 1 {
					board.dead = true
					return context.DeadlineExceeded
				}
				return nil
			})))
	}
	_, err := open().Send(t.Context(), `{"goal":"Find it."}`, WithCompositionRunID("run-1"))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	board.dead = false
	_, err = board.Apply(t.Context(), id, &team.Command{
		ID: "gone", Kind: team.DoGone, Member: "worker-1", Number: board.last["worker-1"],
	})
	require.NoError(t, err)

	resp, err := open().Send(t.Context(), `{"goal":"Find it."}`, WithCompositionRunID("run-1"))
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"seen"}`, string(resp.CompositionOutput()))
	assert.Equal(t, []string{"worker-1: I closed it.", "worker-1: I closed it."}, replies)
	assert.Len(t, model.asked["solve/worker-1"], 2, "it was not asked again")
	assert.Len(t, model.asked["solve/lead-1"], 3)
	assert.Contains(t, model.asked["solve/lead-1"][2].Messages[0].GetContent()+
		model.asked["solve/lead-1"][2].Messages[1].GetContent(), "Find it.", "the lead has its conversation")
}

func TestTeam_ConversationsNeedABoard(t *testing.T) {
	err := WithTeam(nil, WithTeamConversations(teamhost.NewMemoryConversations()))(&config{})
	require.ErrorContains(t, err, "needs a board that outlasts the run")
}

// raising is a host's capability with a tool for every member.
type raising struct{ by []string }

func (*raising) Name() string                   { return "raising" }
func (*raising) Init(_ CapabilityContext) error { return nil }
func (*raising) Close() error                   { return nil }

func (r *raising) RegisterTools(reg *tools.Registry) {
	_ = reg.Register(&tools.ToolDescriptor{Name: "raise_concern", Description: "Tell a person.", Mode: "raising",
		InputSchema: json.RawMessage(`{"type":"object"}`)})
	reg.RegisterExecutor(concerns{r})
}

type concerns struct{ to *raising }

func (concerns) Name() string { return "raising" }

func (concerns) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}

func (c concerns) ExecuteCall(
	_ context.Context, _ *tools.ToolDescriptor, call tools.ToolCall,
) (json.RawMessage, []types.ContentPart, error) {
	c.to.by = append(c.to.by, call.Origin.Member.ID)
	return json.RawMessage(`{"told":true}`), nil, nil
}

func TestTeam_AHostsOwn(t *testing.T) {
	turns := heldLook()
	turns["solve/worker-1"] = []mock.Turn{
		does("raise_concern", nil), reports("lead-1/post-1"),
		{Content: "Done."},
	}
	model, raised, board := newTeamScripts(turns), &raising{}, team.NewBoard(team.NewMemoryJournal())
	var replies []string
	var id string
	conv := openTeam(t, WithProvider(model), WithCapability(raised),
		WithToolDescriptorOverride("team__wait", func(d *tools.ToolDescriptor) { d.Description = "Rest." }),
		WithTeam(board, WithTeamTools("raise_concern"),
			WithTeamPrompt(func(m *capability.TeamMember) string { return "Be kind, " + m.ID + "." }),
			WithTeamReplies(func(_ context.Context, r *stage.TeamReply) error {
				id, replies = r.Team, append(replies, r.Member+": "+r.Text)
				return nil
			})))
	_, err := conv.Send(t.Context(), `{"goal":"Find it."}`)
	require.NoError(t, err)
	assert.Equal(t, []string{"worker-1"}, raised.by)
	assert.Equal(t, []string{"worker-1: Done."}, replies)
	assert.Contains(t, model.tools["solve/lead-1"], "raise_concern: Tell a person.")
	assert.Contains(t, model.tools["solve/lead-1"], "team__wait: Rest.")
	assert.Equal(t, "You work.\n\nBe kind, worker-1.", model.asked["solve/worker-1"][0].System)
	posts, err := board.Read(t.Context(), id, team.Reader{Host: true}, &team.Query{})
	require.NoError(t, err)
	assert.Len(t, posts, 2, "the board is the host's")

	conv = openTeam(t, WithProvider(newTeamScripts(turns)), WithTeam(nil, WithTeamTools("look")))
	_, err = conv.Send(t.Context(), `{"goal":"Find it."}`)
	require.ErrorContains(t, err, `the host's tool "look" for teams has a name that the pack or the runtime uses`)
}
