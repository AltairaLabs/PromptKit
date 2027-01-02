package openai

import "strings"

// The tag Bedrock puts a gpt-oss model's reasoning in, at the head of the reply's text.
const (
	bedrockReasoningOpen  = "<reasoning>"
	bedrockReasoningClose = "</reasoning>"
)

// splitReasoning separates what the model thought from what it replied, in the text of a
// reply from Bedrock. Anywhere else the tag is the model's own text. A reply cut off while
// the model was thinking is all reasoning.
func (p *Provider) splitReasoning(content string) (reasoning, reply string) {
	if !p.isBedrock() {
		return "", content
	}
	var thoughts []string
	for {
		rest, tagged := strings.CutPrefix(strings.TrimLeft(content, " \r\n\t"), bedrockReasoningOpen)
		if !tagged {
			return strings.Join(thoughts, "\n"), content
		}
		var thought string
		if thought, content, _ = strings.Cut(rest, bedrockReasoningClose); thought != "" {
			thoughts = append(thoughts, thought)
		}
	}
}
