package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestExecutorNameFor(t *testing.T) {
	withClient := func(name string) bool { return name == "client" }
	none := func(string) bool { return false }
	cases := []struct {
		name string
		tool ToolDescriptor
		has  func(string) bool
		want string
	}{
		{"empty mode is static mock", ToolDescriptor{}, none, "mock-static"},
		{"mock with template is scripted mock", ToolDescriptor{Mode: "mock", MockTemplate: "{{.x}}"}, none, "mock-scripted"},
		{"mock with template file is scripted mock", ToolDescriptor{Mode: "mock", MockTemplateFile: "t.tmpl"}, none, "mock-scripted"},
		{"live is http", ToolDescriptor{Mode: "live"}, none, "http"},
		{"mcp is mcp", ToolDescriptor{Mode: "mcp"}, none, "mcp"},
		{"local is local", ToolDescriptor{Mode: "local"}, none, "local"},
		{"custom mode is its own name", ToolDescriptor{Mode: "workflow-transition"}, none, "workflow-transition"},
		{"client with a client executor", ToolDescriptor{Mode: "client"}, withClient, "client"},
		{"client without one falls back to static mock", ToolDescriptor{Mode: "client"}, none, "mock-static"},
		{"client without one and a template", ToolDescriptor{Mode: "client", MockTemplate: "x"}, nil, "mock-scripted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ExecutorNameFor(&tc.tool, tc.has))
		})
	}
}
