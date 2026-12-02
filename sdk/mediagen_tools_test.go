package sdk

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/mediagen"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
)

// mediagenFakeImageProvider is a minimal base.ImageProvider for wiring tests.
type mediagenFakeImageProvider struct{ name string }

func (f *mediagenFakeImageProvider) Name() string                      { return f.name }
func (f *mediagenFakeImageProvider) Type() base.ProviderType           { return base.ProviderTypeImage }
func (f *mediagenFakeImageProvider) Pricing() *base.PricingDescriptor  { return nil }
func (f *mediagenFakeImageProvider) Validate() error                   { return nil }
func (f *mediagenFakeImageProvider) Init(context.Context) error        { return nil }
func (f *mediagenFakeImageProvider) HealthCheck(context.Context) error { return nil }
func (f *mediagenFakeImageProvider) Close() error                      { return nil }
func (f *mediagenFakeImageProvider) Generate(
	context.Context, base.ImageRequest,
) (base.ImageResponse, error) {
	return base.ImageResponse{}, nil
}

// withPooledImageProvider adds an image provider to the conversation's
// provider pool.
func withPooledImageProvider(p base.ImageProvider) Option {
	return func(c *config) error {
		ensureProviderPool(c)
		return c.providers.Base().Register(p)
	}
}

// mediagenPack's chat prompt selects no tool.
const mediagenPack = `{
  "id": "mediagen", "name": "mediagen", "version": "1.0.0",
  "template_engine": {"version": "v1", "syntax": "{{variable}}"},
  "prompts": {"chat": {"id": "chat", "name": "Chat", "version": "1.0.0", "system_template": "Hi."}}
}`

// offeredNames returns the names of the conversation's tools array.
func offeredNames(conv *Conversation) []string {
	var out []string
	for _, d := range conv.Tools().Array {
		out = append(out, d.Name)
	}
	return out
}

// With an image provider pooled, the conversation offers image__generate
// whatever its prompt selects (a system tool), and not video__generate (no
// video provider). The media tools come from the runtime media capability:
// no registry holds them (#2956).
func TestMediaGenTools_ImageProviderPresent(t *testing.T) {
	conv, err := Open(createTestPackFile(t, mediagenPack), "chat", WithProvider(newToolsetScriptProvider()),
		WithSkipSchemaValidation(), withPooledImageProvider(&mediagenFakeImageProvider{name: "imagen"}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })

	assert.Equal(t, []string{mediagen.ImageGenerateToolName}, offeredNames(conv))
	assert.Nil(t, conv.ToolRegistry().Get(mediagen.ImageGenerateToolName))
}

// With no media provider pooled, neither media tool is offered.
func TestMediaGenTools_NoProvider(t *testing.T) {
	conv, err := Open(createTestPackFile(t, mediagenPack), "chat", WithProvider(newToolsetScriptProvider()),
		WithSkipSchemaValidation())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })

	assert.Empty(t, offeredNames(conv))
}
