//go:build integration

package imagen

import (
	"bytes"
	"encoding/base64"
	stdimage "image"
	_ "image/jpeg" // decodes the model's JPEGs
	_ "image/png"  // decodes the model's PNGs
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
)

// The default model makes a real image in the shape asked for, and its cost is
// near the published price of a 1K image ($0.0336, thinking and prompt extra).
//
//	GEMINI_API_KEY=... go test -tags integration ./runtime/providers/imagen/ -run Live -v
func TestGenerate_DefaultModel_Live(t *testing.T) {
	if os.Getenv("GEMINI_API_KEY") == "" && os.Getenv("GOOGLE_API_KEY") == "" {
		t.Skip("GEMINI_API_KEY not set")
	}
	p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{ID: "img", Type: "imagen"})
	require.NoError(t, err)
	resp, err := p.(base.ImageProvider).Generate(t.Context(),
		base.ImageRequest{Prompt: "A plain red circle on white.", Size: "1792x1024", Count: 2})
	require.NoError(t, err)
	require.Len(t, resp.Images, 2)
	for _, img := range resp.Images {
		raw, err := base64.StdEncoding.DecodeString(string(img))
		require.NoError(t, err)
		cfg, format, err := stdimage.DecodeConfig(bytes.NewReader(raw))
		require.NoError(t, err)
		assert.Equal(t, resp.MIMEType, "image/"+format)
		assert.InDelta(t, 16.0/9, float64(cfg.Width)/float64(cfg.Height), 0.05)
	}
	assert.InDelta(t, 2*0.036, resp.Cost.TotalCost, 0.02)
	t.Logf("cost $%.4f in %s", resp.Cost.TotalCost, resp.Latency)
}
