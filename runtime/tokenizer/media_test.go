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
	objects := fmt.Sprintf("<</Type/Pages/Count %d>>", pages) + strings.Repeat("<< /Type /Page /Parent 2 0 R >>\n", pages)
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

// mp4Unknown is a movie header that says the length is not known.
func mp4Unknown(version byte) []byte {
	b := mp4File(version, 1)
	for i := len(b) - 4*(1+int(version)); i < len(b); i++ {
		b[i] = 0xff
	}
	return b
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
	seconds, bitRate, stored, large := 40, 64, int64(160), int64(50_000)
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
		"AVI, from its size": {mediaPart(types.ContentTypeVideo, "video/x-msvideo",
			append([]byte("RIFF\x00\x00\x00\x00AVI LIST\x00\x00\x00\x00hdrlavih\x38\x00\x00\x00"), make([]byte, 1_250_000)...)), 10 * 100},
		"WAV with another chunk first": {mediaPart(types.ContentTypeAudio, "audio/wav",
			append([]byte("RIFF\x00\x00\x00\x00WAVEbext\x04\x00\x00\x00    "), wavFile(60)[12:]...)), 60 * 32},
		"MP4 of unknown length":            {mediaPart(types.ContentTypeVideo, "video/mp4", mp4Unknown(0)), 0},
		"MP4 of unknown length, version 1": {mediaPart(types.ContentTypeVideo, "video/mp4", mp4Unknown(1)), 0},
		"MP4 that says two days":           {mediaPart(types.ContentTypeVideo, "video/mp4", mp4File(0, 172_800)), 0},
		"raw audio":                        {mediaPart(types.ContentTypeAudio, "audio/pcm", make([]byte, 480_000)), 10 * 32},
		"raw audio with another rate":      {mediaPart(types.ContentTypeAudio, "audio/pcm;bitrate=16;rate=24000", make([]byte, 480_000)), 10 * 32},
		"raw audio with its rate":          {mediaPart(types.ContentTypeAudio, "audio/L16; rate=16000; channels=1", make([]byte, 320_000)), 10 * 32},
		"kept in storage": {types.ContentPart{Type: types.ContentTypeAudio,
			Media: &types.MediaContent{MIMEType: "audio/mpeg", StorageReference: strPtr("ref"), SizeKB: &stored}}, 160 * 1024 / 500},
		"its bit rate given": {types.ContentPart{Type: types.ContentTypeAudio,
			Media: &types.MediaContent{MIMEType: "audio/mpeg", StorageReference: strPtr("ref"), SizeKB: &stored, BitRate: &bitRate}}, 160 * 1024 / 250},
		"a long video by its size": {mediaPart(types.ContentTypeVideo, "video/webm", make([]byte, 20_000_000)), 60 * 100},
		"a long recording by its size": {types.ContentPart{Type: types.ContentTypeAudio,
			Media: &types.MediaContent{MIMEType: "audio/mpeg", StorageReference: strPtr("ref"), SizeKB: &large}}, 600 * 32},
		"no media":        {types.ContentPart{Type: types.ContentTypeAudio}, 0},
		"a broken header": {mediaPart(types.ContentTypeAudio, "audio/wav", []byte("RIFF")), 0},
		"a cut header":    {mediaPart(types.ContentTypeVideo, "video/mp4", []byte("mvhd\x00")), 0},
	} {
		assert.Equal(t, tt.want, partTokens(DefaultTokenCounter, tt.part), name)
	}
}

