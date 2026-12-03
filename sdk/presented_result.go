package sdk

import "github.com/AltairaLabs/PromptKit/runtime/v2/types"

// PresentedResult is a tool handler's result together with the files the
// call presented to the person, such as a chart or a report a sandbox
// produced. A handler presents files by returning one in place of its result:
//
//	conv.OnTool("plot", func(args map[string]any) (any, error) {
//	    file, err := sandbox.Plot(args)
//	    if err != nil {
//	        return nil, err
//	    }
//	    return sdk.PresentedResult{
//	        Result:  "Plotted monthly load.",
//	        Outputs: []types.PresentedOutput{{ID: file.ID, Filename: "chart.png", MIMEType: "image/png"}},
//	    }, nil
//	})
//
// Every handler that returns a value can return one, as a value or a pointer:
// those of [Conversation.OnTool], [Conversation.OnTools],
// [Conversation.OnToolCtx], [Conversation.OnToolCall] and the execution
// handlers of [Conversation.OnToolAsync], [Conversation.OnToolAsyncWithContext]
// and [Conversation.OnToolAsyncCall], approved calls included, and a client
// tool's: a [ClientToolHandler]'s, and the answer a caller gives
// [Conversation.SendToolResult] or the partial output it gives
// [Conversation.FailClientTool]. A client's Result may be content parts
// ([]types.ContentPart), given to the model as
// [Conversation.SendToolResultMultimodal] gives them.
//
// Result is serialized and sent to the model as a handler's return value is,
// followed by a note naming each output (types.PresentedOutputsNote). The
// outputs themselves are never sent to the model: they are kept on the call's
// tool result (types.MessageToolResult.Outputs), listed by
// [Response.Outputs], streamed as [ChunkOutputPresented] chunks and reported
// with a tool.output.presented event. A handler that returns an error
// presents nothing.
type PresentedResult struct {
	// Result is the tool's result, as a handler would return it.
	Result any
	// Outputs are the files the call presented, in order. Each is a
	// reference the host issued: PromptKit never holds the file's bytes.
	Outputs []types.PresentedOutput
}

// presentedResultOf splits a handler's return value into the result the model
// is given and the outputs it presented: a PresentedResult's (value or
// non-nil pointer), else the value as it is with none.
func presentedResultOf(v any) (any, []types.PresentedOutput) {
	if r, ok := asPresentedResult(v); ok {
		return r.Result, r.Outputs
	}
	return v, nil
}

// asPresentedResult returns v as a PresentedResult when it is one (a value or
// a non-nil pointer).
func asPresentedResult(v any) (PresentedResult, bool) {
	switch r := v.(type) {
	case PresentedResult:
		return r, true
	case *PresentedResult:
		if r != nil {
			return *r, true
		}
	}
	return PresentedResult{}, false
}
