package compaction

import (
	"maps"
	"reflect"
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// removed reports whether a compaction took msg out of what the model is sent.
func removed(msg *types.Message) bool {
	gone, _ := msg.Meta[types.MetaCompacted].(bool)
	return gone
}

// ModelView returns msgs as the model is sent them: without the messages Record
// marked removed, and with the folded text of the ones it marked folded. msgs is
// returned as it is when it has neither.
func ModelView(msgs []types.Message) []types.Message {
	if !slices.ContainsFunc(msgs, func(m types.Message) bool { return m.Meta[types.MetaCompacted] != nil }) {
		return msgs
	}
	view := make([]types.Message, 0, len(msgs))
	for i := range msgs {
		if removed(&msgs[i]) {
			continue
		}
		msg := msgs[i]
		if folded, ok := msg.Meta[types.MetaCompacted].(string); ok {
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
	if len(view)-len(res.RemovedIndices) != len(res.Messages) {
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
		if removed(&out[i]) {
			continue
		}
		was := view[inView]
		inView++
		if slices.Contains(res.RemovedIndices, inView-1) {
			mark(i, true)
			continue
		}
		is := res.Messages[inResult]
		inResult++
		if reflect.DeepEqual(was, is) {
			continue
		}
		folded := is.GetContent()
		applyFold(&was, folded)
		if !reflect.DeepEqual(was, is) {
			return nil, false
		}
		mark(i, folded)
	}
	return out, true
}
