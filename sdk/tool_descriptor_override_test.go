package sdk

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

func TestWithToolDescriptorOverride_RejectsEmptyName(t *testing.T) {
	c := &config{}
	err := WithToolDescriptorOverride("", func(*tools.ToolDescriptor) {})(c)
	require.ErrorIs(t, err, errEmptyToolOverrideName)
	assert.Empty(t, c.toolDescriptorOverrides)
}

func TestWithToolDescriptorOverride_RejectsNilFn(t *testing.T) {
	c := &config{}
	err := WithToolDescriptorOverride("memory__remember", nil)(c)
	require.ErrorIs(t, err, errNilToolOverrideFn)
	assert.Empty(t, c.toolDescriptorOverrides)
}

func TestWithToolDescriptorOverride_AppendsToConfigSlice(t *testing.T) {
	c := &config{}
	require.NoError(t, WithToolDescriptorOverride("a", func(*tools.ToolDescriptor) {})(c))
	require.NoError(t, WithToolDescriptorOverride("b", func(*tools.ToolDescriptor) {})(c))
	require.NoError(t, WithToolDescriptorOverride("a", func(*tools.ToolDescriptor) {})(c))

	require.Len(t, c.toolDescriptorOverrides, 3)
	assert.Equal(t, "a", c.toolDescriptorOverrides[0].name)
	assert.Equal(t, "b", c.toolDescriptorOverrides[1].name)
	assert.Equal(t, "a", c.toolDescriptorOverrides[2].name,
		"duplicate names are preserved so they compose in order")
}

// overridePack's chat prompt selects lookup, a local tool described
// "original".
const overridePack = `{
  "id": "overrides", "name": "overrides", "version": "1.0.0",
  "template_engine": {"version": "v1", "syntax": "{{variable}}"},
  "tools": {"lookup": {"name": "lookup", "description": "original",
    "parameters": {"type": "object", "properties": {}}}},
  "prompts": {"chat": {"id": "chat", "name": "Chat", "version": "1.0.0",
    "system_template": "Hi.", "tools": ["lookup"]}}
}`

func openOverrideConv(t *testing.T, opts ...Option) *Conversation {
	t.Helper()
	conv, err := Open(createTestPackFile(t, overridePack), "chat",
		append([]Option{WithProvider(newToolsetScriptProvider()), WithSkipSchemaValidation()}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	return conv
}

// An override patches the definition the conversation offers, and leaves the
// registry's descriptor alone (#2956).
func TestToolDescriptorOverride_PatchesTheOfferedDefinition(t *testing.T) {
	conv := openOverrideConv(t, WithToolDescriptorOverride("lookup", func(d *tools.ToolDescriptor) {
		d.Description = "patched"
		d.InputSchema = json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)
	}))

	got := offeredTool(conv, "lookup")
	require.NotNil(t, got)
	assert.Equal(t, "patched", got.Description)
	assert.JSONEq(t, `{"type":"object","properties":{"q":{"type":"string"}}}`, string(got.InputSchema))
	assert.Equal(t, "original", conv.ToolRegistry().Get("lookup").Description)
}

// An override naming no tool is logged and skipped.
func TestToolDescriptorOverride_SkipsMissingTool(t *testing.T) {
	logs := captureLogs(t)
	conv := openOverrideConv(t, WithToolDescriptorOverride("absent__tool", func(d *tools.ToolDescriptor) {
		d.Description = "never"
	}))

	assert.Contains(t, logs.String(),
		`level=WARN msg="toolset: descriptor override skipped: no tool of that name" name=absent__tool`)
	assert.Equal(t, []string{"lookup"}, offeredNames(conv))
}

// An override of a tool the host registered on a shared registry patches the
// conversation's copy: the host's descriptor reads back as registered.
func TestToolDescriptorOverride_HostDescriptorIsUnchanged(t *testing.T) {
	host := tools.NewRegistry()
	original := hostTool("lookup", "local")
	require.NoError(t, host.Register(original))
	conv := openOverrideConv(t, WithToolRegistry(host), WithToolDescriptorOverride("lookup",
		func(d *tools.ToolDescriptor) {
			d.Description = "patched"
			d.InputSchema = json.RawMessage(`{"type":"string"}`)
		}))

	assert.Equal(t, "patched", offeredTool(conv, "lookup").Description)
	assert.Same(t, original, host.Get("lookup"))
	assert.Equal(t, "lookup", original.Description)
	assert.JSONEq(t, `{"type":"object","properties":{}}`, string(original.InputSchema))
}

// Several overrides of one tool compose in the order given.
func TestToolDescriptorOverride_ComposeOrder(t *testing.T) {
	conv := openOverrideConv(t,
		WithToolDescriptorOverride("lookup", func(d *tools.ToolDescriptor) { d.Description = "x" }),
		WithToolDescriptorOverride("lookup", func(d *tools.ToolDescriptor) { d.Description += "y" }),
		WithToolDescriptorOverride("lookup", func(d *tools.ToolDescriptor) { d.Description += "z" }),
	)

	assert.Equal(t, "xyz", offeredTool(conv, "lookup").Description)
}

// Tools returns copies: changing what it returned changes neither what the
// conversation offers nor what a later call returns.
func TestConversationTools_ReturnsCopies(t *testing.T) {
	conv := openOverrideConv(t)

	first := conv.Tools()
	require.Equal(t, []string{"lookup"}, first.Active)
	first.Array[0].Description = "changed"
	first.Array[0].InputSchema[0] = '['

	again := conv.Tools()
	assert.Equal(t, "original", again.Array[0].Description)
	assert.JSONEq(t, `{"type":"object","properties":{}}`, string(again.Array[0].InputSchema))
	entry, ok := conv.toolset().Lookup("lookup")
	require.True(t, ok)
	assert.Equal(t, "original", entry.Descriptor.Description)
}
