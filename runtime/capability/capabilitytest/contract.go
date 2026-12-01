// Package capabilitytest checks that a capability.Capability keeps the rules
// every capability shares, so each capability's own tests need assert only
// what it offers.
package capabilitytest

import (
	"encoding/json"
	"strconv"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// T is the part of *testing.T Contract reports through.
type T interface {
	Helper()
	Errorf(format string, args ...any)
	Fatalf(format string, args ...any)
}

// Contract asserts, for every view and step: each offered tool is named in
// c.Tools, no name is offered twice, and offering leaves every template the
// view's Templates returns unchanged. A view or step with no Templates is
// given one backed by c.Tools, so the templates Offer starts from are the
// ones checked.
func Contract(t T, c capability.Capability, views []capability.SessionView, steps []capability.StepView) {
	t.Helper()
	own, err := c.Tools(capability.CatalogConfig{})
	if err != nil {
		t.Fatalf("%s: Tools: %v", c.Name(), err)
		return
	}
	known := make(map[string]bool, len(own))
	names := make([]string, 0, len(own))
	for _, d := range own {
		known[d.Name] = true
		names = append(names, d.Name)
	}
	for i, v := range views {
		if v.Templates == nil {
			v.Templates = TemplatesFrom(own)
		}
		where := "view " + strconv.Itoa(i)
		before := snapshot(t, v.Templates, names)
		checkOffer(t, c.Name(), where, known, c.Offer(v))
		checkUnchanged(t, c.Name(), where, before, snapshot(t, v.Templates, names))
	}
	for i, s := range steps {
		if s.Templates == nil {
			s.Templates = TemplatesFrom(own)
		}
		where := "step " + strconv.Itoa(i)
		before := snapshot(t, s.Templates, names)
		checkOffer(t, c.Name(), where, known, c.OfferInStep(s))
		checkUnchanged(t, c.Name(), where, before, snapshot(t, s.Templates, names))
	}
}

// TemplatesFrom returns a capability.Templates that looks names up in ds,
// returning ds's own descriptors, so a change Offer makes to one shows.
func TemplatesFrom(ds []*tools.ToolDescriptor) capability.Templates {
	byName := make(map[string]*tools.ToolDescriptor, len(ds))
	for _, d := range ds {
		byName[d.Name] = d
	}
	return func(name string) *tools.ToolDescriptor { return byName[name] }
}

// checkUnchanged reports a template Offer changed.
func checkUnchanged(t T, capName, where, before, after string) {
	t.Helper()
	if before != after {
		t.Errorf("%s: %s changed a template it was offered from", capName, where)
	}
}

// checkOffer asserts that every offered tool is non-nil, named in known, and
// offered once.
func checkOffer(t T, capName, where string, known map[string]bool, offered []*tools.ToolDescriptor) {
	t.Helper()
	seen := map[string]bool{}
	for _, d := range offered {
		if d == nil {
			t.Errorf("%s: %s offered a nil descriptor", capName, where)
			continue
		}
		if !known[d.Name] {
			t.Errorf("%s: %s offered %q, which Tools does not list", capName, where, d.Name)
		}
		if seen[d.Name] {
			t.Errorf("%s: %s offered %q twice", capName, where, d.Name)
		}
		seen[d.Name] = true
	}
}

// snapshot serializes the templates names resolve to, so a later change to
// any of them is detectable.
func snapshot(t T, templates capability.Templates, names []string) string {
	t.Helper()
	ds := make([]*tools.ToolDescriptor, 0, len(names))
	for _, name := range names {
		ds = append(ds, templates(name))
	}
	raw, err := json.Marshal(ds)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	return string(raw)
}
