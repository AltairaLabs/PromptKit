package a2a

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A file part's name and the part's metadata travel between a MediaContent
// and an A2A part in both directions (#2990).

func TestContentPartToA2APart_CarriesFilenameAndMetadata(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString([]byte("%PDF-1.7"))
	url := "https://files.example/report.pdf"

	tests := map[string]*types.MediaContent{
		"raw": {Data: &b64, MIMEType: types.MIMETypePDF},
		"url": {URL: &url, MIMEType: types.MIMETypePDF},
	}
	for name, media := range tests {
		t.Run(name, func(t *testing.T) {
			media.Filename = "report.pdf"
			media.Metadata = map[string]any{"size": 1234}

			got, err := ContentPartToA2APart(types.ContentPart{Type: types.ContentTypeDocument, Media: media})

			require.NoError(t, err)
			assert.Equal(t, "report.pdf", got.Filename)
			assert.Equal(t, map[string]any{"size": 1234}, got.Metadata)
			assert.Equal(t, types.MIMETypePDF, got.MediaType)
		})
	}
}

// nestedMetadata returns metadata with a map and a slice of maps nested in it.
func nestedMetadata() map[string]any {
	return map[string]any{
		"size":   1234,
		"origin": map[string]any{"src": "a"},
		"tags":   []any{map[string]any{"n": "x"}},
	}
}

// The part does not share its metadata map with the media it came from: a
// conversation that changes its map afterwards does not change a part already
// sent or stored.
func TestContentPartToA2APart_MetadataIsCopied(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString([]byte("%PDF-1.7"))
	url := "https://files.example/report.pdf"
	tests := map[string]*types.MediaContent{
		"raw": {Data: &b64, MIMEType: types.MIMETypePDF},
		"url": {URL: &url, MIMEType: types.MIMETypePDF},
	}
	for name, media := range tests {
		t.Run(name, func(t *testing.T) {
			media.Metadata = nestedMetadata()

			got, err := ContentPartToA2APart(types.ContentPart{Type: types.ContentTypeDocument, Media: media})
			require.NoError(t, err)
			media.Metadata["size"] = 0
			media.Metadata["extra"] = true
			media.Metadata["origin"].(map[string]any)["src"] = "b"
			media.Metadata["tags"].([]any)[0].(map[string]any)["n"] = "y"

			assert.Equal(t, nestedMetadata(), got.Metadata)
		})
	}
}

func TestContentPartToA2APart_NoFilenameOrMetadataStaysOffTheWire(t *testing.T) {
	url := "https://files.example/i.png"

	got, err := ContentPartToA2APart(types.ContentPart{
		Type:  types.ContentTypeImage,
		Media: &types.MediaContent{URL: &url, MIMEType: types.MIMETypeImagePNG},
	})
	require.NoError(t, err)

	encoded, err := json.Marshal(got)
	require.NoError(t, err)
	assert.JSONEq(t, `{"url":"https://files.example/i.png","mediaType":"image/png"}`, string(encoded))
}

func TestPartToContentPart_CarriesFilenameAndMetadata(t *testing.T) {
	url := "https://files.example/report.pdf"
	tests := map[string]Part{
		"raw": {Raw: []byte("%PDF-1.7"), MediaType: types.MIMETypePDF},
		"url": {URL: &url, MediaType: types.MIMETypePDF},
	}
	for name, part := range tests {
		t.Run(name, func(t *testing.T) {
			part.Filename = "report.pdf"
			part.Metadata = map[string]any{"size": float64(1234), "origin": map[string]any{"src": "a"}}

			got, err := PartToContentPart(&part)

			require.NoError(t, err)
			require.NotNil(t, got.Media)
			assert.Equal(t, "report.pdf", got.Media.Filename)
			want := map[string]any{"size": float64(1234), "origin": map[string]any{"src": "a"}}
			assert.Equal(t, want, got.Media.Metadata)

			part.Metadata["size"] = float64(0)
			part.Metadata["origin"].(map[string]any)["src"] = "b"
			assert.Equal(t, want, got.Media.Metadata, "the media must not share the part's metadata")
		})
	}
}

// A media part survives the trip to A2A and back with its name and metadata.
func TestMediaPart_RoundTripKeepsFilenameAndMetadata(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString([]byte("%PDF-1.7"))
	in := types.ContentPart{
		Type: types.ContentTypeDocument,
		Media: &types.MediaContent{
			Data: &b64, MIMEType: types.MIMETypePDF,
			Filename: "report.pdf", Metadata: map[string]any{"size": float64(1234)},
		},
	}

	part, err := ContentPartToA2APart(in)
	require.NoError(t, err)
	// Through the wire, as a client would receive it.
	encoded, err := json.Marshal(part)
	require.NoError(t, err)
	var decoded Part
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	out, err := PartToContentPart(&decoded)
	require.NoError(t, err)

	assert.Equal(t, in, out)
}
