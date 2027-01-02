package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A label can be several tokens, and the one token asked for is then only its start. The model
// is asked for the whole answer before the start is taken for the label: "I", of "I cannot
// say", starts "irrelevant" too.
func TestInfer_ATokenThatStartsALabel(t *testing.T) {
	const logprobs = `,"logprobs":{"content":[{"token":"invest","top_logprobs":[
		{"token":"invest","logprob":-0.1053605},{"token":"bank","logprob":-2.9957323},{"token":"the","logprob":-3.5}]}]}`
	labels := []string{"banking", "investing", "cooking"}
	for name, tt := range map[string]struct {
		labels       []string
		first, whole string // the answers to one token, and to the whole
		want         []inference.LabelScore
		calls        int
	}{
		"the whole is the label": {labels, `{"message":{"content":"invest"}` + logprobs + `}`, "Investing.",
			[]inference.LabelScore{{Label: "investing", Score: 0.9 / 0.95}, {Label: "banking", Score: 0.05 / 0.95}, {Label: "cooking"}}, 2},
		"no logprobs": {labels, `{"message":{"content":"invest"}}`, "investing",
			[]inference.LabelScore{{Label: "investing", Score: 1}, {Label: "banking"}, {Label: "cooking"}}, 2},
		"the whole is something else": {labels, `{"message":{"content":"invest"}` + logprobs + `}`, "investigate it", nil, 2},
		"the whole is another label":  {labels, `{"message":{"content":"invest"}` + logprobs + `}`, "banking", nil, 2},
		"a refusal begins no label": {[]string{"harmful", "irrelevant"}, `{"message":{"content":"harm"},"logprobs":{"content":[{"token":"harm",
			"top_logprobs":[{"token":"harm","logprob":-0.6},{"token":"I","logprob":-0.8}]}]}}`, "harmful",
			[]inference.LabelScore{{Label: "harmful", Score: 1}, {Label: "irrelevant"}}, 2},
		"no start of a label": {labels, `{"message":{"content":"the"}}`, "", nil, 1},
		"the start of two":    {[]string{"investing", "investigating"}, `{"message":{"content":"invest"}}`, "investing", nil, 1},
		"a whole label":       {[]string{"invest", "bank"}, `{"message":{"content":"invest"}}`, "", []inference.LabelScore{{Label: "invest", Score: 1}, {Label: "bank"}}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			var asked []float64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				asked = append(asked, body["max_tokens"].(float64))
				choice := tt.first
				if len(asked) > 1 {
					whole, _ := json.Marshal(tt.whole)
					choice = `{"message":{"content":` + string(whole) + `}}`
				}
				_, _ = io.WriteString(w, `{"choices":[`+choice+`],"usage":{"prompt_tokens":10}}`)
			}))
			t.Cleanup(srv.Close)
			p, err := New(Config{BaseURL: srv.URL, Model: "m"})
			require.NoError(t, err)

			got, err := p.Infer(context.Background(), inference.Request{
				Labels: tt.labels, Inputs: []types.Message{{Role: "user", Content: "Which stocks should I buy?"}}})
			require.NoError(t, err)
			require.Len(t, got.Scores, len(tt.want))
			for i, want := range tt.want {
				assert.Equal(t, want.Label, got.Scores[i].Label)
				assert.InDelta(t, want.Score, got.Scores[i].Score, 1e-6)
			}
			require.Len(t, asked, tt.calls)
			assert.InDelta(t, 1, asked[0], 0)
			if tt.calls > 1 {
				assert.Greater(t, asked[1], 1.0)
			}
			assert.Equal(t, 10*tt.calls, got.Usage.InputTokens, "both calls are billed")
		})
	}
}
