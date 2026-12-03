package types

import "strings"

// PresentedOutput is a file a tool presented to the person the conversation
// acts for, such as a chart or a report produced in a sandbox. It is a
// reference: PromptKit never holds the file's bytes. The host that stored the
// file issues ID and resolves it when the file is fetched.
//
// A tool declares the outputs it presented with its result
// (tools.ToolExecutionResult.Outputs). They are kept on the tool result
// message (MessageToolResult.Outputs) and out of what is sent to the model,
// which is given a short note naming each one instead (PresentedOutputsNote).
type PresentedOutput struct {
	// ID is the opaque reference the host issued for the file, never the
	// file's bytes. A host issues a reference it resolves, not a URL; an
	// output a remote A2A agent returned at a URI has that URI as its ID
	// (a2a.PresentedOutputs), the only reference the caller has to the file.
	ID string `json:"id" yaml:"id"`
	// Filename is the file's name as the person sees it, such as "chart.png".
	Filename string `json:"filename,omitempty" yaml:"filename,omitempty"`
	// MIMEType is the file's media type, such as "image/png".
	MIMEType string `json:"mime_type,omitempty" yaml:"mime_type,omitempty"`
	// SizeBytes is the file's size in bytes; zero when unknown.
	SizeBytes int64 `json:"size_bytes,omitempty" yaml:"size_bytes,omitempty"`
}

// PresentedOutputsNote is the text the model is given for outputs a tool
// presented, one line per output in order: "Presented chart.png (image/png)".
// An output with no filename is named by its ID, and one with no MIME type has
// no parenthesis. It returns "" for no outputs.
func PresentedOutputsNote(outputs []PresentedOutput) string {
	lines := make([]string, 0, len(outputs))
	for _, o := range outputs {
		name := o.Filename
		if name == "" {
			name = o.ID
		}
		line := "Presented " + name
		if o.MIMEType != "" {
			line += " (" + o.MIMEType + ")"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}
