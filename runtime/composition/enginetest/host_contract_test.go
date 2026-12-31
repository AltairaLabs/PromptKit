package enginetest_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/enginetest"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
)

// outcome is how one attempt ended. One that has not ended was begun by a host
// that is gone, since each resume opens a new one.
type outcome struct {
	ended  bool
	output json.RawMessage
	failed string
	budget bool // failed at a resource limit
	final  bool // failed for good
}

// replayed is a recorded failure. It matches what the original did.
type replayed struct{ e *outcome }

func (r replayed) Error() string      { return r.e.failed }
func (r replayed) NonRetryable() bool { return r.e.final }
func (r replayed) Is(target error) bool {
	return r.e.budget && target == limits.ErrBudgetExhausted
}

// journal is storage that outlives a host: every attempt's outcome, by run and
// attempt key.
type journal struct {
	mu      sync.Mutex
	entries map[string]*outcome
}

// journalHost is the smallest host that keeps the contract. broken names a rule
// it drops.
// forgetsStarts is a host that does not say which attempts were started.
const forgetsStarts = "does not say what was started"

type journalHost struct {
	journal *journal
	broken  string
}

func (h *journalHost) Run(
	ctx context.Context, runID string, comp *composition.Composition, input json.RawMessage, work engine.AttemptExecutor,
) (json.RawMessage, error) {
	if h.broken == "shares runs" {
		runID = ""
	}
	eng := engine.NewForAttempts(func(ctx context.Context, a *engine.Attempt) (json.RawMessage, error) {
		key := runID + "/" + a.Key()
		if h.broken == "ignores the attempt number" {
			key = runID + "/" + a.Step.ID
		}
		h.journal.mu.Lock()
		e := h.journal.entries[key]
		if e == nil {
			e = &outcome{}
			h.journal.entries[key] = e
			h.journal.mu.Unlock()
			return h.do(ctx, a, e, work)
		}
		defer h.journal.mu.Unlock()
		switch {
		case e.ended && e.failed != "":
			if h.broken == forgetsStarts {
				// The other iterations get ahead of the failure, on any machine.
				h.journal.mu.Unlock()
				time.Sleep(time.Millisecond)
				h.journal.mu.Lock()
			}
			return nil, replayed{e}
		case e.ended:
			return e.output, nil
		case h.broken == "runs an interrupted attempt again":
			return work(ctx, a)
		default:
			return nil, engine.ErrInterrupted
		}
	}, nil)
	if h.broken != forgetsStarts {
		eng.SetStarted(func(key string) bool {
			h.journal.mu.Lock()
			defer h.journal.mu.Unlock()
			return h.journal.entries[runID+"/"+key] != nil
		})
	}
	return eng.Execute(ctx, comp, input)
}

func (h *journalHost) do(
	ctx context.Context, a *engine.Attempt, e *outcome, work engine.AttemptExecutor,
) (json.RawMessage, error) {
	out, err := work(ctx, a)
	h.journal.mu.Lock()
	defer h.journal.mu.Unlock()
	switch {
	case errors.Is(err, engine.ErrStepPending):
		h.forget(e) // asked for again on resume
	case ctx.Err() != nil:
		// This host is dead: nothing it does is stored.
	case err != nil && h.broken != "forgets failures":
		e.ended, e.failed = true, err.Error()
		if h.broken != "keeps only the text of a failure" {
			var nr engine.NonRetryable
			e.final = errors.As(err, &nr) && nr.NonRetryable()
			e.budget = errors.Is(err, limits.ErrBudgetExhausted)
		}
	case err != nil:
		h.forget(e)
	case h.broken == "forgets outputs":
		h.forget(e)
	case h.broken == "stores the wrong output":
		e.ended, e.output = true, json.RawMessage(`"wrong"`)
	default:
		e.ended, e.output = true, out
	}
	return out, err
}

func (h *journalHost) forget(e *outcome) {
	for k, v := range h.journal.entries {
		if v == e {
			delete(h.journal.entries, k)
		}
	}
}

func opener(broken string) enginetest.Open {
	j := &journal{entries: map[string]*outcome{}}
	return func() (enginetest.Host, error) { return &journalHost{journal: j, broken: broken}, nil }
}

func TestRunHostContract(t *testing.T) {
	storages := 0
	enginetest.RunHostContract(t, func(*testing.T) enginetest.Open {
		storages++
		return opener("")
	})
	if want := len(enginetest.HostChecks()); storages != want {
		t.Errorf("%d checks got storage of their own, want %d", storages, want)
	}
}

// Each rule of the contract is one the suite notices the lack of.
func TestHostChecks_CatchABrokenHost(t *testing.T) {
	const (
		waits  = "a run that waits resumes where it was"
		failed = "a failed attempt stays failed after a resume"
		during = "a crash during any attempt"
		ends   = "a crash as any attempt ends"
		cut    = "an interrupted step without retry fails"
		stays  = "a failure that must not be retried stays one"
		over   = "a failed foreach starts nothing more"
		apart  = "runs do not share outcomes"
	)
	for broken, want := range map[string][]string{
		"forgets outputs":                   {waits, failed, during, ends},
		"forgets failures":                  {failed, stays},
		"keeps only the text of a failure":  {stays},
		"stores the wrong output":           {waits, failed, during, ends},
		"runs an interrupted attempt again": {during, ends, cut},
		"ignores the attempt number":        {failed, during, ends},
		forgetsStarts:                       {over},
		"shares runs":                       {during, ends, apart},
	} {
		t.Run(broken, func(t *testing.T) {
			got := map[string]bool{}
			for _, c := range enginetest.HostChecks() {
				got[c.Name] = c.Run(opener(broken)) != nil
			}
			for _, name := range want {
				if !got[name] {
					t.Errorf("%q passed", name)
				}
			}
		})
	}
}
