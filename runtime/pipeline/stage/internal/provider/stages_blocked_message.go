package provider

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// BlockedMessage is a guardrail firing whose message is about to replace a
// turn, as a BlockedMessageFunc is given it.
type BlockedMessage struct {
	// ValidatorType is the firing check's type ("banned_words"); empty for a
	// hook that names none.
	ValidatorType string
	// ValidatorID is the pack validator's id, when it declares one.
	ValidatorID string
	// Direction is hooks.DirectionInput or hooks.DirectionOutput.
	Direction string
	// Reason is the check's explanation of the firing. It can describe the
	// policy, so it is not shown unless the function puts it in its text.
	Reason string
	// Text is the message the guardrail chose: the validator's message_template
	// filled in, else its message, else the check's own replacement, else the
	// default blocked message.
	Text string
	// TurnIndex is the 0-based index of the turn the firing belongs to: 0 for
	// the conversation's first turn, on the text, VAD and realtime paths alike.
	TurnIndex int
	// Caller is who the conversation acts for (ProviderConfig.Caller).
	Caller types.Caller
}

// BlockedMessageFunc chooses the text of a blocked message: what replaces the
// turn, is shown to the caller, stored, and spoken by a cue. An empty return
// keeps b.Text, as does a panic. On a realtime session (DuplexProviderStage)
// it is given at most the cue stage's OnDemandBudget (1.5s by default; its ctx
// is canceled then) before b.Text is used, so it cannot stall the session's
// output.
type BlockedMessageFunc func(ctx context.Context, b BlockedMessage) string

// BlockedMessageDetail is the ValidationResult.Details key that records the
// text a BlockedMessageFunc, or else a message template, gave a firing. The
// guardrail's own replacement, if any, stays under its own key.
const BlockedMessageDetail = "blocked_message"

// blockedMessagePanicOnce logs the first panic of a BlockedMessageFunc.
var blockedMessagePanicOnce sync.Once

// BlockedFiring is a firing that blocks a turn with text.
type BlockedFiring struct {
	Decision  *hooks.Decision
	Direction string
	Text      string
	Variables map[string]string // the prompt's, for the decision's MessageTemplate
	Turn      int
	Caller    types.Caller
}

// ChooseBlockedText is the text firing f blocks a turn with: fn's choice, or
// the firing's own when fn is nil, returns "", panics, or (with timeout > 0)
// has not returned within timeout. The firing's own is its decision's
// MessageTemplate filled in, else f.Text. A choice or a filled-in template is
// recorded in the decision's metadata under BlockedMessageDetail, so a
// validation built from it afterwards carries it.
func ChooseBlockedText(ctx context.Context, fn BlockedMessageFunc, timeout time.Duration, f BlockedFiring) string {
	var id string
	if decl, ok := f.Decision.Metadata[hooks.MetadataKeyValidatorDeclaration].(*packspec.Validator); ok && decl != nil {
		id = decl.ID
	}
	if text, ok := fillTemplate(&f, id); ok {
		f.Text = text
		recordBlockedText(f.Decision, text)
	}
	if fn == nil {
		return f.Text
	}
	b := BlockedMessage{
		Direction: f.Direction, Reason: f.Decision.Reason, Text: f.Text, TurnIndex: f.Turn, Caller: f.Caller,
	}
	b.ValidatorType, _ = f.Decision.Metadata["validator_type"].(string)
	b.ValidatorID = id
	chosen := callBlockedMessage(ctx, fn, timeout, b)
	if chosen == "" {
		return f.Text
	}
	recordBlockedText(f.Decision, chosen)
	return chosen
}

// recordBlockedText puts text in d's metadata, for the validation built from it.
func recordBlockedText(d *hooks.Decision, text string) {
	// A copy: the hook that returned the decision may hold its map.
	meta := make(map[string]any, len(d.Metadata)+1)
	maps.Copy(meta, d.Metadata)
	meta[BlockedMessageDetail] = text
	d.Metadata = meta
}

// placeholder is where a message template takes a value, as in a prompt template.
var placeholder = regexp.MustCompile(`\{\{([^{}]+)\}\}`)

// templatesLogged holds the templates that were logged for a missing value.
var templatesLogged sync.Map

// fillTemplate fills in the decision's MessageTemplate. It reports false when there is none,
// it takes a value there is none for, or nothing but space comes of it. Each placeholder is filled in once, unlike in a
// prompt: a reason or a variable may hold what a caller or a model wrote, and must not
// bring in another variable.
func fillTemplate(f *BlockedFiring, validatorID string) (string, bool) {
	template := f.Decision.MessageTemplate
	if template == "" {
		return "", false
	}
	var missing []string
	text := placeholder.ReplaceAllStringFunc(template, func(p string) string {
		name := p[2 : len(p)-2]
		value, ok := f.Variables[name]
		switch name {
		case "reason":
			value, ok = f.Decision.Reason, f.Decision.Reason != ""
		case "validator_id":
			value, ok = validatorID, validatorID != ""
		}
		if !ok {
			missing = append(missing, name)
		}
		return value
	})
	if len(missing) == 0 && strings.TrimSpace(text) != "" {
		return text, true
	}
	if _, logged := templatesLogged.LoadOrStore(template, true); !logged {
		logger.Warn("guardrail message_template: a value is missing, or all are empty; the guardrail's message is used",
			"validator_id", validatorID, "missing", missing)
	}
	return "", false
}

// callBlockedMessage calls fn, "" when it panics or, with timeout > 0, when it
// has not returned within timeout (its context is then canceled).
func callBlockedMessage(ctx context.Context, fn BlockedMessageFunc, timeout time.Duration, b BlockedMessage) string {
	if timeout <= 0 {
		return safeBlockedMessage(ctx, fn, b)
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	got := make(chan string, 1)
	go func() { got <- safeBlockedMessage(cctx, fn, b) }()
	select {
	case text := <-got:
		return text
	case <-cctx.Done():
		logger.Warn("blocked message: the host's function did not return in time; the guardrail's message is used",
			"timeout", timeout, "validator_type", b.ValidatorType)
		return ""
	}
}

// safeBlockedMessage is fn's text, "" when it panics.
func safeBlockedMessage(ctx context.Context, fn BlockedMessageFunc, b BlockedMessage) (text string) {
	defer func() {
		if r := recover(); r != nil {
			text = ""
			blockedMessagePanicOnce.Do(func() {
				logger.Error("blocked message: the host's function panicked; the guardrail's message is used",
					"panic", fmt.Sprint(r))
			})
		}
	}()
	return fn(ctx, b)
}

// replacedText reports whether enforced replaces original rather than keeping
// a prefix of it (a truncation, or content left unchanged): only a replacement
// is a blocked message. The same rule decides whether a streamed reply is
// judged again on completion.
func replacedText(original, enforced string) bool {
	return !strings.HasPrefix(original, enforced)
}
