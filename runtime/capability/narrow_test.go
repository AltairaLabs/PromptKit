package capability

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// enumOf returns the enum of property prop in d's input schema, or nil.
func enumOf(t *testing.T, d *tools.ToolDescriptor, prop string) []string {
	t.Helper()
	var schema struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(d.InputSchema, &schema))
	return schema.Properties[prop].Enum
}

func descriptorWithSchema(name, schema string) *tools.ToolDescriptor {
	return &tools.ToolDescriptor{Name: name, Description: "default", InputSchema: json.RawMessage(schema)}
}

const abcSchema = `{"type":"object","properties":{"event":{"type":"string","enum":["a","b","c"]}}}`

func TestNarrowEnum_IntersectsExistingEnumInKeepOrder(t *testing.T) {
	got := NarrowEnum(descriptorWithSchema("t", abcSchema), "event", []string{"c", "a", "z"})
	require.NotNil(t, got)
	assert.Equal(t, []string{"c", "a"}, enumOf(t, got, "event"))
}

func TestNarrowEnum_KeepsOverrideFields(t *testing.T) {
	tmpl := &tools.ToolDescriptor{
		Name:        "workflow__transition",
		Description: "custom",
		Mode:        "m",
		InputSchema: json.RawMessage(`{"type":"object","properties":{` +
			`"event":{"type":"string","enum":["a","b"]},"reason":{"type":"string"}},"required":["event","reason"]}`),
	}
	got := NarrowEnum(tmpl, "event", []string{"b"})
	require.NotNil(t, got)
	assert.Equal(t, "custom", got.Description)
	assert.Equal(t, "m", got.Mode)
	assert.Equal(t, []string{"b"}, enumOf(t, got, "event"))
	assert.JSONEq(t, `{"type":"object","properties":{`+
		`"event":{"type":"string","enum":["b"]},"reason":{"type":"string"}},"required":["event","reason"]}`,
		string(got.InputSchema))
}

func TestNarrowEnum_DoesNotMutateTemplate(t *testing.T) {
	tmpl := descriptorWithSchema("t", abcSchema)
	before := string(tmpl.InputSchema)
	got := NarrowEnum(tmpl, "event", []string{"a"})
	require.NotNil(t, got)
	assert.Equal(t, before, string(tmpl.InputSchema))
	assert.NotSame(t, tmpl, got)
}

func TestNarrowEnum_EmptyIntersectionIsNil(t *testing.T) {
	assert.Nil(t, NarrowEnum(descriptorWithSchema("t", abcSchema), "event", []string{"x"}))
	assert.Nil(t, NarrowEnum(descriptorWithSchema("t", abcSchema), "event", nil))
	assert.Equal(t, []string{"b"}, enumOf(t, NarrowEnum(descriptorWithSchema("t", abcSchema), "event", []string{"x", "b"}), "event"),
		"one shared value is enough to offer the tool")
}

// A host schema with no enum on the property, or no such property, is left
// exactly as the host wrote it: there is no enum to narrow.
func TestNarrowEnum_LeavesSchemaWithoutEnumAsWritten(t *testing.T) {
	cases := map[string]string{
		"property without enum": `{"type":"object","properties":{"event":{"type":"string"}}}`,
		"no such property":      `{"type":"object","properties":{"other":{"type":"string"}}}`,
		"no properties":         `{"type":"object"}`,
		"not json":              `not json`,
	}
	for name, schema := range cases {
		t.Run(name, func(t *testing.T) {
			got := NarrowEnum(descriptorWithSchema("t", schema), "event", []string{"x"})
			require.NotNil(t, got)
			assert.Equal(t, schema, string(got.InputSchema))
			assert.Equal(t, "default", got.Description)
		})
	}
}

func TestNarrowEnum_NilDescriptorIsNil(t *testing.T) {
	assert.Nil(t, NarrowEnum(nil, "event", []string{"a"}))
	assert.Equal(t, "t", NarrowEnum(descriptorWithSchema("t", abcSchema), "event", []string{"a"}).Name)
}

func TestTemplate_PrefersCatalog(t *testing.T) {
	own := []*tools.ToolDescriptor{{Name: "x", Description: "default"}}
	catalog := Templates(func(name string) *tools.ToolDescriptor {
		if name == "x" {
			return &tools.ToolDescriptor{Name: "x", Description: "override"}
		}
		return nil
	})
	assert.Equal(t, "override", Template(catalog, own, "x").Description)
}

func TestTemplate_FallsBackToOwn(t *testing.T) {
	own := []*tools.ToolDescriptor{{Name: "x", Description: "default"}}
	none := Templates(func(string) *tools.ToolDescriptor { return nil })
	assert.Equal(t, "default", Template(none, own, "x").Description)
	assert.Equal(t, "default", Template(nil, own, "x").Description)
	assert.Nil(t, Template(nil, own, "y"))
}

func TestNamed_SkipsUnknownAndDuplicatesInNamesOrder(t *testing.T) {
	own := []*tools.ToolDescriptor{{Name: "a"}, {Name: "b"}, {Name: "c"}}
	got := Named(nil, own, []string{"c", "zz", "a", "c"})
	names := make([]string, 0, len(got))
	for _, d := range got {
		names = append(names, d.Name)
	}
	assert.Equal(t, []string{"c", "a"}, names)
}

func TestNames_ListsDescriptorNames(t *testing.T) {
	assert.Equal(t, []string{"b", "a"}, Names([]*tools.ToolDescriptor{{Name: "b"}, nil, {Name: "a"}}))
	assert.Empty(t, Names(nil))
}

type ctxKey struct{}

func TestCatalogConfig_Ctx(t *testing.T) {
	assert.Equal(t, context.Background(), CatalogConfig{}.Ctx())
	ctx := context.WithValue(context.Background(), ctxKey{}, "v")
	assert.Equal(t, "v", CatalogConfig{Context: ctx}.Ctx().Value(ctxKey{}))
}
