package inbox

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

func number(t *testing.T) *tools.JSONSchema {
	t.Helper()
	s, err := tools.CompileJSONSchema(json.RawMessage(`{"type": "number"}`))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// rejected checks that d is, with want in the reason.
func rejected(t *testing.T, b *Inbox, d Delivery, want string) {
	t.Helper()
	if err := b.Deliver(&d); !errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), want) {
		t.Errorf("Deliver(%+v) = %v, want a rejection with %q", d, err, want)
	}
}

func accepted(t *testing.T, b *Inbox, d Delivery) {
	t.Helper()
	if err := b.Deliver(&d); err != nil {
		t.Errorf("Deliver(%+v) = %v, want it accepted", d, err)
	}
}

func waits(t *testing.T, b *Inbox, run string, w Wait, want string) {
	t.Helper()
	payload, ok := b.Await(run, w)
	if string(payload) != want || ok != (want != "") {
		t.Errorf("Await(%s, %s) = %s, %v, want %q", run, w.Step, payload, ok, want)
	}
}

func TestInbox_Deliver(t *testing.T) {
	var b Inbox
	rejected(t, &b, Delivery{ID: "1", Event: "e", Payload: json.RawMessage(`1`)}, `no step waits for "e"`)
	b.Open("r", nil)
	one, two := Wait{Step: "a[1]", Event: "e", Schema: number(t)}, Wait{Step: "a[2]", Event: "e", Schema: number(t)}
	waits(t, &b, "r", one, "")
	waits(t, &b, "r", two, "")
	waits(t, &b, "other", two, "")

	rejected(t, &b, Delivery{ID: "1", Event: "e", Payload: json.RawMessage(`1`)}, `2 steps wait for "e"`)
	rejected(t, &b, Delivery{ID: "1", Event: "e", Step: "a[3]", Payload: json.RawMessage(`1`)}, `step "a[3]" does not wait for "e"`)
	rejected(t, &b, Delivery{ID: "1", Event: "e", Step: "a[2]"}, `"e" has no payload`)
	rejected(t, &b, Delivery{ID: "1", Event: "e", Step: "a[2]", Payload: json.RawMessage(`"x"`)}, `schema of step "a[2]"`)
	for _, d := range []Delivery{{Event: "e"}, {ID: "1"}} {
		if err := b.Deliver(&d); err == nil || errors.Is(err, ErrRejected) {
			t.Errorf("Deliver(%+v) = %v, want an error that is no rejection", d, err)
		}
	}

	payload := json.RawMessage(`2`)
	accepted(t, &b, Delivery{ID: "1", Event: "e", Step: "a[2]", Payload: payload})
	payload[0] = '9'
	waits(t, &b, "r", two, "2")
	accepted(t, &b, Delivery{ID: "1", Event: "e", Payload: json.RawMessage(`7`)}) // a repeat, for no other step
	waits(t, &b, "r", one, "")
	rejected(t, &b, Delivery{ID: "2", Event: "e", Step: "a[2]", Payload: json.RawMessage(`3`)}, `step "a[2]" does not wait`)
	accepted(t, &b, Delivery{ID: "1", Event: "e", Step: "a[1]", Payload: json.RawMessage(`4`)}) // its own step
	want := map[string]Accepted{
		"a[1]": {ID: "1", Event: "e", Payload: json.RawMessage(`4`)},
		"a[2]": {ID: "1", Event: "e", Payload: json.RawMessage(`2`)},
	}
	if got := b.Accepted("r"); !reflect.DeepEqual(got, want) {
		t.Errorf("Accepted = %v, want %v", got, want)
	}
	if got := b.Accepted("other"); got != nil {
		t.Errorf("Accepted of another run = %v", got)
	}
}

func TestInbox_Runs(t *testing.T) {
	var b Inbox
	if !b.Empty() {
		t.Error("a new inbox is not empty")
	}
	w := Wait{Step: "s", Event: "e", Schema: number(t)}
	other := Wait{Step: "o", Event: "o", Schema: number(t)}
	one := json.RawMessage(`1`)
	b.Open("r", map[string]Accepted{"s": {ID: "1", Event: "e", Payload: one}})
	if b.Empty() {
		t.Error("an inbox with a run is empty")
	}
	waits(t, &b, "r", w, "1")
	waits(t, &b, "r", other, "")
	b.Open("r", map[string]Accepted{"s": {ID: "2", Event: "e", Payload: json.RawMessage(`2`)}})
	waits(t, &b, "r", w, "1") // what was accepted stays

	b.Keep("older", true)
	b.Discard("older")
	rejected(t, &b, Delivery{ID: "3", Event: "o", Run: "older", Payload: one}, `no step waits for "o"`)
	accepted(t, &b, Delivery{ID: "3", Event: "o", Run: "r", Payload: one})
	waits(t, &b, "r", Wait{Step: "late", Event: "l", Schema: number(t)}, "")
	b.Keep("r", false)
	b.Keep("r", true)
	rejected(t, &b, Delivery{ID: "4", Event: "l", Payload: one}, `no step waits for "l"`)

	// The next run has none of it, but a repeat is one still.
	b.Open("next", nil)
	if got := b.Accepted("next"); len(got) != 0 {
		t.Errorf("the next run has the events of the one before: %v", got)
	}
	waits(t, &b, "next", other, "")
	accepted(t, &b, Delivery{ID: "3", Event: "o", Payload: one})
	rejected(t, &b, Delivery{ID: "3", Event: "o", Run: "older", Payload: one}, `no step waits for "o"`)
	waits(t, &b, "next", other, "")
}

