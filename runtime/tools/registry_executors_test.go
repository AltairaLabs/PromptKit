package tools

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

// namedExec is an executor reporting a fixed name, told apart by tag.
type namedExec struct{ name, tag string }

func (e *namedExec) Name() string { return e.name }
func (e *namedExec) Execute(context.Context, *ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}

// Executors lists every executor a lookup would find, sorted by name: a
// child's own, then its parent chain's for names it does not register.
func TestRegistry_ExecutorsListsWhatLookupsFind(t *testing.T) {
	parent := NewRegistry()
	parent.RegisterExecutor(&namedExec{name: "local", tag: "parent"})
	parent.RegisterExecutor(&namedExec{name: "host", tag: "parent"})
	child := parent.Child()
	child.RegisterExecutor(&namedExec{name: "local", tag: "child"})

	got := map[string]string{}
	var order []string
	for _, e := range child.Executors() {
		order = append(order, e.Name())
		if n, ok := e.(*namedExec); ok {
			got[e.Name()] = n.tag
		}
	}
	assert.Equal(t, []string{"host", "local", "mock-scripted", "mock-static"}, order)
	assert.Equal(t, map[string]string{"host": "parent", "local": "child"}, got, "the nearest registration wins")
	assert.Nil(t, (*Registry)(nil).Executors())
}
