package tokenizer

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// pdfFile is the page objects of a PDF, in plain sight or in a compressed object stream
// as PDF 1.5 writers put them.
func pdfFile(t *testing.T, pages int, compressed bool) []byte {
	t.Helper()
	objects := "<</Type/Pages/Count 3>>" + strings.Repeat("<< /Type /Page /Parent 2 0 R >>\n", pages)
	if !compressed {
		return []byte("%PDF-1.4\n" + objects + "%%EOF")
	}
	var packed bytes.Buffer
	w := zlib.NewWriter(&packed)
	_, err := w.Write([]byte(objects))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return []byte(fmt.Sprintf("%%PDF-1.5\n5 0 obj <</Type /ObjStm /Filter/FlateDecode /Length %d>>\nstream\r\n%s\nendstream endobj\n%%%%EOF", packed.Len(), packed.String()))
}

// wavFile is the header of a WAV file, and data for the seconds.
func wavFile(seconds int) []byte {
	const rate = 8000
	head := []byte("RIFF\x00\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00")
	head = binary.LittleEndian.AppendUint32(head, rate)
	head = binary.LittleEndian.AppendUint32(head, rate) // bytes a second
	return append(head, make([]byte, rate*seconds)...)
}

// mp4File is a movie header box, of version 0 or 1.
func mp4File(version byte, seconds int) []byte {
	b := append([]byte("\x00\x00\x00\x18ftypmp42 .... moov....mvhd"), version, 0, 0, 0)
	if version == 1 {
		b = binary.BigEndian.AppendUint32(append(b, make([]byte, 16)...), 600)
		return binary.BigEndian.AppendUint64(b, uint64(seconds*600))
	}
	b = binary.BigEndian.AppendUint32(append(b, make([]byte, 8)...), 600)
	return binary.BigEndian.AppendUint32(b, uint32(seconds*600))
}

func mediaPart(kind, mimeType string, data []byte) types.ContentPart {
	encoded := base64.StdEncoding.EncodeToString(data)
	return types.ContentPart{Type: kind, Media: &types.MediaContent{MIMEType: mimeType, Data: &encoded}}
}

func partTokens(c *HeuristicTokenCounter, part types.ContentPart) int {
	return c.CountMessageTokens([]types.Message{{Role: "user", Parts: []types.ContentPart{part}}}) - perMessageOverhead
}

// The counts of a page are what Claude Haiku 5.5, GPT-6 Luna and Gemini 3 Flash reported
// for a PDF of full pages of text.
func TestMediaTokens_PDF(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		part := mediaPart(types.ContentTypeDocument, "application/pdf", pdfFile(t, 20, compressed))
		for family, counted := range map[ModelFamily]int{ModelFamilyClaude: 51717, ModelFamilyGPT: 14270, ModelFamilyGemini: 11200} {
			assert.InEpsilon(t, counted, partTokens(NewHeuristicTokenCounter(family), part), 0.05, "%s, compressed %v", family, compressed)
		}
		assert.Equal(t, 20*1500, partTokens(DefaultTokenCounter, part))
	}
	assert.Equal(t, 1500, partTokens(DefaultTokenCounter, mediaPart(types.ContentTypeDocument, "application/pdf", []byte("not a PDF"))),
		"at least a page")
}

func TestMediaTokens_AudioAndVideo(t *testing.T) {
	seconds := 40
	for name, tt := range map[string]struct {
		part types.ContentPart
		want int
	}{
		"WAV":                  {mediaPart(types.ContentTypeAudio, "audio/wav", wavFile(60)), 60 * 32},
		"MP4 video":            {mediaPart(types.ContentTypeVideo, "video/mp4", mp4File(0, 60)), 60 * 100},
		"MP4 video, version 1": {mediaPart(types.ContentTypeVideo, "video/mp4", mp4File(1, 60)), 60 * 100},
		"MP4 audio":            {mediaPart(types.ContentTypeAudio, "audio/mp4", mp4File(0, 10)), 10 * 32},
		"MP3, from its size":   {mediaPart(types.ContentTypeAudio, "audio/mpeg", make([]byte, 160_000)), 10 * 32},
		"WebM, from its size":  {mediaPart(types.ContentTypeVideo, "video/webm", make([]byte, 1_250_000)), 10 * 100},
		"length given": {types.ContentPart{Type: types.ContentTypeVideo,
			Media: &types.MediaContent{MIMEType: "video/mp4", URL: strPtr("https://example.com/v.mp4"), Duration: &seconds}}, 40 * 100},
		"nothing known": {types.ContentPart{Type: types.ContentTypeVideo,
			Media: &types.MediaContent{MIMEType: "video/mp4", URL: strPtr("https://example.com/v.mp4")}}, 0},
		"no media":        {types.ContentPart{Type: types.ContentTypeAudio}, 0},
		"a broken header": {mediaPart(types.ContentTypeAudio, "audio/wav", []byte("RIFF")), 0},
		"a cut header":    {mediaPart(types.ContentTypeVideo, "video/mp4", []byte("mvhd\x00")), 0},
	} {
		assert.Equal(t, tt.want, partTokens(DefaultTokenCounter, tt.part), name)
	}
}

func TestMediaTokens_TextDocument(t *testing.T) {
	text := strings.Repeat("some words to read, ", 300)
	for _, mimeType := range []string{"text/plain", "text/csv; charset=utf-8", "application/json"} {
		assert.Equal(t, CountTokens(text), partTokens(DefaultTokenCounter, mediaPart(types.ContentTypeDocument, mimeType, []byte(text))), mimeType)
	}
}

// A file is read again when it has changed.
func TestMediaTokens_File(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.pdf")
	part := types.ContentPart{Type: types.ContentTypeDocument, Media: &types.MediaContent{MIMEType: "application/pdf", FilePath: &path}}
	assert.Equal(t, 1500, partTokens(DefaultTokenCounter, part), "no such file")
	for _, pages := range []int{3, 7} {
		require.NoError(t, os.WriteFile(path, pdfFile(t, pages, false), 0o600))
		assert.Equal(t, pages*1500, partTokens(DefaultTokenCounter, part))
		assert.Equal(t, pages*1500, partTokens(DefaultTokenCounter, part))
	}
}

func TestMediaTokens_Caption(t *testing.T) {
	part := mediaPart(types.ContentTypeAudio, "audio/wav", wavFile(10))
	part.Media.Caption = strPtr("A short recording")
	assert.Equal(t, 320+CountTokens("A short recording"), partTokens(DefaultTokenCounter, part))
}
