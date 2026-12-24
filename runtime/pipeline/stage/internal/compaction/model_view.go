package compaction

import (
	"maps"
	"reflect"
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Removed reports whether a compaction took msg out of what the model is sent.
func Removed(msg *types.Message) bool {
	gone, _ := msg.Meta[types.MetaCompacted].(bool)
	return gone
}

// Whole returns msg without the mark of what the model is sent in its place.
func Whole(msg types.Message) types.Message {
	if msg.Meta[types.MetaCompacted] == nil {
		return msg
	}
	msg.Meta = maps.Clone(msg.Meta)
	delete(msg.Meta, types.MetaCompacted)
	if len(msg.Meta) == 0 {
		msg.Meta = nil
	}
	return msg
}

// ModelView returns msgs as the model is sent them: without the messages Record
// marked removed, and with the folded text of the ones it marked folded. msgs is
// returned as it is when it has neither. What it returns has no marks.
func ModelView(msgs []types.Message) []types.Message {
	if !slices.ContainsFunc(msgs, func(m types.Message) bool { return m.Meta[types.MetaCompacted] != nil }) {
		return msgs
	}
	view := make([]types.Message, 0, len(msgs))
	for i := range msgs {
		if Removed(&msgs[i]) {
			continue
		}
		msg := Whole(msgs[i])
		if folded, ok := msgs[i].Meta[types.MetaCompacted].(string); ok {
			applyFold(&msg, folded)
		}
		view = append(view, msg)
	}
	return view
}

// Record returns msgs, whole, with what res did to ModelView(msgs) marked on them, so
// that their ModelView is res.Messages. It reports false when marks cannot say what
// res did: a strategy wrote messages of its own, or did not report which it removed.
func Record(msgs []types.Message, res *CompactResult) ([]types.Message, bool) {
	view := ModelView(msgs)
	gone, ok := removedFrom(len(view), res)
	if !ok {
		return nil, false
	}
	out := slices.Clone(msgs)
	mark := func(i int, value any) {
		meta := maps.Clone(out[i].Meta)
		if meta == nil {
			meta = map[string]any{}
		}
		meta[types.MetaCompacted] = value
		out[i].Meta = meta
	}
	inView, inResult := 0, 0
	for i := range out {
		if Removed(&out[i]) {
			continue
		}
		was := view[inView]
		inView++
		if gone[inView-1] {
			mark(i, true)
			continue
		}
		is := res.Messages[inResult]
		inResult++
		if sameToModel(was, is) {
			continue
		}
		folded := is.GetContent()
		applyFold(&was, folded)
		if !sameToModel(was, is) {
			return nil, false
		}
		mark(i, folded)
	}
	return out, true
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

// removedFrom returns the positions res removed from the n messages it was given, and
// false when they do not account for the messages it returned.
func removedFrom(n int, res *CompactResult) (map[int]bool, bool) {
	gone := make(map[int]bool, len(res.RemovedIndices))
	for _, i := range res.RemovedIndices {
		if i < 0 || i >= n {
			return nil, false
		}
		gone[i] = true
	}
	return gone, len(gone) == len(res.RemovedIndices) && n-len(gone) == len(res.Messages)
}
