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
// c.Tools, no name is offered twice, and offering leaves c.Tools and every
// template the views look up unchanged.
func Contract(t T, c capability.Capability, views []capability.SessionView, steps []capability.StepView) {
	t.Helper()
	own, err := c.Tools(capability.CatalogConfig{})
	if err != nil {
		t.Fatalf("%s: Tools: %v", c.Name(), err)
	}
	known := make(map[string]bool, len(own))
	for _, d := range own {
		known[d.Name] = true
	}
	before := snapshot(t, own)

	for i, v := range views {
		checkOffer(t, c.Name(), "view "+strconv.Itoa(i), known, c.Offer(v))
	}
	for i, s := range steps {
		checkOffer(t, c.Name(), "step "+strconv.Itoa(i), known, c.OfferInStep(s))
	}
	if after := snapshot(t, own); after != before {
		t.Errorf("%s: offering changed the templates Tools returned", c.Name())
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

// snapshot serializes ds so a later change to any of them is detectable.
func snapshot(t T, ds []*tools.ToolDescriptor) string {
	t.Helper()
	raw, err := json.Marshal(ds)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	return string(raw)
}
