package claude

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// cacheMarker is a cache breakpoint as it is marshaled into a block. Quotes in
// a message's own text are escaped, so its text never matches.
var cacheMarker = regexp.MustCompile(
	`,"cache_control":\{"type":"` + cacheTypeEphemeral + `"(,"ttl":"` + cacheTTLHour + `")?\}`)

// urlQuery is the query of a media URL as it is marshaled into a block's source.
// Claude compares the file, and a stored file is signed again for every request.
var urlQuery = regexp.MustCompile(`("source":\{"type":"url","url":"[^"?]*)\?[^"]*`)

// thinkingPrefix identifies everything Claude read before the reply that follows
// messages: the system prompt, the tools and the messages. Claude's newer models
// refuse a thinking block that comes back after any of it has changed
// (https://platform.claude.com/docs/en/build-with-claude/preserved-thinking/prefix-checks).
// Cache breakpoints and other thinking blocks are no part of it.
func thinkingPrefix(request *claudeRequest, messages []claudeToolMessage) string {
	read := make([]claudeToolMessage, len(messages))
	for i, m := range messages {
		read[i] = claudeToolMessage{Role: m.Role}
		for _, block := range m.Content {
			if _, thinking := prefixOf(block); !thinking {
				read[i].Content = append(read[i].Content, block)
			}
		}
	}
	raw, err := json.Marshal([]any{request.System, request.Tools, read})
	if err != nil {
		return "" // the request itself cannot be marshaled either
	}
	raw = urlQuery.ReplaceAll(cacheMarker.ReplaceAll(raw, nil), []byte("$1"))
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// prefixOf returns the thinkingPrefix block was produced after, and whether it
// is a thinking block at all.
func prefixOf(block any) (prefix string, thinking bool) {
	switch b := block.(type) {
	case claudeThinkingBlock:
		return b.prefix, true
	case claudeRedactedThinkingBlock:
		return b.prefix, true
	}
	return "", false
}

// dropStaleThinking removes from request the thinking whose prefix is no longer
// what it was. Thinking with no recorded prefix, from a conversation saved by an
// earlier version, is kept, and so is that of a model that takes a thinking
// budget: those models check nothing.
func dropStaleThinking(request *claudeRequest) {
	messages, ok := request.Messages.([]claudeToolMessage)
	if !ok || request.Thinking == nil || request.Thinking.Type == thinkingTypeEnabled {
		return
	}
	for i := range messages {
		messages[i].Content = slices.DeleteFunc(messages[i].Content, func(block any) bool {
			prefix, thinking := prefixOf(block)
			return thinking && prefix != "" && prefix != thinkingPrefix(request, messages[:i])
		})
	}
}

// bindThinking records on rt's blocks the prefix they were produced after.
func bindThinking(rt *types.ReasoningTrace, prefix string) {
	if rt == nil {
		return
	}
	for i := range rt.Opaque {
		rt.Opaque[i].Ref = prefix
	}
}

// requestPrefix is the thinkingPrefix of the reply to request.
func requestPrefix(request *claudeRequest) string {
	messages, _ := request.Messages.([]claudeToolMessage)
	return thinkingPrefix(request, messages)
}
