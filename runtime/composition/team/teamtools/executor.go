package teamtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// What team__finish returns as its status.
const (
	// StatusFinished is a team that has ended with the output.
	StatusFinished = "finished"
	// StatusChecking is an output that is now put to the team's gate.
	StatusChecking = "checking"

	keyStatus = "status"
)

var (
	errNoMember = errors.New("team tools: runs only as a call by a member of a team")
	errNoKey    = errors.New("team tools: the call has no call key, so a repeat of it could not be told")
	errNoBoard  = errors.New("team tools: there is no board")
	errBoth     = errors.New("give one of the two, not both")
	errNoBody   = errors.New("give what the post says now in body, or set withdraw to true to withdraw it")
	errNoTask   = errors.New("give a new task in task, or the ID of an open one in task_id")
)

// executor turns the calls of members into commands for the board. It holds nothing of a
// team: who calls is in the call.
type executor struct{ board team.Board }

var _ tools.CallExecutor = (*executor)(nil)

// Name implements tools.Executor.
func (*executor) Name() string { return ExecutorMode }

// Execute implements tools.Executor. Who calls comes with the call (ExecuteCall).
func (*executor) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, errNoMember
}

// arguments are those of all the tools.
type arguments struct {
	After    int             `json:"after"`
	Author   string          `json:"author"`
	Body     string          `json:"body"`
	Cites    []team.Cite     `json:"cites"`
	Count    int             `json:"count"`
	IDs      []string        `json:"ids"`
	Limit    int             `json:"limit"`
	Member   string          `json:"member"`
	Outcome  team.TaskStatus `json:"outcome"`
	Output   json.RawMessage `json:"output"`
	PostID   string          `json:"post_id"`
	Reason   string          `json:"reason"`
	Role     string          `json:"role"`
	Task     string          `json:"task"`
	TaskID   string          `json:"task_id"`
	Tasks    []string        `json:"tasks"`
	Text     string          `json:"text"`
	Type     team.PostType   `json:"type"`
	Types    []team.PostType `json:"types"`
	Withdraw bool            `json:"withdraw"`
}

// known are the arguments of each tool. Any other is one the host added.
var known = map[string][]string{
	PostTool:   {argType, argBody, argCites},
	ReadTool:   {argAfter, argIDs, argTypes, argAuthor, argLimit},
	SearchTool: {argText, argTypes, argAuthor, argLimit, argAfter},
	ReviseTool: {argPostID, argBody, argCites, argWithdraw, argReason},
	ClaimTool:  {argTaskID},
	CloseTool:  {argTaskID, argOutcome},
	WaitTool:   {},
	AssignTool: {argMember, argTask, argTaskID},
	AddTool:    {argRole, argCount, argTasks},
	RetireTool: {argMember},
	FinishTool: {argOutput},
}

// ExecuteCall implements tools.CallExecutor.
func (e *executor) ExecuteCall(
	ctx context.Context, d *tools.ToolDescriptor, call tools.ToolCall,
) (json.RawMessage, []types.ContentPart, error) {
	switch {
	case call.Origin.Member.ID == "":
		return nil, nil, errNoMember
	case e.board == nil:
		return nil, nil, errNoBoard
	}
	names, ok := known[d.Name]
	if !ok {
		return nil, nil, fmt.Errorf("team tools: unknown tool %q", d.Name)
	}
	var args arguments
	extras, err := tools.DecodeArgsExtras(call.Args, &args, names...)
	if err != nil {
		return nil, nil, fmt.Errorf("the arguments: %w", err)
	}
	if len(extras) == 0 {
		extras = nil
	}
	var result any
	switch d.Name {
	case WaitTool:
		result = map[string]bool{"waiting": true}
	case ReadTool, SearchTool:
		result, err = e.read(ctx, &call.Origin.Member, &args, extras)
	default:
		result, err = e.command(ctx, d.Name, &call.Origin, &args, extras)
	}
	if err != nil {
		return nil, nil, err
	}
	raw, err := json.Marshal(result)
	return raw, nil, err
}

// command has the board do what a call says.
func (e *executor) command(
	ctx context.Context, tool string, from *tools.CallOrigin, args *arguments, extras map[string]any,
) (any, error) {
	if from.CallKey == "" {
		return nil, errNoKey
	}
	cmd, err := commandOf(tool, args)
	if err != nil {
		return nil, err
	}
	cmd.ID, cmd.At, cmd.Extras = from.CallKey, time.Now().UTC(), extras
	cmd.Member, cmd.Number = from.Member.ID, from.Member.Number
	res, err := e.board.Apply(ctx, from.Member.Team, cmd)
	if err != nil {
		return nil, err
	}
	if res.Refused != "" {
		return nil, errors.New(res.Refused)
	}
	return resultOf(cmd, res), nil
}

