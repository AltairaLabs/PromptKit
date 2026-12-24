package tokenizer

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"hash/maphash"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/internal/lru"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Tokens of a document, audio or video, measured with the token counts of Claude, OpenAI
// and Gemini. A page is a full one: Claude counts at least 1,600 for any.
const (
	tokensPerPage       = 1500 // between the three
	tokensPerPageClaude = 2600
	tokensPerPageGPT    = 715
	tokensPerPageGemini = 560

	tokensPerAudioSecond = 32  // Gemini
	tokensPerVideoSecond = 100 // Gemini

	// Bytes a second, for audio and video that does not say how long it is: 128 kbit/s
	// and 1 Mbit/s.
	audioBytesPerSecond = 16_000
	videoBytesPerSecond = 125_000

	// maxMediaFile is the largest file read to be counted.
	maxMediaFile = 64 << 20
	// maxObjectStream is the most that is unpacked of one object stream of a PDF.
	maxObjectStream = 16 << 20
)

// pageTokens is the tokens of a document's page for the model families measured.
var pageTokens = map[ModelFamily]int{
	ModelFamilyClaude: tokensPerPageClaude,
	ModelFamilyGPT:    tokensPerPageGPT,
	ModelFamilyGemini: tokensPerPageGemini,
}

// mediaTokens estimates the tokens of a document, audio or video, with its caption. It
// counts audio and video as 0 when neither their length nor their data is at hand.
func (h *HeuristicTokenCounter) mediaTokens(kind string, media *types.MediaContent) int {
	if media == nil {
		return 0
	}
	tokens := 0
	if media.Caption != nil {
		tokens = h.CountTokensContentAware(*media.Caption)
	}
	switch kind {
	case types.ContentTypeDocument:
		if isText(media.MIMEType) {
			return tokens + h.CountTokens(string(contents(media)))
		}
		return tokens + max(inspect(media).pages, 1)*h.perPage
	case types.ContentTypeAudio:
		return tokens + int(mediaSeconds(media, audioBytesPerSecond)*tokensPerAudioSecond)
	case types.ContentTypeVideo:
		return tokens + int(mediaSeconds(media, videoBytesPerSecond)*tokensPerVideoSecond)
	}
	return tokens
}

// isText reports whether a document of the type is sent as its text.
func isText(mimeType string) bool {
	return strings.HasPrefix(mimeType, "text/") || strings.HasPrefix(mimeType, "application/json")
}

// mediaSeconds returns how long audio or video is: what media says, or else its header,
// or else its size at bytesPerSecond.
func mediaSeconds(media *types.MediaContent, bytesPerSecond float64) float64 {
	if media.Duration != nil && *media.Duration > 0 {
		return float64(*media.Duration)
	}
	facts := inspect(media)
	if facts.seconds > 0 {
		return facts.seconds
	}
	return float64(facts.bytes) / bytesPerSecond
}

// mediaFacts is what the data of a file says of it.
type mediaFacts struct {
	bytes   int
	pages   int     // of a PDF
	seconds float64 // of a WAV or MP4 file
}

// mediaKey tells one file's data from another's without keeping it.
type mediaKey struct {
	hash     uint64
	size     int64
	modified int64
}

// The facts of the files last counted. A conversation is counted before each request, and
// its files are the same each time.
var (
	mediaSeed    = maphash.MakeSeed()
	mediaCacheMu sync.Mutex
	mediaCache   = lru.New[mediaKey, mediaFacts](256, nil) //nolint:mnd // files, each a few words
)

// inspect returns the facts of media's data or file, none when it has neither.
func inspect(media *types.MediaContent) mediaFacts {
	key, ok := keyOf(media)
	if !ok {
		return mediaFacts{}
	}
	mediaCacheMu.Lock()
	facts, ok := mediaCache.Get(key)
	mediaCacheMu.Unlock()
	if ok {
		return facts
	}
	data := contents(media)
	facts = mediaFacts{bytes: len(data), pages: pdfPages(data), seconds: headerSeconds(data)}
	mediaCacheMu.Lock()
	mediaCache.Put(key, facts)
	mediaCacheMu.Unlock()
	return facts
}

func keyOf(media *types.MediaContent) (key mediaKey, ok bool) {
	if media.Data != nil {
		return mediaKey{hash: maphash.String(mediaSeed, *media.Data), size: int64(len(*media.Data))}, true
	}
	if media.FilePath == nil {
		return mediaKey{}, false
	}
	info, err := os.Stat(*media.FilePath)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxMediaFile {
		return mediaKey{}, false
	}
	return mediaKey{maphash.String(mediaSeed, *media.FilePath), info.Size(), info.ModTime().UnixNano()}, true
}

// contents returns the bytes of media's data or file, or nil.
func contents(media *types.MediaContent) []byte {
	if media.Data != nil {
		data, _ := base64.StdEncoding.DecodeString(*media.Data)
		return data
	}
	if _, ok := keyOf(media); !ok {
		return nil
	}
	data, _ := os.ReadFile(*media.FilePath)
	return data
}

var (
	pdfPage         = regexp.MustCompile(`/Type\s*/Page\b`)
	pdfObjectStream = regexp.MustCompile(`/Type\s*/ObjStm[^\0]*?stream\r?\n`)
)

// pdfPages returns the number of page objects in a PDF: those in plain sight and those in
// its compressed object streams. It is 0 for data that is no PDF or is encrypted.
func pdfPages(data []byte) int {
	if !bytes.HasPrefix(data, []byte("%PDF-")) {
		return 0
	}
	pages := len(pdfPage.FindAllIndex(data, -1))
	for _, at := range pdfObjectStream.FindAllIndex(data, -1) {
		packed, err := zlib.NewReader(bytes.NewReader(data[at[1]:]))
		if err != nil {
			continue
		}
		objects, _ := io.ReadAll(io.LimitReader(packed, maxObjectStream)) // what there is of a cut one
		pages += len(pdfPage.FindAllIndex(objects, -1))
	}
	return pages
}

// Where a WAV file says how many bytes a second takes, and how the header box of an MP4
// file is laid out after its name: a version, two dates, and then the time scale and the
// length in it.
const (
	wavRateAt     = 28
	wavHeader     = 32
	mp4ScaleAt    = 12
	mp4LengthAt   = 16
	mp4End        = 20
	mp4ScaleAtV1  = 20
	mp4LengthAtV1 = 24
	mp4EndV1      = 32
)

// headerSeconds returns the length a WAV or MP4 header gives, or 0.
func headerSeconds(data []byte) float64 {
	if len(data) >= wavHeader && bytes.HasPrefix(data, []byte("RIFF")) {
		if rate := binary.LittleEndian.Uint32(data[wavRateAt:]); rate > 0 {
			return float64(len(data)-wavHeader) / float64(rate)
		}
		return 0
	}
	_, box, ok := bytes.Cut(data, []byte("mvhd"))
	if !ok || len(box) < mp4EndV1 && (len(box) < mp4End || box[0] == 1) {
		return 0
	}
	scale, length := binary.BigEndian.Uint32(box[mp4ScaleAt:]), uint64(binary.BigEndian.Uint32(box[mp4LengthAt:]))
	if box[0] == 1 {
		scale, length = binary.BigEndian.Uint32(box[mp4ScaleAtV1:]), binary.BigEndian.Uint64(box[mp4LengthAtV1:])
	}
	if scale == 0 {
		return 0
	}
	return float64(length) / float64(scale)
}
