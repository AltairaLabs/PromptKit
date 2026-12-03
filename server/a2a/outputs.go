package a2aserver

import (
	"context"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// OutputURIResolver returns the URI from which a client fetches a file a tool
// presented. output.ID is the reference the host issued when it stored the
// file. ctx is the turn's context, which carries the values of the request
// that started the turn (the caller's identity, for one), so the URI can be
// scoped or signed for that caller.
type OutputURIResolver func(ctx context.Context, output types.PresentedOutput) (string, error)

// WithOutputURIResolver sets how the server turns a presented output into the
// URI a client fetches it from.
//
// Each file a turn's tools present (OutputsResult, EventOutput) reaches the
// caller as a task artifact of its own, named after the file: after the
// reply's artifacts on SendMessage, and as it is presented on a stream. With a
// URI the artifact holds a file part: 1.0's url, filename and mediaType, or
// 0.3's {"kind":"file","file":{"uri","name","mimeType"}}. Neither version
// allows a file part without content, so when there is no URI (no resolver,
// a resolver error, or an empty URI) the artifact holds a data part describing
// the output instead: {"id","filename","mimeType","sizeBytes"}, where id is the
// reference the host issued and unknown fields are left out. A resolver error
// is logged and never fails the task.
func WithOutputURIResolver(resolve OutputURIResolver) Option {
	return func(s *Server) { s.outputURI = resolve }
}

// resultOutputs returns the outputs a turn presented: none unless its result
// implements OutputsResult.
func resultOutputs(resp SendResult) []types.PresentedOutput {
	if r, ok := resp.(OutputsResult); ok {
		return r.Outputs()
	}
	return nil
}

// outputArtifact returns the artifact id that presents output, named after
// its file.
func (s *Server) outputArtifact(ctx context.Context, id string, output types.PresentedOutput) a2a.Artifact {
	return a2a.Artifact{ArtifactID: id, Name: output.Filename, Parts: []a2a.Part{s.outputPart(ctx, output)}}
}

// outputPart returns a file part at the output's resolved URI. A2A has no file
// part without content (1.0's Part needs url or raw, 0.3's FilePart a uri or
// bytes), so an output with no URI is described in a data part instead.
func (s *Server) outputPart(ctx context.Context, output types.PresentedOutput) a2a.Part {
	if uri := s.resolveOutputURI(ctx, output); uri != "" {
		return a2a.Part{URL: &uri, Filename: output.Filename, MediaType: output.MIMEType}
	}
	return a2a.Part{Data: outputReference(output)}
}

// resolveOutputURI returns the URI the host resolves output to, or "" when it
// set no resolver or the resolver failed. A failure is logged and costs only
// this output its URI: the turn's result does not depend on it.
func (s *Server) resolveOutputURI(ctx context.Context, output types.PresentedOutput) string {
	if s.outputURI == nil {
		return ""
	}
	uri, err := s.outputURI(ctx, output)
	if err != nil {
		s.log().Warn("a2a: failed to resolve a presented output's URI; sending its reference instead",
			"output_id", output.ID, "error", err)
		return ""
	}
	return uri
}

// outputReference is the data part's description of an output: the reference
// the host issued, and what the file is. Unknown fields are left out.
func outputReference(output types.PresentedOutput) map[string]any {
	ref := map[string]any{"id": output.ID}
	if output.Filename != "" {
		ref["filename"] = output.Filename
	}
	if output.MIMEType != "" {
		ref["mimeType"] = output.MIMEType
	}
	if output.SizeBytes > 0 {
		ref["sizeBytes"] = output.SizeBytes
	}
	return ref
}
