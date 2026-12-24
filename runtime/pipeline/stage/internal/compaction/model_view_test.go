package compaction

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

func viewMessages() []types.Message {
	call := types.Message{Role: "assistant", ToolCalls: []types.MessageToolCall{{ID: "1", Name: "read"}}}
	image := types.NewToolResultMessage(types.MessageToolResult{ID: "2", Name: "shot", Parts: []types.ContentPart{
		types.NewTextPart("a picture"), types.NewImagePartFromData("aGk=", "image/png", nil)}})
	return []types.Message{
		{Role: "user", Content: "go", Meta: map[string]any{"mine": 1}},
		call,
		types.NewToolResultMessage(types.NewTextToolResult("1", "read", "a long result")),
		image,
		{Role: "user", Content: "next"},
	}
}

// foldAt is a compaction of view that folds the messages at fold and removes the ones at
// remove, as Compact would.
func foldAt(view []types.Message, fold map[int]string, remove ...int) *CompactResult {
	res := &CompactResult{RemovedIndices: remove}
	gone := map[int]bool{}
	for _, i := range remove {
		gone[i] = true
	}
	for i, msg := range view {
		if text, ok := fold[i]; ok {
			applyFold(&msg, text)
		}
		if !gone[i] {
			res.Messages = append(res.Messages, msg)
		}
	}
	return res
}

// Whatever compactions did, one after another, the marked messages are whole and their
// view is what the last one returned, also once they were saved as JSON.
func TestRecord_ViewIsTheCompaction(t *testing.T) {
	want := viewMessages()
	msgs := viewMessages()
	for _, step := range []struct {
		fold   map[int]string
		remove []int
	}{
		{fold: map[int]string{2: "[read]"}},
		{},
		{remove: []int{1}},
		{fold: map[int]string{2: ""}, remove: []int{0}}, // the image, now that the call is gone
		{fold: map[int]string{0: "[read again]"}},
	} {
		res := foldAt(ModelView(msgs), step.fold, step.remove...)
		marked, ok := Record(msgs, res)
		require.True(t, ok)
		assert.Equal(t, withoutMark(res.Messages), withoutMark(ModelView(marked)))
		assert.Equal(t, want, withoutMark(marked), "the messages are whole")

		saved, err := json.Marshal(marked)
		require.NoError(t, err)
		var loaded []types.Message
		require.NoError(t, json.Unmarshal(saved, &loaded))
		texts := func(m []types.Message) (out []string) {
			for i := range m {
				out = append(out, m[i].Role+m[i].GetContent())
			}
			return out
		}
		assert.Equal(t, texts(res.Messages), texts(ModelView(loaded)))
		msgs = marked
	}
}

// Marks cannot say what these did, so the caller is told to take their messages.
func TestRecord_NotWhenMessagesWereRewritten(t *testing.T) {
	msgs := viewMessages()
	other := viewMessages()
	other[4].Role = "system"
	fewer := &CompactResult{Messages: viewMessages()[1:]} // does not report the removal
	for name, res := range map[string]*CompactResult{"rewritten": {Messages: other}, "unreported": fewer, "added to": {Messages: append(viewMessages(), msgs[0])},
		"wrong position": {Messages: viewMessages()[:4], RemovedIndices: []int{5}}, "negative position": {Messages: viewMessages()[:4], RemovedIndices: []int{-1}},
		"repeated position": {Messages: viewMessages()[:3], RemovedIndices: []int{3, 3}}} {
		_, ok := Record(msgs, res)
		assert.False(t, ok, name)
	}
	assert.Equal(t, viewMessages(), msgs, "the messages given are left alone")
}

// A strategy may replace only what the model reads of a tool result: its parts.
func TestRecord_FoldOfPartsOnly(t *testing.T) {
	msgs := viewMessages()
	res := &CompactResult{Messages: viewMessages()}
	result := *res.Messages[2].ToolResult
	result.Parts = []types.ContentPart{types.NewTextPart("[folded]")}
	res.Messages[2].ToolResult = &result
	marked, ok := Record(msgs, res)
	require.True(t, ok)
	assert.Equal(t, "a long result", marked[2].GetContent())
	assert.Equal(t, "[folded]", ModelView(marked)[2].GetContent())
}

// What the model is sent has no mark, so nothing applies it a second time over what a
// strategy wrote since.
func TestModelView_HasNoMarks(t *testing.T) {
	msgs := viewMessages()
	marked, ok := Record(msgs, foldAt(msgs, map[int]string{0: "[go]", 2: "[read]"}))
	require.True(t, ok)
	view := ModelView(marked)
	assert.Equal(t, map[string]any{"mine": 1}, view[0].Meta)
	assert.Nil(t, view[2].Meta)
}

func withoutMark(msgs []types.Message) []types.Message {
	out := append([]types.Message(nil), msgs...)
	for i := range out {
		if _, marked := out[i].Meta[types.MetaCompacted]; !marked {
			continue
		}
		meta := map[string]any{}
		for k, v := range out[i].Meta {
			if k != types.MetaCompacted {
				meta[k] = v
			}
		}
		if out[i].Meta = meta; len(meta) == 0 {
			out[i].Meta = nil
		}
	}
	return out
}
