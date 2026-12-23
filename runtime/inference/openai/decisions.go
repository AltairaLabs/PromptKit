package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	provbase "github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
)

// The values of Config.APIMode, and of additional_config.api_mode.
const (
	// APIModeDecisions asks through OpenAI's Decisions API (/v1/decisions),
	// which answers a question about a conversation with the probability of each
	// choice.
	APIModeDecisions = "decisions"
	// APIModeCompletions reads the probabilities from the logprobs of a
	// one-token chat completion.
	APIModeCompletions = "completions"

	decisionsPath = "/decisions"
	// questionChoice and questionName are the type and name of the one question
	// a request asks.
	questionChoice = "choice"
	questionName   = "label"
	// answerRefusal is the type of an answer the model declined to give.
	answerRefusal = "refusal"
)

func checkAPIMode(mode string) error {
	switch mode {
	case "", APIModeDecisions, APIModeCompletions:
		return nil
	}
	return fmt.Errorf("inference: api_mode %q is not %s or %s", mode, APIModeDecisions, APIModeCompletions)
}

// usesDecisions reports whether model is asked through the Decisions API: when
// the config says so, or by default on OpenAI's own API. Its GPT-4 and GPT-3.5
// models are not served there, and are the last that take the chat request.
func (p *Provider) usesDecisions(model string) bool {
	if p.apiMode != "" {
		return p.apiMode == APIModeDecisions
	}
	model = strings.TrimPrefix(model, "ft:") // a fine-tuned model names its base
	return provbase.IsVendorHost(p.baseURL, "openai.com") &&
		!strings.HasPrefix(model, "gpt-4") && !strings.HasPrefix(model, "gpt-3.5")
}

type decisionRequest struct {
	Model     string             `json:"model"`
	Input     []chatMessage      `json:"input"`
	Questions []decisionQuestion `json:"questions"`
}

type decisionQuestion struct {
	Type         string           `json:"type"`
	Name         string           `json:"name"`
	Instructions string           `json:"instructions"`
	Choices      []decisionChoice `json:"choices"`
}

type decisionChoice struct {
	Value string `json:"value"`
}

type decisionResponse struct {
	Model   string `json:"model"`
	Answers []struct {
		Type          string `json:"type"`
		Probabilities []struct {
			Value       string  `json:"value"`
			Probability float64 `json:"probability"`
		} `json:"probabilities"`
	} `json:"answers"`
	Usage struct {
		InputTokens int `json:"input_tokens"`
	} `json:"usage"`
}

// newDecisionRequest builds the request decide sends.
func newDecisionRequest(model string, req inference.Request) decisionRequest {
	question := decisionQuestion{Type: questionChoice, Name: questionName, Instructions: instructions(req)}
	for _, label := range req.Labels {
		question.Choices = append(question.Choices, decisionChoice{Value: label})
	}
	input := make([]chatMessage, len(req.Inputs))
	for i := range req.Inputs {
		m := &req.Inputs[i]
		role := m.Role
		if role != "assistant" && role != roleSystem {
			// A tool result has no call to match here, so it goes as text.
			role = roleUser
		}
		input[i] = chatMessage{Role: role, Content: m.GetContent()}
	}
	return decisionRequest{Model: model, Input: input, Questions: []decisionQuestion{question}}
}

// decide asks one choice question: the conversation is the evidence, the prompt
// the instructions and the labels the choices. A model that refuses to judge
// returns no scores and no error, as a chat answer that is not a label does.
func (p *Provider) decide(ctx context.Context, model string, req inference.Request) (inference.Response, error) {
	payload, err := p.post(ctx, decisionsPath, newDecisionRequest(model, req))
	if err != nil {
		var httpErr *providers.ProviderHTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
			return inference.Response{}, fmt.Errorf("inference: %q was asked through OpenAI's Decisions API, "+
				"which serves gpt-6-luna; additional_config.api_mode: completions uses chat completions: %w", model, err)
		}
		return inference.Response{}, err
	}
	var decoded decisionResponse
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return inference.Response{}, fmt.Errorf("inference: decode response: %w", err)
	}
	if decoded.Model != "" {
		model = decoded.Model
	}
	out := inference.Response{Model: model, Raw: string(payload),
		Usage: inference.Usage{InputTokens: decoded.Usage.InputTokens}}
	if len(decoded.Answers) > 0 && decoded.Answers[0].Type == answerRefusal {
		return out, nil
	}
	if len(decoded.Answers) == 0 || len(decoded.Answers[0].Probabilities) == 0 {
		return inference.Response{}, errors.New("inference: the decision has no answer")
	}
	probabilities := decoded.Answers[0].Probabilities
	scores := make([]inference.LabelScore, len(probabilities))
	for i, pr := range probabilities {
		scores[i] = inference.LabelScore{Label: pr.Value, Score: pr.Probability}
	}
	sort.SliceStable(scores, func(i, j int) bool { return scores[i].Score > scores[j].Score })
	out.Scores = scores
	return out, nil
}
