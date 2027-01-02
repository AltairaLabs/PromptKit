package teamtools

import (
	"encoding/json"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// The arguments of the tools.
const (
	argAfter    = "after"
	argAuthor   = "author"
	argBody     = "body"
	argCites    = "cites"
	argCount    = "count"
	argIDs      = "ids"
	argLimit    = "limit"
	argMember   = "member"
	argOutcome  = "outcome"
	argOutput   = "output"
	argPostID   = "post_id"
	argReason   = "reason"
	argRole     = "role"
	argTask     = "task"
	argTaskID   = "task_id"
	argTasks    = "tasks"
	argText     = "text"
	argType     = "type"
	argTypes    = "types"
	argWithdraw = "withdraw"
)

const keyProperties = "properties"

// schema is a part of a JSON schema.
type schema = map[string]any

func of(typ, description string) schema {
	s := schema{argType: typ}
	if description != "" {
		s["description"] = description
	}
	return s
}

func text(description string) schema { return of("string", description) }

func number(description string) schema {
	s := of("integer", description)
	s["minimum"] = 1
	return s
}

func list(item schema, description string) schema {
	s := of("array", description)
	s["items"] = item
	return s
}

func oneOf[T ~string](description string, values ...T) schema {
	s := text(description)
	s["enum"] = values
	return s
}

// object is the schema of an object with properties, of which some are required.
func object(properties schema, required ...string) schema {
	s := schema{argType: "object", keyProperties: properties}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func tool(name, description string, in schema) *tools.ToolDescriptor {
	raw, _ := json.Marshal(in) // made of maps, lists and strings
	return &tools.ToolDescriptor{Name: name, Mode: ExecutorMode, Description: description, InputSchema: raw}
}

// descriptors are the tools as they are before a host changes them, new for each caller.
func descriptors() []*tools.ToolDescriptor {
	cites := list(object(schema{
		"kind": oneOf("What it names.", team.CitePost, team.CiteCall, team.CiteFile, team.CiteSource),
		"id":   text("The ID of the post or tool call, or the name of the file or source."),
	}, "kind", "id"), "What this rests on, or [] for nothing. A fact has to cite the tool call, file or source that "+
		"shows it: the result of a tool call begins with its call_id, so cite {\"kind\": \"call\", \"id\": that call_id}. "+
		"A finding has to cite the posts it follows from.")
	types := list(oneOf("", team.Fact, team.Finding, team.Task, team.Question, team.Notice), "Only posts of these types.")
	author := text("Only posts by this member.")
	limit := number("How many posts to return at most. 50 if not given.")

	return []*tools.ToolDescriptor{
		tool(PostTool, "Put a post on the team's board, for every member to read.", object(schema{
			argType: oneOf("A fact is something observed, a finding a conclusion from other posts, a task work that "+
				"another member is to do, which only an organizer of the team can post, and a question is answered "+
				"by a post that cites it.",
				team.Fact, team.Finding, team.Question, team.Task),
			argBody:  text("What it says."),
			argCites: cites,
		}, argType, argBody, argCites)),
		tool(ReadTool, "Read the team's board, oldest posts first. If more is true, read on after the last position.",
			object(schema{
				argAfter: of("integer", "Only posts after this position."),
				argIDs:   list(text(""), "Only the posts with these IDs."),
				argTypes: types, argAuthor: author, argLimit: limit,
			})),
		tool(SearchTool, "Find posts on the team's board by their text.", object(schema{
			argText:  text("Text that the post contains, in any case."),
			argTypes: types, argAuthor: author, argLimit: limit,
			argAfter: of("integer", "Only posts after this position."),
		}, argText)),
		tool(ReviseTool, "Correct or withdraw one of your own posts. Members whose posts rest on it are told.",
			object(schema{
				argPostID:   text("The ID of the post."),
				argBody:     text("What it says now, in full. Required unless you withdraw it."),
				argCites:    cites,
				argWithdraw: of("boolean", "True to withdraw it. Do not give a body then."),
				argReason:   text("Why it is withdrawn."),
			}, argPostID)),
		tool(ClaimTool, "Take an open task that another member created. Only one member can hold it. "+
			"Report your result in a post that cites it.", object(schema{
			argTaskID: text("The ID of the task."),
		}, argTaskID)),
		tool(CloseTool, "Close a task you created, or one whose creator has left the team, once its result "+
			"is good or it is not needed any more. "+
			"Its holder is told.", object(schema{
			argTaskID:  text("The ID of the task."),
			argOutcome: oneOf("Whether it was done, or dropped.", team.TaskDone, team.TaskDropped),
		}, argTaskID, argOutcome)),
		tool(WaitTool, "Stop until something concerns you, such as an answer, a task, or a post about a task of yours.",
			object(schema{})),
		tool(AssignTool, "Give another member a task: a new one, or one that is open on the board.", object(schema{
			argMember: text("The ID of the member."),
			argTask:   text("What a new task says: all that the member has to know to do it."),
			argTaskID: text("The ID of an open task to give it instead. Leave task out then."),
		}, argMember)),
		tool(AddTool, "Add members to the team.", object(schema{
			argRole:  text("The role they have."),
			argCount: number("How many. One for each task if not given, or one."),
			argTasks: list(text(""), "A task for each of them, in turn."),
		}, argRole)),
		tool(RetireTool, "End a member's part in the team. The tasks it holds are open again.", object(schema{
			argMember: text("The ID of the member."),
		}, argMember)),
		tool(FinishTool, "Propose the output of the whole team. The team ends when it is accepted.", object(schema{
			argOutput: schema{"description": "The output."},
		}, argOutput)),
	}
}