// commandOf is the command a call is, without who gives it.
func commandOf(tool string, args *arguments) (*team.Command, error) {
	post := &team.NewPost{Type: args.Type, Body: args.Body, Cites: args.Cites}
	switch tool {
	case PostTool:
		return &team.Command{Kind: team.DoPost, Post: post}, nil
	case ReviseTool:
		return revision(args, post)
	case ClaimTool:
		return &team.Command{Kind: team.DoClaim, Target: args.TaskID}, nil
	case CloseTool:
		return &team.Command{Kind: team.DoClose, Target: args.TaskID, Outcome: args.Outcome}, nil
	case AssignTool:
		return assignment(args)
	case AddTool:
		return &team.Command{Kind: team.DoAdd, Role: args.Role, Count: args.Count, Tasks: args.Tasks}, nil
	case RetireTool:
		return &team.Command{Kind: team.DoRetire, Target: args.Member}, nil
	default: // FinishTool
		return &team.Command{Kind: team.DoFinish, Output: args.Output}, nil
	}
}

func revision(args *arguments, post *team.NewPost) (*team.Command, error) {
	switch {
	case args.Withdraw && args.Body != "":
		return nil, fmt.Errorf("%s and %s: %w", argWithdraw, argBody, errBoth)
	case args.Withdraw:
		return &team.Command{Kind: team.DoWithdraw, Target: args.PostID, Reason: args.Reason}, nil
	case args.Body == "":
		return nil, errNoBody
	}
	return &team.Command{Kind: team.DoCorrect, Target: args.PostID, Post: post}, nil
}

func assignment(args *arguments) (*team.Command, error) {
	switch {
	case args.Task != "" && args.TaskID != "":
		return nil, fmt.Errorf("%s and %s: %w", argTask, argTaskID, errBoth)
	case args.TaskID != "":
		return &team.Command{Kind: team.DoAssign, Target: args.Member, Task: args.TaskID}, nil
	case args.Task == "":
		return nil, errNoTask
	}
	return &team.Command{Kind: team.DoAssign, Target: args.Member, Post: &team.NewPost{Body: args.Task}}, nil
}

// resultOf is what a member is told of a command that was done.
func resultOf(cmd *team.Command, res *team.Result) map[string]any {
	switch cmd.Kind { //nolint:exhaustive // those of commandOf
	case team.DoPost:
		return map[string]any{argPostID: res.Post}
	case team.DoCorrect, team.DoWithdraw:
		return map[string]any{argPostID: cmd.Target}
	case team.DoClaim, team.DoClose:
		return map[string]any{argTaskID: cmd.Target}
	case team.DoAssign:
		if cmd.Task != "" {
			return map[string]any{argTaskID: cmd.Task}
		}
		return map[string]any{argTaskID: res.Post}
	case team.DoAdd:
		return map[string]any{"members": res.Members}
	case team.DoRetire:
		return map[string]any{argMember: cmd.Target}
	default:
		if res.Gate {
			return map[string]any{keyStatus: StatusChecking}
		}
		return map[string]any{keyStatus: StatusFinished}
	}
}

// Post is a post as members see it.
type Post struct {
	ID        string          `json:"id"`
	Position  int             `json:"position"`
	Author    string          `json:"author"` // a member's ID, or "runtime"
	Type      team.PostType   `json:"type"`
	Body      string          `json:"body"`
	Cites     []team.Cite     `json:"cites,omitempty"`
	Status    team.TaskStatus `json:"status,omitempty"`
	Holder    string          `json:"holder,omitempty"`
	Revisions int             `json:"revisions,omitempty"`
	Withdrawn bool            `json:"withdrawn,omitempty"`
	// WithdrawnBy is "host" for a post that its author did not withdraw itself.
	WithdrawnBy string `json:"withdrawn_by,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// Posts are posts as members see them.
func Posts(found []team.Post) []Post {
	posts := make([]Post, len(found)) // a list in JSON when there are none
	for i := range found {
		p := &found[i]
		posts[i] = Post{
			ID: p.ID, Position: p.Position, Author: p.Author.ID, Type: p.Type, Body: p.Body, Cites: p.Cites,
			Status: p.Status, Holder: p.Holder, Revisions: p.Revisions, Withdrawn: p.Withdrawn, Reason: p.Reason,
		}
		if p.WithdrawnBy != nil && p.WithdrawnBy.Kind == team.ByHost {
			posts[i].WithdrawnBy = string(team.ByHost)
		}
		if posts[i].Author == "" {
			posts[i].Author = string(p.Author.Kind)
		}
	}
	return posts
}

// read returns posts, and whether there are more than it was to return.
func (e *executor) read(
	ctx context.Context, by *tools.MemberOrigin, args *arguments, extras map[string]any,
) (any, error) {
	limit := args.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	found, err := e.board.Read(ctx, by.Team, team.Reader{Member: by.ID, Number: by.Number}, &team.Query{
		IDs: args.IDs, After: args.After, Types: args.Types, Author: args.Author, Text: args.Text,
		Limit: limit + 1, Extras: extras,
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"posts": Posts(found[:min(len(found), limit)]), "more": len(found) > limit}, nil
}