// A run that fails before it is stored gives way to the one it took over from, with
// what that one had been given. One that was stored does not.
func TestInbox_DiscardedRun(t *testing.T) {
	w := Wait{Step: "s", Event: "e", Schema: number(t)}
	for name, stored := range map[string]bool{"failed": false, "stored": true} {
		var b Inbox
		b.Open("a", nil)
		waits(t, &b, "a", w, "")
		b.Keep("a", false)
		accepted(t, &b, Delivery{ID: "1", Event: "e", Payload: json.RawMessage(`1`)})
		b.Open("b", nil)
		waits(t, &b, "b", w, "")
		if stored {
			b.Keep("b", false)
		}
		b.Discard("b")
		rejected(t, &b, Delivery{ID: "2", Event: "e", Payload: json.RawMessage(`2`)}, `no step waits for "e"`)
		if got := len(b.Accepted("a")); (got == 1) == stored {
			t.Errorf("%s: run a has %d events", name, got)
		}
	}
}

// Restore replaces what waits by what the history says, without a step that has been
// given its event since.
func TestInbox_Restore(t *testing.T) {
	var b Inbox
	w, other := Wait{Step: "s", Event: "e", Schema: number(t)}, Wait{Step: "o", Event: "o", Schema: number(t)}
	one := json.RawMessage(`1`)
	b.Restore("r", []Wait{w, other})
	accepted(t, &b, Delivery{ID: "1", Event: "e", Payload: one})
	b.Restore("r", []Wait{w})
	rejected(t, &b, Delivery{ID: "2", Event: "e", Payload: one}, `no step waits for "e"`)
	rejected(t, &b, Delivery{ID: "2", Event: "o", Payload: one}, `no step waits for "o"`)
	waits(t, &b, "r", w, "1")
	b.Restore("r", []Wait{other})
	b.Restore("", nil)
	rejected(t, &b, Delivery{ID: "2", Event: "o", Payload: one}, `no step waits for "o"`)
	if b.Accepted("r") != nil {
		t.Error("the run is still there")
	}
}

func TestStepWait(t *testing.T) {
	step := &composition.Step{ID: "s", Event: "e", PayloadSchema: "p.json"}
	resolve := func(raw string, err error) func(string) (json.RawMessage, error) {
		return func(path string) (json.RawMessage, error) {
			if path != "p.json" {
				t.Errorf("resolved %q", path)
			}
			return json.RawMessage(raw), err
		}
	}
	gone := errors.New("gone")
	w, err := StepWait(step, resolve(`{"type": "number"}`, nil))
	if err != nil || w.Step != "s" || w.Event != "e" || w.Schema.Validate(json.RawMessage(`"x"`)) == nil {
		t.Errorf("StepWait = %+v, %v", w, err)
	}
	if _, err := StepWait(step, resolve("", gone)); !errors.Is(err, gone) {
		t.Errorf("err = %v, want %v", err, gone)
	}
	for want, r := range map[string]func(string) (json.RawMessage, error){
		`payload_schema "p.json": there is nothing to read it with`: nil,
		`payload_schema "p.json": the schema is empty`:              resolve("", nil),
	} {
		if _, err := StepWait(step, r); err == nil || err.Error() != want {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
}

// Of deliveries that race for one step, one is accepted.
func TestInbox_OneOfManyIsAccepted(t *testing.T) {
	var b Inbox
	b.Open("r", nil)
	waits(t, &b, "r", Wait{Step: "s", Event: "e", Schema: number(t)}, "")
	var wg sync.WaitGroup
	var mu sync.Mutex
	taken := 0
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b.Deliver(&Delivery{ID: string(rune('a' + i)), Event: "e", Payload: json.RawMessage(`1`)}) == nil {
				mu.Lock()
				taken++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if taken != 1 {
		t.Errorf("%d were accepted, want 1", taken)
	}
}
