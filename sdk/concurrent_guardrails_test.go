package sdk

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals/handlers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
)

// gatheringJudge answers a call once want calls are waiting for it, and fails the ones
// about fails. A call about slow waits for its context.
type gatheringJudge struct {
	want        int
	fails, slow string

	mu      sync.Mutex
	waiting int
	open    chan struct{}
}

func (j *gatheringJudge) Judge(ctx context.Context, opts handlers.JudgeOpts) (*handlers.JudgeResult, error) {
	j.mu.Lock()
	if j.open == nil {
		j.open = make(chan struct{})
	}
	mine := j.open
	if j.waiting++; j.waiting == j.want {
		j.waiting, j.open = 0, nil
		close(mine)
	}
	j.mu.Unlock()
	select {
	case <-mine:
	case <-time.After(3 * time.Second):
		return &handlers.JudgeResult{Passed: false, Score: 0, Reasoning: "asked alone"}, nil
	}
	if j.slow != "" && strings.Contains(opts.Criteria, j.slow) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if j.fails != "" && strings.Contains(opts.Criteria, j.fails) {
		return &handlers.JudgeResult{Passed: false, Score: 0, Reasoning: "no"}, nil
	}
	return &handlers.JudgeResult{Passed: true, Score: 1}, nil
}

// A prompt's judged guardrails are asked at the same time, on the reply and on the input,
// and the first in order that fails blocks the turn. Each check that starts ends once.
func TestJudgedGuardrails_AreAskedTogether(t *testing.T) {
	pack := func(direction string) string {
		var validators []string
		for _, about := range []string{"one", "two", "three", "four"} {
			validators = append(validators, `{"id": "`+about+`", "type": "llm_judge", "enabled": true, "fail_on_violation": true,
				"message": "blocked by `+about+`", "params": {"criteria": "`+about+`", "direction": "`+direction+`"}}`)
		}
		return `{"id": "g", "name": "g", "version": "v1.0.0", "template_engine": {"version": "v1", "syntax": "{{variable}}"},
			"prompts": {"chat": {"id": "chat", "name": "chat", "version": "v1.0.0", "system_template": "Help.",
				"validators": [` + strings.Join(validators, ",") + `]}}}`
	}
	for _, direction := range []string{"input", "output"} {
		for name, tc := range map[string]struct {
			fails, slow, want string
			failed            int
			canceled          bool
		}{
			"all pass":   {want: "Mock response"},
			"one blocks": {fails: "two", slow: "three", want: "blocked by two", failed: 1, canceled: true},
		} {
			t.Run(direction+"/"+name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "g.pack.json")
				require.NoError(t, os.WriteFile(path, []byte(pack(direction)), 0o600))
				bus := events.NewEventBus()
				t.Cleanup(bus.Close)
				var mu sync.Mutex
				started, ended := map[string]bool{}, map[string]events.EventType{}
				bus.SubscribeAll(func(e *events.Event) {
					data, ok := e.Data.(*events.ValidationEventData)
					if !ok {
						return
					}
					mu.Lock()
					defer mu.Unlock()
					if e.Type == events.EventValidationStarted {
						started[data.ValidationID] = true
						return
					}
					assert.Empty(t, ended[data.ValidationID], "a check ends once")
					ended[data.ValidationID] = e.Type
				})
				judge := &gatheringJudge{want: 4, fails: tc.fails, slow: tc.slow}
				conv, err := Open(path, "chat", WithProvider(mock.NewProvider("m", "m", false)), WithEventBus(bus),
					WithJudgeProvider(judge))
				require.NoError(t, err)
				t.Cleanup(func() { _ = conv.Close() })
				resp, err := conv.Send(boundedContext(t), "hello")
				require.NoError(t, err)
				assert.Contains(t, resp.Text(), tc.want)
				for _, v := range resp.Validations() {
					assert.NotContains(t, v.Details, "validation_id")
				}

				assert.Eventually(t, func() bool {
					mu.Lock()
					defer mu.Unlock()
					return len(started) == 4 && len(ended) == 4
				}, 2*time.Second, 5*time.Millisecond)
				mu.Lock()
				defer mu.Unlock()
				assert.Equal(t, tc.failed, countOf(ended, events.EventValidationFailed))
				assert.Equal(t, tc.canceled, countOf(ended, events.EventValidationCanceled) > 0)
			})
		}
	}
}

func countOf(ended map[string]events.EventType, kind events.EventType) (n int) {
	for _, k := range ended {
		if k == kind {
			n++
		}
	}
	return n
}
