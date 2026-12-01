package capability

import (
	"encoding/json"
	"slices"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// Template returns the descriptor named name: t's when t is non-nil and holds
// it, otherwise the one in own, otherwise nil.
func Template(t Templates, own []*tools.ToolDescriptor, name string) *tools.ToolDescriptor {
	if t != nil {
		if d := t(name); d != nil {
			return d
		}
	}
	for _, d := range own {
		if d != nil && d.Name == name {
			return d
		}
	}
	return nil
}

// Named returns the templates named in names, in names' order, skipping names
// neither t nor own holds and names already returned.
func Named(t Templates, own []*tools.ToolDescriptor, names []string) []*tools.ToolDescriptor {
	var out []*tools.ToolDescriptor
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		if d := Template(t, own, name); d != nil {
			out = append(out, d)
		}
	}
	return out
}

// Names returns the names of ds, in order, skipping nil entries.
func Names(ds []*tools.ToolDescriptor) []string {
	out := make([]string, 0, len(ds))
	for _, d := range ds {
		if d != nil {
			out = append(out, d.Name)
		}
	}
	return out
}

// unnarrowable records the tool/property pairs already logged as having no
// enum to narrow, so each is logged once per process.
var unnarrowable sync.Map

// NarrowEnum returns a copy of d whose input-schema property prop has its enum
// restricted to the values in keep that it already lists, in keep's order.
// It returns nil when none of keep is listed: the tool has nothing left to
// offer.
//
// A schema in which prop has no enum (a host override that replaced the
// schema), or that has no prop at all, is returned as the host wrote it, on a
// copy, and logged once: there is nothing to narrow, and Offer never adds
// constraints a host removed.
//
// d is never modified, and every other field of the copy, override fields
// included, is d's.
func NarrowEnum(d *tools.ToolDescriptor, prop string, keep []string) *tools.ToolDescriptor {
	if d == nil {
		return nil
	}
	out := *d
	var schema map[string]any
	if err := json.Unmarshal(d.InputSchema, &schema); err != nil {
		logUnnarrowable(d.Name, prop)
		return &out
	}
	props, _ := schema["properties"].(map[string]any)
	field, _ := props[prop].(map[string]any)
	enum, hasEnum := field["enum"].([]any)
	if !hasEnum {
		logUnnarrowable(d.Name, prop)
		return &out
	}
	narrowed := make([]any, 0, len(keep))
	for _, k := range keep {
		if slices.Contains(enum, any(k)) && !slices.Contains(narrowed, any(k)) {
			narrowed = append(narrowed, k)
		}
	}
	if len(narrowed) == 0 {
		return nil
	}
	field["enum"] = narrowed
	raw, err := json.Marshal(schema)
	if err != nil {
		return &out
	}
	out.InputSchema = raw
	return &out
}

// logUnnarrowable logs, once per tool and property, that a schema had no enum
// to narrow.
func logUnnarrowable(tool, prop string) {
	if _, seen := unnarrowable.LoadOrStore(tool+"\x00"+prop, true); seen {
		return
	}
	logger.Warn("capability: tool schema has no enum to narrow; offering it as written",
		"tool", tool, "property", prop)
}
