package compaction

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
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

// Whatever compactions did, one after another, the messages they left are whole and their
// view is what the last one returned, also once they were saved as JSON.
func TestRecord_ViewIsTheCompaction(t *testing.T) {
	whole := viewMessages()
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
		given := slices.Clone(msgs)
		res := foldAt(ModelView(msgs), step.fold, step.remove...)
		msgs = Record(msgs, res, len(msgs))
		assert.Equal(t, res.Messages, ModelView(msgs))
		for _, i := range step.remove {
			whole = slices.Delete(whole, i, i+1)
		}
		assert.Equal(t, whole, withoutMark(msgs), "what is left is whole")
		assert.Len(t, given, len(msgs)+len(step.remove))

		saved, err := json.Marshal(msgs)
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
	}
}

// Marks cannot say what these did, so the messages are the ones the strategy returned.
func TestRecord_MessagesOfTheStrategysOwn(t *testing.T) {
	rewritten := viewMessages()
	rewritten[4].Role = "system"
	for name, res := range map[string]*CompactResult{
		"rewritten":         {Messages: rewritten},
		"unreported":        {Messages: viewMessages()[1:]},
		"added to":          {Messages: append(viewMessages(), viewMessages()[0])},
		"wrong position":    {Messages: viewMessages()[:4], RemovedIndices: []int{5}},
		"negative position": {Messages: viewMessages()[:4], RemovedIndices: []int{-1}},
		"repeated position": {Messages: viewMessages()[:3], RemovedIndices: []int{3, 3}},
	} {
		msgs := viewMessages()
		assert.Equal(t, res.Messages, Record(msgs, res, len(msgs)), name)
		assert.Equal(t, viewMessages(), msgs, "the messages given are left alone")
	}
}

// A strategy may replace only what the model reads of a tool result: its parts.
func TestRecord_FoldOfPartsOnly(t *testing.T) {
	msgs := viewMessages()
	res := &CompactResult{Messages: viewMessages()}
	result := *res.Messages[2].ToolResult
	result.Parts = []types.ContentPart{types.NewTextPart("[folded]")}
	res.Messages[2].ToolResult = &result
	marked := Record(msgs, res, len(msgs))
	assert.Equal(t, "a long result", marked[2].GetContent())
	assert.Equal(t, "[folded]", ModelView(marked)[2].GetContent())
}

// A user message sent with Send has its text in a part, and may be shortened there.
func TestRecord_FoldOfUserText(t *testing.T) {
	msgs := viewMessages()
	msgs[0] = types.Message{Role: "user", Parts: []types.ContentPart{types.NewTextPart("a long question")}}
	res := foldAt(msgs, map[int]string{2: "[read]"})
	res.Messages[0].Parts = []types.ContentPart{types.NewTextPart("a question")}
	marked := Record(msgs, res, len(msgs))
	view := ModelView(marked)
	assert.Equal(t, "a long question", marked[0].GetContent())
	assert.Equal(t, "a long result", marked[2].GetContent())
	assert.Equal(t, "a question", view[0].GetContent())
	assert.Equal(t, "[read]", view[2].GetContent())
}

// Messages from keep on are not kept whole, wherever the ones before them were removed.
func TestRecord_Keep(t *testing.T) {
	msgs := viewMessages()
	got := Record(msgs, foldAt(msgs, map[int]string{2: "[read]", 3: "[shot]"}, 0), 3)
	want := []types.Message{msgs[1], msgs[2], msgs[3], msgs[4]}
	want[1].Meta = map[string]any{types.MetaCompacted: "[read]"}
	applyFold(&want[2], "[shot]")
	assert.Equal(t, want, got)
}

// A strategy may write to what it is given: none of it is the turn's own.
func TestCopy(t *testing.T) {
	msgs := viewMessages()
	given := Copy(msgs)
	require.Equal(t, msgs, given)
	given[0].Content = "changed"
	given[2].ToolResult.Parts[0] = types.NewTextPart("changed")
	given[3].ToolResult.Name = "changed"
	assert.Equal(t, viewMessages(), msgs)
}

