package openai

import (
	"context"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
)

// wholeLabelTokens is room for any label, in the second question of wholeAnswer.
const wholeLabelTokens = 32

// unconfirmedStart is the least a token has to have of a label that the model did not answer
// with, to count toward it: "I" may begin "irrelevant", or a refusal.
const unconfirmedStart = 3

// startedBy is the index of the one label that token begins, or -1 when it begins none, or
// several.
func startedBy(token string, labels []string) int {
	start, found := normalizeAnswer(token), -1
	if start == "" {
		return -1
	}
	for i, label := range labels {
		if !strings.HasPrefix(strings.ToLower(label), start) {
			continue
		}
		if found >= 0 {
			return -1
		}
		found = i
	}
	return found
}

// onlyBegins reports whether answer begins one label and is not yet enough to be taken for it.
func onlyBegins(answer string, labels []string) bool {
	i := startedBy(answer, labels)
	answer = normalizeAnswer(answer)
	return i >= 0 && !strings.EqualFold(answer, labels[i]) && !isLabelToken(answer, labels)
}

// wholeAnswer scores a request whose one token, in first, only begins a label. The token alone
// does not say that the model went on to the label, so the model is asked again with room for
// all of it. Any answer but that label has no scores.
func (p *Provider) wholeAnswer(
	ctx context.Context, model string, req inference.Request, first *completion,
) (inference.Response, error) {
	second, err := p.complete(ctx, model, req, wholeLabelTokens)
	if err != nil {
		return inference.Response{}, err
	}
	out := inference.Response{Model: model, Raw: second.text, Usage: inference.Usage{
		InputTokens: first.usage.InputTokens + second.usage.InputTokens,
	}}
	answer, confirmed := normalizeAnswer(second.text), startedBy(first.raw, req.Labels)
	if !strings.EqualFold(answer, req.Labels[confirmed]) {
		return out, nil
	}
	if !first.hasLogprobs {
		out.Scores, err = answerScores(answer, req.Labels)
		return out, err
	}
	out.Scores, err = distribution(first.top, req.Labels, func(token string, labels []string) int {
		i := startedBy(token, labels)
		if i != confirmed && len(normalizeAnswer(token)) < unconfirmedStart {
			return -1
		}
		return i
	})
	return out, err
}
