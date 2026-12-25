package provider

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
)

func TestChooseBlockedText_MessageTemplate(t *testing.T) {
	vars := map[string]string{"name": "Ana", "nested": "{{name}}", "empty": "", "reason": "mine"}
	for template, want := range map[string]string{
		"":                          "message",
		"No {{name}}, {{name}}.":    "No Ana, Ana.",
		"{{validator_id}}":          "v1",
		"{{reason}}":                "said {{name}}",
		"{{nested}}":                "{{name}}",
		"[{{empty}}]":               "[]",
		" {{empty}}":                "message",
		"{{name}} and {{nobody}}":   "message",
		"no placeholder { {name} }": "no placeholder { {name} }",
	} {
		d := hooks.Enforced("said {{name}}", map[string]any{
			hooks.MetadataKeyValidatorDeclaration: &packspec.Validator{ID: "v1"}})
		d.MessageTemplate = template
		given := d.Metadata
		f := BlockedFiring{Decision: &d, Text: "message", Variables: vars}
		assert.Equal(t, want, ChooseBlockedText(context.Background(), nil, 0, f), template)
		if want == "message" {
			assert.NotContains(t, d.Metadata, BlockedMessageDetail)
		} else {
			assert.Equal(t, want, d.Metadata[BlockedMessageDetail])
		}
		assert.Len(t, given, 1, "the hook's own map is left alone")

		// The host is given the text, and has the last word.
		seen := ""
		host := func(_ context.Context, b BlockedMessage) string { seen = b.Text; return "host" }
		assert.Equal(t, "host", ChooseBlockedText(context.Background(), host, 0, f))
		assert.Equal(t, want, seen)
		assert.Equal(t, "host", d.Metadata[BlockedMessageDetail])
	}
}

// A hook that names no validator and gives no reason has neither to show.
func TestChooseBlockedText_MessageTemplateWithoutData(t *testing.T) {
	for _, template := range []string{"{{reason}}", "{{validator_id}}"} {
		d := hooks.Enforced("", nil)
		d.MessageTemplate = template
		assert.Equal(t, "message", ChooseBlockedText(context.Background(), nil, 0, BlockedFiring{Decision: &d, Text: "message"}))
	}
}
