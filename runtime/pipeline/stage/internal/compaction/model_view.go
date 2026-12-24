package compaction

import (
	"maps"
	"reflect"
	"slices"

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
		applyFold(&view[i], text)
		view[i].Meta = maps.Clone(view[i].Meta)
		delete(view[i].Meta, types.MetaCompacted)
		if len(view[i].Meta) == 0 {
			view[i].Meta = nil
		}
	}
	return view
}

// Record returns msgs with what res did to ModelView(msgs): without the messages it
// removed, and with the ones it folded whole and marked, so that the ModelView of what
// it returns is res.Messages. It returns res.Messages themselves when marks cannot say
// what res did, as when a strategy wrote messages of its own.
func Record(msgs []types.Message, res *CompactResult) []types.Message {
	kept := slices.Clone(msgs)
	for i := len(kept) - 1; i >= 0; i-- {
		if slices.Contains(res.RemovedIndices, i) {
			kept = slices.Delete(kept, i, i+1)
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
		meta := maps.Clone(kept[i].Meta)
		if meta == nil {
			meta = map[string]any{}
		}
		meta[types.MetaCompacted] = text
		kept[i].Meta = meta
	}
	return kept
}

// sameToModel reports whether the model is sent the same for both messages. It is sent
// the tool result of one that has it, whatever the message's own text.
func sameToModel(a, b types.Message) bool {
	if a.ToolResult != nil && b.ToolResult != nil {
		a.Content, b.Content = "", ""
		a.Parts, b.Parts = nil, nil
	}
	return reflect.DeepEqual(a, b)
}
