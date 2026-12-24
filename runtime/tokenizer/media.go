package tokenizer

import (
	"bytes"
	"cmp"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"hash/maphash"
	"io"
	"math"
	"os"
	"regexp"
	"strconv"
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

	tokensPerAudioSecond    = 32 // Gemini
	tokensPerAudioSecondGPT = 10
	tokensPerVideoSecond    = 100 // Gemini

	// Bytes a second, for audio and video that does not say how long it is: 128 kbit/s
	// and 1 Mbit/s.
	audioBytesPerSecond = 16_000
	videoBytesPerSecond = 125_000
	// Raw 16-bit audio has a rate in its type, or is taken for 24 kHz.
	bytesPerSample  = 2
	defaultPCMRate  = 24_000
	bytesPerKilobit = 125

	// bytesPerPage is for a document whose pages cannot be read, such as an Office file
	// or an encrypted PDF.
	bytesPerPage = 50_000

	// The most that is guessed from a size. The same size can be a few scanned pages or a
	// long report, and a guess that is far too high takes a conversation that fits for one
	// that does not.
	maxGuessedPages        = 10
	maxGuessedAudioSeconds = 600
	maxGuessedVideoSeconds = 60

	// tokensPerByte is for a text document that is not at hand.
	tokensPerByte = 0.3

	// maxMediaFile is the largest file read to be counted; a larger one goes by its size.
	maxMediaFile = 64 << 20
	// maxUnpacked is the most that is unpacked of a PDF's object streams together.
	maxUnpacked = 32 << 20
	// maxMediaSeconds is the longest a header is believed on: a day.
	maxMediaSeconds = 24 * 60 * 60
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
			if text := contents(media); len(text) > 0 {
				return tokens + h.CountTokens(string(text))
			}
			return tokens + int(float64(inspect(media).bytes)*tokensPerByte)
		}
		facts := inspect(media)
		if facts.pages == 0 {
			facts.pages = min(facts.bytes/bytesPerPage+1, maxGuessedPages)
		}
		return tokens + facts.pages*cmp.Or(pageTokens[h.family], tokensPerPage)
	case types.ContentTypeAudio:
		return tokens + int(mediaSeconds(media, maxGuessedAudioSeconds)*h.audioRate())
	case types.ContentTypeVideo:
		return tokens + int(mediaSeconds(media, maxGuessedVideoSeconds)*tokensPerVideoSecond)
	}
	return tokens
}

// audioRate returns the tokens of a second of audio.
func (h *HeuristicTokenCounter) audioRate() float64 {
	if h.family == ModelFamilyGPT {
		return tokensPerAudioSecondGPT
	}
	return tokensPerAudioSecond
}

// CountMedia estimates the tokens of a message's parts that are not text: images,
// documents, audio and video. It leaves out the audio of a spoken reply, as models other
// than Gemini are sent back only its text.
func (h *HeuristicTokenCounter) CountMedia(msg *types.Message) int {
	tokens := 0
	for i := range msg.Parts {
		kind := msg.Parts[i].Type
		if kind == types.ContentTypeText ||
			kind == types.ContentTypeAudio && msg.Role == "assistant" && h.family != ModelFamilyGemini {
			continue
		}
		tokens += h.countContentPart(&msg.Parts[i])
	}
	return tokens
}

// isText reports whether a document of the type is sent as its text.
func isText(mimeType string) bool {
	mimeType, _, _ = strings.Cut(strings.ToLower(mimeType), ";")
	switch mimeType {
	case "application/json", "application/xml", "application/yaml", "application/rtf", "application/javascript":
		return true
	}
	return strings.HasPrefix(mimeType, "text/") ||
		strings.HasSuffix(mimeType, "+json") || strings.HasSuffix(mimeType, "+xml")
}

// pcmRate is the bytes a second of raw audio takes, or 0 for a type that is not raw.
func pcmRate(mimeType string) float64 {
	base, params, _ := strings.Cut(strings.ToLower(mimeType), ";")
	if base != "audio/pcm" && base != "audio/l16" {
		return 0
	}
	for _, param := range strings.Split(params, ";") {
		name, value, _ := strings.Cut(strings.TrimSpace(param), "=")
		if rate, err := strconv.Atoi(value); name == "rate" && err == nil && rate > 0 {
			return float64(rate * bytesPerSample)
		}
	}
	return defaultPCMRate * bytesPerSample
}