func TestMediaTokens_TextDocument(t *testing.T) {
	text := strings.Repeat("some words to read, ", 300)
	for _, mimeType := range []string{"text/plain", "text/csv; charset=utf-8", "application/json", "application/xml", "application/geo+json", "application/rtf"} {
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

// A document whose pages cannot be read goes by its size.
func TestMediaTokens_DocumentBySize(t *testing.T) {
	stored := int64(5000)
	big := make([]byte, 480_000)
	for name, part := range map[string]types.ContentPart{
		"Office file":   mediaPart(types.ContentTypeDocument, "application/vnd.openxmlformats-officedocument.wordprocessingml.document", big),
		"encrypted PDF": mediaPart(types.ContentTypeDocument, "application/pdf", append([]byte("%PDF-1.7"), big...)),
		"in storage": {Type: types.ContentTypeDocument, Media: &types.MediaContent{MIMEType: "application/pdf",
			StorageReference: strPtr("ref"), SizeKB: &stored}},
	} {
		want := 10 * 1500
		if name == "in storage" {
			want = 10 * 1500 // as many as are guessed
		}
		assert.Equal(t, want, partTokens(DefaultTokenCounter, part), name)
	}
}

// A text document that is not at hand goes by its size too.
func TestMediaTokens_StoredTextDocument(t *testing.T) {
	size := int64(100)
	part := types.ContentPart{Type: types.ContentTypeDocument, Media: &types.MediaContent{MIMEType: "text/csv", StorageReference: strPtr("ref"), SizeKB: &size}}
	assert.Equal(t, 100*1024*3/10, partTokens(DefaultTokenCounter, part))
}

// The count of a page tree may be kept in another object, whose number is not the count.
func TestPDFPages_CountElsewhere(t *testing.T) {
	assert.Equal(t, 30, pdfPages([]byte("%PDF-1.4\n<</Type/Pages/Count 5 0 R>>"+strings.Repeat("<</Type /Page >>\n", 30))))
	assert.Equal(t, 5, pdfPages([]byte("%PDF-1.4\n<</Type/Pages/Count 5/Kids[]>>"+strings.Repeat("<</Type /Page >>\n", 30))))
}

// Pages are not counted twice in a file that was edited, and a header need not come first.
func TestMediaTokens_EditedPDF(t *testing.T) {
	file := pdfFile(t, 5, false)
	edited := append(append([]byte("\xef\xbb\xbf\n"), file...), file...)
	assert.Equal(t, 5*1500, partTokens(DefaultTokenCounter, mediaPart(types.ContentTypeDocument, "application/pdf", edited)))
}

// Streams that unpack to far more than they are do not take a count long, nor all memory.
func TestPDFPages_UnpacksOnlySoMuch(t *testing.T) {
	var packed bytes.Buffer
	w := zlib.NewWriter(&packed)
	_, err := w.Write(append(bytes.Repeat([]byte(" "), maxUnpacked), "/Type /Page "...))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	bomb := "<</Type /ObjStm>>stream\n" + packed.String() + "\nendstream\n"
	page := string(pdfFile(t, 40, true))
	assert.Equal(t, 40, pdfPages([]byte(page+strings.Repeat(bomb, 50))))
	assert.Equal(t, 0, pdfPages([]byte("%PDF-1.5\n"+strings.Repeat(bomb, 50)+page)), "the first used it all up")
}

// Empty data is no data: the file is read.
func TestMediaTokens_EmptyDataWithFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.pdf")
	require.NoError(t, os.WriteFile(path, pdfFile(t, 4, false), 0o600))
	part := types.ContentPart{Type: types.ContentTypeDocument,
		Media: &types.MediaContent{MIMEType: "application/pdf", Data: strPtr(""), FilePath: &path}}
	assert.Equal(t, 4*1500, partTokens(DefaultTokenCounter, part))
}

// Measured on gpt-audio and Gemini 3 Flash. Gemini is sent back the audio of a spoken reply.
func TestMediaTokens_AudioByFamily(t *testing.T) {
	part := mediaPart(types.ContentTypeAudio, "audio/wav", wavFile(30))
	for family, want := range map[ModelFamily]struct{ asked, spoken int }{
		ModelFamilyGPT: {300, 0}, ModelFamilyGemini: {960, 960}, ModelFamilyClaude: {960, 0}, ModelFamilyDefault: {960, 0},
	} {
		c := NewHeuristicTokenCounter(family)
		assert.Equal(t, want.asked, c.CountMedia(&types.Message{Role: "user", Parts: []types.ContentPart{part}}), family)
		assert.Equal(t, want.spoken, c.CountMedia(&types.Message{Role: "assistant", Parts: []types.ContentPart{part}}), family)
	}
}

func TestCountMedia(t *testing.T) {
	parts := []types.ContentPart{types.NewTextPart("not counted"), {Type: types.ContentTypeImage},
		mediaPart(types.ContentTypeAudio, "audio/wav", wavFile(10))}
	assert.Equal(t, 1500+320, DefaultTokenCounter.CountMedia(&types.Message{Role: "user", Parts: parts}))
	spoken := types.Message{Role: "assistant", Parts: parts}
	assert.Equal(t, 1500, DefaultTokenCounter.CountMedia(&spoken), "a spoken reply is sent back as its text")
	assert.Equal(t, 1500+perMessageOverhead+CountTokens("not counted"), CountMessageTokensDefault([]types.Message{spoken}))
}

func TestMediaTokens_Caption(t *testing.T) {
	part := mediaPart(types.ContentTypeAudio, "audio/wav", wavFile(10))
	part.Media.Caption = strPtr("A short recording")
	assert.Equal(t, 320+CountTokens("A short recording"), partTokens(DefaultTokenCounter, part))
}
