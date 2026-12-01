package capabilitytest

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// recorder is a T that records what Contract reports.
type recorder struct{ errors []string }

func (r *recorder) Helper() {}
func (r *recorder) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}
func (r *recorder) Fatalf(format string, args ...any) {
	r.errors = append(r.errors, "fatal: "+fmt.Sprintf(format, args...))
}

// fake offers whatever it is told to, and can mutate the template it is
// offered from.
type fake struct {
	own     []*tools.ToolDescriptor
	offer   []*tools.ToolDescriptor
	mutate  bool
	toolErr error
}

func (f *fake) Name() string { return "fake" }
func (f *fake) Tools(capability.CatalogConfig) ([]*tools.ToolDescriptor, error) {
	return f.own, f.toolErr
}
func (f *fake) Offer(s capability.SessionView) []*tools.ToolDescriptor {
	if f.mutate {
		s.Templates("a").Description += "!"
	}
	return f.offer
}
func (f *fake) OfferInStep(capability.StepView) []*tools.ToolDescriptor { return f.offer }
func (f *fake) Bind(capability.SessionView) ([]tools.Executor, error)   { return nil, nil }

// A view that brings its own catalog has that catalog's templates checked.
func TestContract_ChecksTheViewsOwnTemplates(t *testing.T) {
	override := &tools.ToolDescriptor{Name: "a", Description: "host"}
	r := &recorder{}
	Contract(r, &fake{own: []*tools.ToolDescriptor{{Name: "a"}}, mutate: true},
		[]capability.SessionView{{Templates: TemplatesFrom([]*tools.ToolDescriptor{override})}}, nil)
	assert.Equal(t, []string{"fake: view 0 changed a template it was offered from"}, r.errors)
	assert.Equal(t, "host!", override.Description)
}

func TestContract(t *testing.T) {
	a := &tools.ToolDescriptor{Name: "a"}
	cases := []struct {
		name string
		cap  *fake
		want []string
	}{
		{"keeps the rules", &fake{own: []*tools.ToolDescriptor{a}, offer: []*tools.ToolDescriptor{a}}, nil},
		{"unknown tool", &fake{own: []*tools.ToolDescriptor{a}, offer: []*tools.ToolDescriptor{{Name: "b"}}},
			[]string{`fake: view 0 offered "b", which Tools does not list`,
				`fake: step 0 offered "b", which Tools does not list`}},
		{"offered twice", &fake{own: []*tools.ToolDescriptor{a}, offer: []*tools.ToolDescriptor{a, a}},
			[]string{`fake: view 0 offered "a" twice`, `fake: step 0 offered "a" twice`}},
		{"nil offered", &fake{own: []*tools.ToolDescriptor{a}, offer: []*tools.ToolDescriptor{nil}},
			[]string{"fake: view 0 offered a nil descriptor", "fake: step 0 offered a nil descriptor"}},
		{"mutates templates", &fake{own: []*tools.ToolDescriptor{{Name: "a"}}, mutate: true},
			[]string{"fake: view 0 changed a template it was offered from"}},
		{"tools error", &fake{toolErr: fmt.Errorf("boom")}, []string{"fatal: fake: Tools: boom"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &recorder{}
			Contract(r, tc.cap, []capability.SessionView{{}}, []capability.StepView{{}})
			assert.Equal(t, tc.want, r.errors)
		})
	}
}