// mediaSeconds returns how long audio or video is: what media says, or else its header,
// or else its size at its bit rate. When that is not known it is a guess, of at most
// maxGuess.
func mediaSeconds(media *types.MediaContent, maxGuess float64) float64 {
	if media.Duration != nil && *media.Duration > 0 {
		return float64(*media.Duration)
	}
	facts := inspect(media)
	if facts.seconds > 0 {
		return facts.seconds
	}
	size := float64(facts.bytes)
	if rate := pcmRate(media.MIMEType); rate > 0 {
		return size / rate
	}
	if media.BitRate != nil && *media.BitRate > 0 {
		return size / float64(*media.BitRate*bytesPerKilobit)
	}
	if strings.HasPrefix(media.MIMEType, "video/") {
		return min(size/videoBytesPerSecond, maxGuess)
	}
	return min(size/audioBytesPerSecond, maxGuess)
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

// inspect returns the facts of media's data or file. Of media that is kept elsewhere, or is
// too large to read, it knows the size at most.
func inspect(media *types.MediaContent) mediaFacts {
	key, ok := keyOf(media)
	if !ok || key.size > maxMediaFile {
		size := key.size
		if !ok && media.SizeKB != nil {
			size = *media.SizeKB << 10 //nolint:mnd // KB
		}
		return mediaFacts{bytes: int(size)}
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

func hasData(media *types.MediaContent) bool { return media.Data != nil && *media.Data != "" }

// keyOf returns the key of media's data or file, and false when it has neither.
func keyOf(media *types.MediaContent) (key mediaKey, ok bool) {
	if hasData(media) {
		size := base64.StdEncoding.DecodedLen(len(*media.Data))
		if size > maxMediaFile {
			return mediaKey{size: int64(size)}, true
		}
		return mediaKey{hash: maphash.String(mediaSeed, *media.Data), size: int64(size)}, true
	}
	if media.FilePath == nil {
		return mediaKey{}, false
	}
	info, err := os.Stat(*media.FilePath)
	if err != nil || !info.Mode().IsRegular() {
		return mediaKey{}, false
	}
	return mediaKey{maphash.String(mediaSeed, *media.FilePath), info.Size(), info.ModTime().UnixNano()}, true
}

// contents returns the bytes of media's data or file, or nil when it has none or they are
// too many.
func contents(media *types.MediaContent) []byte {
	if key, ok := keyOf(media); !ok || key.size > maxMediaFile {
		return nil
	}
	if hasData(media) {
		data, _ := base64.StdEncoding.DecodeString(*media.Data)
		return data
	}
	data, _ := os.ReadFile(*media.FilePath)
	return data
}

var (
	pdfPage         = regexp.MustCompile(`/Type\s*/Page\b`)
	pdfCount        = regexp.MustCompile(`/Count\s+(\d+)(\s+\d+\s+R\b)?`)
	pdfObjectStream = regexp.MustCompile(`/Type\s*/ObjStm[^\0]*?stream\r?\n`)
)

// pdfHeaderWithin is how far into a file readers look for a PDF's header.
const pdfHeaderWithin = 1024

// pdfPages returns the number of pages of a PDF: its page objects, in plain sight and in
// its compressed object streams, but no more than the page tree says there are, as a
// file that was edited can hold a page more than once. It is 0 when they cannot be read.
func pdfPages(data []byte) int {
	if !bytes.Contains(data[:min(len(data), pdfHeaderWithin)], []byte("%PDF-")) {
		return 0
	}
	pages, count := pdfPagesIn(data)
	left := int64(maxUnpacked)
	for _, at := range pdfObjectStream.FindAllIndex(data, -1) {
		packed, err := zlib.NewReader(bytes.NewReader(data[at[1]:]))
		if err != nil {
			continue
		}
		objects, _ := io.ReadAll(io.LimitReader(packed, left)) // what there is of a cut one
		p, c := pdfPagesIn(objects)
		pages, count = pages+p, max(count, c)
		if left -= int64(len(objects)); left <= 0 {
			break
		}
	}
	if count > 0 {
		pages = min(pages, count)
	}
	return pages
}

// pdfPagesIn returns the page objects in data, and the largest count of any tree in it:
// that of the pages, if not that of a longer table of contents.
func pdfPagesIn(data []byte) (pages, count int) {
	for _, m := range pdfCount.FindAllSubmatch(data, -1) {
		// Followed by "0 R", it is the number of the object that has the count.
		if n, err := strconv.Atoi(string(m[1])); err == nil && len(m[2]) == 0 {
			count = max(count, n)
		}
	}
	return len(pdfPage.FindAllIndex(data, -1)), count
}

// The header box of an MP4 file after its name: a version, two dates, and then the time
// scale and the length in it.
const (
	mp4ScaleAt    = 12
	mp4LengthAt   = 16
	mp4End        = 20
	mp4ScaleAtV1  = 20
	mp4LengthAtV1 = 24
	mp4EndV1      = 32
)

// headerSeconds returns the length a WAV or MP4 header gives, or 0 when it gives none or
// one that cannot be.
func headerSeconds(data []byte) float64 {
	seconds := wavSeconds(data)
	if seconds == 0 {
		seconds = mp4Seconds(data)
	}
	if seconds > maxMediaSeconds {
		return 0
	}
	return seconds
}

// Where a WAV file has its form, and how far after its name the format chunk has the
// bytes a second takes.
const (
	wavFormAt = 8
	wavRateAt = 16
	wavRateTo = 20
)

func wavSeconds(data []byte) float64 {
	if !bytes.HasPrefix(data, []byte("RIFF")) || !bytes.HasPrefix(data[min(len(data), wavFormAt):], []byte("WAVE")) {
		return 0
	}
	at := bytes.Index(data, []byte("fmt "))
	if at < 0 || len(data) < at+wavRateTo {
		return 0
	}
	rate := binary.LittleEndian.Uint32(data[at+wavRateAt:])
	if rate == 0 {
		return 0
	}
	return float64(len(data)-at-wavRateTo) / float64(rate)
}

func mp4Seconds(data []byte) float64 {
	_, box, ok := bytes.Cut(data, []byte("mvhd"))
	if !ok || len(box) < mp4EndV1 && (len(box) < mp4End || box[0] == 1) {
		return 0
	}
	scale, length := binary.BigEndian.Uint32(box[mp4ScaleAt:]), uint64(binary.BigEndian.Uint32(box[mp4LengthAt:]))
	unknown := uint64(math.MaxUint32)
	if box[0] == 1 {
		scale, length = binary.BigEndian.Uint32(box[mp4ScaleAtV1:]), binary.BigEndian.Uint64(box[mp4LengthAtV1:])
		unknown = math.MaxUint64
	}
	if scale == 0 || length == unknown {
		return 0
	}
	return float64(length) / float64(scale)
}
