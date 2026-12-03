package a2a

import "github.com/AltairaLabs/PromptKit/runtime/v2/types"

// Keys of the data part that describes a presented output without a URI, as a
// PromptKit A2A server sends it (server/a2a WithOutputURIResolver).
const (
	outputRefID        = "id"
	outputRefFilename  = "filename"
	outputRefMIMEType  = "mimeType"
	outputRefSizeBytes = "sizeBytes"
)

// PresentedOutputs returns the files a completed task's artifacts hold, in
// order, as outputs presented to the person: what a PromptKit A2A server sends
// for the files its tools presented, and any other agent's file artifacts.
//
//   - A file part with a URI is an output whose ID is the URI, with the
//     part's filename (else the artifact's name) and media type. The URI is
//     the remote agent's only reference to the file, and the one a host
//     fetches it by; an artifact's ID names it only within its task.
//   - A data part that describes an output, {"id","filename","mimeType",
//     "sizeBytes"} with a non-empty string id and no other keys, is an output
//     with that ID: the reference the remote host issued when it sent no URI.
//
// Text parts, inline file bytes (which carry no reference) and any other data
// part are not outputs. The status message is not read: an agent returns
// files as artifacts.
func PresentedOutputs(task *Task) []types.PresentedOutput {
	if task == nil {
		return nil
	}
	var outputs []types.PresentedOutput
	for i := range task.Artifacts {
		artifact := &task.Artifacts[i]
		for j := range artifact.Parts {
			if out, ok := presentedOutput(artifact, &artifact.Parts[j]); ok {
				outputs = append(outputs, out)
			}
		}
	}
	return outputs
}

// presentedOutput is the output part holds, if it is one (PresentedOutputs).
func presentedOutput(artifact *Artifact, part *Part) (types.PresentedOutput, bool) {
	if part.URL != nil && *part.URL != "" {
		name := part.Filename
		if name == "" {
			name = artifact.Name
		}
		return types.PresentedOutput{ID: *part.URL, Filename: name, MIMEType: part.MediaType}, true
	}
	if part.Data != nil {
		return outputReference(part.Data)
	}
	return types.PresentedOutput{}, false
}

// outputReference reads the data part that describes an output. Any key
// other than the four it has, or a value of the wrong type, means the data
// is something else.
func outputReference(data map[string]any) (types.PresentedOutput, bool) {
	var out types.PresentedOutput
	for key, value := range data {
		var ok bool
		switch key {
		case outputRefID:
			out.ID, ok = value.(string)
		case outputRefFilename:
			out.Filename, ok = value.(string)
		case outputRefMIMEType:
			out.MIMEType, ok = value.(string)
		case outputRefSizeBytes:
			out.SizeBytes, ok = sizeBytes(value)
		}
		if !ok {
			return types.PresentedOutput{}, false
		}
	}
	return out, out.ID != ""
}

// sizeBytes reads a size as JSON decodes it (a float64) or as a Go caller
// sets it; a fractional or negative size is not one.
func sizeBytes(value any) (int64, bool) {
	switch n := value.(type) {
	case float64:
		if n < 0 || n != float64(int64(n)) {
			return 0, false
		}
		return int64(n), true
	case int64:
		return n, n >= 0
	case int:
		return int64(n), n >= 0
	}
	return 0, false
}
