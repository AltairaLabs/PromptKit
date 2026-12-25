package compaction

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/skills"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// folded returns the text the model is sent in place of msg, if compaction folded it.
func folded(msg *types.Message) (text string, ok bool) {
	text, ok = msg.Meta[types.MetaCompacted].(string)
	return text, ok
}

// ModelView returns msgs as the model is sent them: with the folded text, and no mark,
// of the ones Record marked. msgs is returned as it is when none are marked.
func ModelView(msgs []types.Message) []types.Message {
	if !slices.ContainsFunc(msgs, func(m types.Message) bool { _, ok := folded(&m); return ok }) {
		return msgs
	}
	view := slices.Clone(msgs)
	for i := range view {
		text, ok := folded(&view[i])
		if !ok {
			continue
		}
		view[i] = Whole(view[i])
		applyFold(&view[i], text)
	}
	return view
}

// Copy returns msgs for a strategy to compact, which may write to what it is given.
func Copy(msgs []types.Message) []types.Message {
	out := slices.Clone(msgs)
	for i := range out {
		if out[i].ToolResult != nil {
			result := *out[i].ToolResult
			result.Parts = slices.Clone(result.Parts)
			out[i].ToolResult = &result
		}
		out[i].Parts = slices.Clone(out[i].Parts)
	}
	return out
}

// Record returns msgs with what res did to ModelView(msgs): without the messages it
// removed, and with the ones it folded whole and marked, so that the ModelView of what
// it returns is res.Messages. Of msgs from keep on, a folded one is just the folded one.
// It returns res.Messages themselves when marks cannot say
// what res did, as when a strategy wrote messages of its own.
func Record(msgs []types.Message, res *CompactResult, keep int) []types.Message {
	kept := slices.Clone(msgs)
	for i := len(kept) - 1; i >= 0; i-- {
		if slices.Contains(res.RemovedIndices, i) {
			kept = slices.Delete(kept, i, i+1)
			if i < keep {
				keep--
			}
		}
	}
	if len(kept) != len(res.Messages) {
		return res.Messages
	}
	view := ModelView(kept)
	for i := range kept {
		was, is := view[i], res.Messages[i]
		if sameToModel(was, is) {
			continue
		}
		text := is.GetContent()
		applyFold(&was, text)
		if !sameToModel(was, is) {
			return res.Messages
		}
		if i >= keep {
			kept[i] = is
			continue
		}
		kept[i].Meta = withFold(kept[i].Meta, text)
	}
	return kept
}

// RecordFolds is Record for a compaction that may only fold, and only the messages before
// end: what else it folded is left as it was. It returns how many it folded, and msgs as
// they are when it did anything more.
func RecordFolds(msgs []types.Message, res *CompactResult, end int) (marked []types.Message, count int) {
	if len(res.RemovedIndices) > 0 || len(res.Messages) != len(msgs) {
		return msgs, 0
	}
	view := ModelView(msgs)
	folds := CompactResult{Messages: slices.Concat(res.Messages[:end], view[end:])}
	marked = Record(msgs, &folds, end)
	for i := range marked {
		if !reflect.DeepEqual(Whole(marked[i]), Whole(msgs[i])) {
			return msgs, 0
		}
		if marked[i].ModelContent() != msgs[i].ModelContent() {
			count++
		}
	}
	return marked, count
}

// Whole returns msg without the mark of what the model is sent in its place.
func Whole(msg types.Message) types.Message {
	if _, ok := folded(&msg); ok {
		msg.Meta = maps.Clone(msg.Meta)
		delete(msg.Meta, types.MetaCompacted)
	}
	if len(msg.Meta) == 0 {
		msg.Meta = nil
	}
	return msg
}

// withFold returns a copy of meta marked with the text the model is sent.
func withFold(meta map[string]any, text string) map[string]any {
	marked := map[string]any{types.MetaCompacted: text}
	for k, v := range meta {
		if k != types.MetaCompacted {
			marked[k] = v
		}
	}
	return marked
}

// sameToModel reports whether the model is sent the same for both messages.
func sameToModel(a, b types.Message) bool { return reflect.DeepEqual(asSent(a), asSent(b)) }

// asSent returns msg with its text in one place. The model is sent the tool result of a
// message that has one, whatever the message's own text, and text is the same to it in
// Content as in Parts.
func asSent(msg types.Message) types.Message {
	switch isMedia := func(p types.ContentPart) bool { return p.Type != types.ContentTypeText }; {
	case msg.ToolResult != nil:
		msg.Content, msg.Parts = "", nil
	case !slices.ContainsFunc(msg.Parts, isMedia):
		msg.Content, msg.Parts = msg.GetContent(), nil
	}
	return msg
}

// KeepEdits returns msgs with the changes made to sent, their ModelView, since: a hook
// may rewrite a request's messages, to redact them for one. A folded message that was
// changed is left folded, as the change cannot be made to the whole one. msgs is not written
// to: when nothing is folded it is what was sent, which a provider or a hook may still read.
func KeepEdits(msgs, sent []types.Message) []types.Message {
	if len(msgs) != len(sent) {
		return msgs
	}
	was := ModelView(msgs)
	msgs = slices.Clone(msgs)
	for i := range msgs {
		text, ok := folded(&msgs[i])
		is := sent[i]
		is.Meta = was[i].Meta
		if ok && sameToModel(was[i], is) {
			msgs[i].Meta = withFold(sent[i].Meta, text)
			continue
		}
		msgs[i] = sent[i]
	}
	return msgs
}

// Shortened returns the tool results of msgs that Record marked, whole, each with the call
// it answers. It leaves out those of tools.ResultSearchToolName, which repeat others, a
// skill's instructions, which may have been revoked, one that a later call repeats
// (CollapsePairs), as it is out of date, and what is kept from the model
// (types.MetaExcludedFromModel).
func Shortened(msgs []types.Message) []tools.ShortenedResult {
	var out []tools.ShortenedResult
	args := map[string]json.RawMessage{} // by call id, of the latest call that has it
	for i := range msgs {
		for _, call := range msgs[i].ToolCalls {
			args[call.ID] = call.Args
		}
		result := msgs[i].ToolResult
		excluded, _ := msgs[i].Meta[types.MetaExcludedFromModel].(bool)
		if text, ok := folded(&msgs[i]); ok && !excluded && result != nil && !strings.Contains(text, supersededMark) &&
			result.Name != tools.ResultSearchToolName && result.Name != skills.SkillActivateTool {
			out = append(out, tools.ShortenedResult{Tool: result.Name, Args: args[result.ID], Text: msgs[i].GetContent()})
		}
	}
	return out
}