// What a hook changed in the messages that were sent is kept. A folded one it changed
// stays folded, and one it left alone stays whole.
func TestKeepEdits(t *testing.T) {
	msgs := viewMessages()
	msgs = Record(msgs, foldAt(msgs, map[int]string{2: "[read secret]", 3: "[shot]"}), len(msgs))
	sent := ModelView(msgs)
	sent[0].Content = "go ****"
	applyFold(&sent[2], "[read ****]")
	sent[3].Meta = map[string]any{"checked": true}
	got := KeepEdits(msgs, sent)
	assert.Equal(t, map[string]any{"checked": true, types.MetaCompacted: "[shot]"}, got[3].Meta)
	texts := func(m []types.Message) (out []string) {
		for i := range m {
			out = append(out, m[i].GetContent())
		}
		return out
	}
	assert.Equal(t, []string{"go ****", "", "[read ****]", "a picture", "next"}, texts(got))
	assert.Equal(t, []string{"go ****", "", "[read ****]", "[shot]", "next"}, texts(ModelView(got)))
}

// Folds only, and only before end.
func TestRecordFolds(t *testing.T) {
	msgs := viewMessages()
	msgs[2].Meta = map[string]any{} // as a store may load it
	got, count := RecordFolds(msgs, foldAt(msgs, map[int]string{2: "[read]", 3: "[shot]"}), 3)
	assert.Equal(t, 1, count)
	assert.Equal(t, viewMessages(), withoutMark(got))
	view := ModelView(got)
	assert.Equal(t, "[read]", view[2].GetContent())
	assert.Equal(t, "a picture", view[3].GetContent())

	rewritten := foldAt(msgs, map[int]string{2: "[read]"})
	rewritten.Messages[0].Role = "system"
	for name, res := range map[string]*CompactResult{
		"rewrote": rewritten, "removed": foldAt(msgs, nil, 0), "unreported": {Messages: msgs[1:]}, "folded only the rest": foldAt(msgs, map[int]string{3: "[shot]"}),
	} {
		got, count := RecordFolds(msgs, res, 3)
		assert.Equal(t, msgs, got, name)
		assert.Zero(t, count, name)
	}
}

// What the model is sent has no mark, so nothing applies it a second time over what a
// strategy wrote since.
func TestModelView_HasNoMarks(t *testing.T) {
	msgs := viewMessages()
	marked := Record(msgs, foldAt(msgs, map[int]string{0: "[go]", 2: "[read]"}), len(msgs))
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

// Each shortened result comes with the call it answers, also when a call id is used again.
func TestShortened(t *testing.T) {
	msgs := []types.Message{}
	for i, tool := range []string{"read", "read", tools.ResultSearchToolName, "read"} {
		result := types.NewToolResultMessage(types.NewTextToolResult("1", tool, fmt.Sprintf("page %d", i)))
		if i != 1 {
			result.Meta = map[string]any{types.MetaCompacted: "[folded]"}
		}
		msgs = append(msgs, types.Message{Role: "assistant", ToolCalls: []types.MessageToolCall{
			{ID: "1", Name: tool, Args: json.RawMessage(fmt.Sprintf(`{"n":%d}`, i))}}}, result)
	}
	for _, kept := range []types.Message{
		types.NewToolResultMessage(types.NewTextToolResult("2", "skill__activate", "instructions")),
		types.NewToolResultMessage(types.NewTextToolResult("3", "read", "kept from the model")),
	} {
		kept.Meta = map[string]any{types.MetaCompacted: "[folded]", types.MetaExcludedFromModel: kept.ToolResult.ID == "3"}
		msgs = append(msgs, kept)
	}
	stale := types.NewToolResultMessage(types.NewTextToolResult("4", "read", "balance: 100"))
	folded, _ := CollapsePairs().Fold(&stale, 0, &CompactionContext{Messages: []types.Message{stale}})
	stale.Meta = map[string]any{types.MetaCompacted: folded}
	msgs = append(msgs, stale)
	assert.Equal(t, []tools.ShortenedResult{
		{Tool: "read", Args: json.RawMessage(`{"n":0}`), Text: "page 0"},
		{Tool: "read", Args: json.RawMessage(`{"n":3}`), Text: "page 3"},
	}, Shortened(msgs))
}

// The provider, or a hook, may still hold what it was sent, so that is not written to: when
// nothing is folded, it is the conversation itself.
func TestKeepEdits_LeavesWhatWasSent(t *testing.T) {
	msgs := []types.Message{{Role: "user", Content: "one"}, {Role: "user", Content: "two"}}
	sent := ModelView(msgs)
	held := &sent[0]
	require.Same(t, &msgs[0], held)

	edited := slices.Clone(sent)
	edited[0].Content = "redacted"
	got := KeepEdits(msgs, edited)
	assert.Equal(t, []string{"redacted", "two"}, []string{got[0].Content, got[1].Content})
	assert.Equal(t, "one", held.Content)
}
