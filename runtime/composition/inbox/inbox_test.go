package inbox

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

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
	w := Wait{Step: "s", Event: "e", Schema: number(t)}
	other := Wait{Step: "o", Event: "o", Schema: number(t)}
	b.Open("r", map[string]Accepted{"s": {ID: "1", Event: "e", Payload: json.RawMessage(`1`)}})
	waits(t, &b, "r", w, "1")
	waits(t, &b, "r", other, "")
	b.Open("r", map[string]Accepted{"s": {ID: "2", Event: "e", Payload: json.RawMessage(`2`)}})
	waits(t, &b, "r", w, "1") // what was accepted stays

	b.Close("older")
	accepted(t, &b, Delivery{ID: "3", Event: "o", Payload: json.RawMessage(`3`)})
	b.Close("r")
	accepted(t, &b, Delivery{ID: "3", Event: "o"})
	waits(t, &b, "r", Wait{Step: "late", Event: "l", Schema: number(t)}, "")
	b.Close("r")
	rejected(t, &b, Delivery{ID: "4", Event: "l", Payload: json.RawMessage(`4`)}, `no step waits for "l"`)

	b.Open("next", nil)
	rejected(t, &b, Delivery{ID: "3", Event: "o", Payload: json.RawMessage(`3`)}, `no step waits for "o"`)
	waits(t, &b, "next", w, "")
	if got := b.Accepted("next"); got != nil {
		t.Errorf("the next run has the events of the one before: %v", got)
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
