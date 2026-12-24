package stage

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tokenizer"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// lengthCounter counts a text's bytes, and knows nothing of media.
type lengthCounter struct{}

func (lengthCounter) CountTokens(text string) int { return len(text) }
func (lengthCounter) CountMultiple(texts []string) (n int) {
	for _, t := range texts {
		n += len(t)
	}
	return n
}

// A token budget counts what an image or a recording takes, not only text.
func TestContextBuilder_CountsMedia(t *testing.T) {
	seconds := 10
	msgs := []types.Message{{Role: "user", Parts: []types.ContentPart{types.NewTextPart("listen"), {Type: types.ContentTypeAudio,
		Media: &types.MediaContent{MIMEType: "audio/mpeg", Duration: &seconds}}}}}
	for want, counter := range map[int]tokenizer.TokenCounter{320 + tokenizer.CountTokens("listen"): nil, len("listen"): lengthCounter{}} {
		s := NewContextBuilderStage(&ContextBuilderPolicy{TokenBudget: 1000, TokenCounter: counter})
		assert.Equal(t, want, s.countMessagesTokens(msgs))
	}
}

// What is over the budget because of a document is brought under it.
func TestContextBuilder_DropsADocumentOverBudget(t *testing.T) {
	document := types.NewDocumentPartFromData(base64.StdEncoding.EncodeToString(
		[]byte("%PDF-1.4 "+strings.Repeat("/Type /Page ", 20))), "application/pdf")
	msgs := []types.Message{
		{Role: "user", Parts: []types.ContentPart{types.NewTextPart("read this"), document}},
		{Role: "assistant", Content: "Done."},
		{Role: "user", Content: "thanks"},
	}
	s := NewContextBuilderStage(&ContextBuilderPolicy{TokenBudget: 8000, Strategy: TruncateOldest})
	kept, err := s.truncateMessages(t.Context(), msgs, 8000)
	require.NoError(t, err)
	assert.Equal(t, msgs[2:], kept)
}
