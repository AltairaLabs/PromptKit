package template

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A literal value goes in as it is: what looks like a placeholder in it is neither
// filled nor missed. It wins over a variable of its name, and is found through one.
func TestRenderDetailedLiteral(t *testing.T) {
	vars := map[string]string{"secret": "s3cret", "text": "from vars", "rules": "Rules: {{text}}", "other": "o"}
	got, err := NewRenderer().RenderDetailedLiteral("[{{text}}] [{{note}}] {{rules}} {{secret}}", vars,
		map[string]string{"text": "{{secret}} {{nothing}}", "note": "{{text}}"})
	require.NoError(t, err)
	assert.Equal(t, "[{{secret}} {{nothing}}] [{{text}}] Rules: {{secret}} {{nothing}} s3cret", got.Text)
	assert.Equal(t, map[string]string{"text": "{{secret}} {{nothing}}", "note": "{{text}}", "secret": "s3cret",
		"rules": "Rules: {{text}}"}, got.UsedVars)
	assert.Equal(t, []string{"other"}, got.UnusedVars)
	assert.Equal(t, "from vars", vars["text"], "the caller's variables are left as they were")

	_, err = NewRenderer().RenderDetailedLiteral("{{text}} {{nothing}}", nil, map[string]string{"text": "a"})
	assert.ErrorContains(t, err, "unresolved template placeholders: [{{nothing}}]")
}

// A literal value can choose which variable a placeholder names, where the template
// builds the name from it. It cannot name one anywhere else, or one there is not.
func TestRenderDetailedLiteral_InAName(t *testing.T) {
	vars := map[string]string{"persona_us": "Howdy, {{who}}", "secret": "s3cret", "who": "you", "lang": "en",
		"in_us_en": "both", "nested": "{{persona_{{region}}}}!"}
	render := func(template, region string) (string, error) {
		got, err := NewRenderer().RenderDetailedLiteral(template, vars, map[string]string{"region": region})
		if err != nil {
			return "", err
		}
		return got.Text, nil
	}
	for template, want := range map[string]string{
		"{{persona_{{region}}}} {{region}}": "Howdy, you us",
		"{{in_{{region}}_{{lang}}}}":        "both",
		"{{nested}}":                        "Howdy, you!",
	} {
		got, err := render(template, "us")
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	for _, region := range []string{"uk", "us}} {{secret", "{{secret}}"} {
		_, err := render("{{persona_{{region}}}}", region)
		assert.EqualError(t, err, "unresolved template placeholders: [{{persona_{{region}}}}]", "the value stays out")
	}
}
