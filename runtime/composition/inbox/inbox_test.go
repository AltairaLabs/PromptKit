package inbox

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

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

func TestMatch(t *testing.T) {
	waits := []Wait{
		{Step: "a[1]", Event: "e", Schema: number(t)}, {Step: "a[2]", Event: "e", Schema: number(t)},
		{Step: "b", Event: "f", Schema: number(t)},
	}
	two := json.RawMessage(`2`)
	for name, tt := range map[string]struct {
		d    Delivery
		want string // the step, or the reason
	}{
		"only one waits": {Delivery{ID: "1", Event: "f", Payload: two}, "b"},
		"named":          {Delivery{ID: "1", Event: "e", Run: "r", Step: "a[2]", Payload: two}, "a[2]"},
		"several":        {Delivery{ID: "1", Event: "e", Payload: two}, `2 steps wait for "e"`},
		"other event":    {Delivery{ID: "1", Event: "g", Payload: two}, `no step waits for "g"`},
		"other step":     {Delivery{ID: "1", Event: "e", Step: "b", Payload: two}, `step "b" does not wait for "e"`},
		"other run":      {Delivery{ID: "1", Event: "f", Run: "q", Payload: two}, `no step waits for "f"`},
		"no payload":     {Delivery{ID: "1", Event: "f"}, `"f" has no payload`},
		"bad payload":    {Delivery{ID: "1", Event: "f", Payload: json.RawMessage(`"x"`)}, `the schema of step "b"`},
	} {
		got, err := Match(&tt.d, "r", waits)
		if err != nil {
			if !errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("%s: err = %v, want a rejection with %q", name, err, tt.want)
			}
			continue
		}
		if want := (Accepted{Run: "r", Step: tt.want, Event: tt.d.Event, ID: "1", Payload: two}); !reflect.DeepEqual(*got, want) {
			t.Errorf("%s: %+v, want %+v", name, *got, want)
		}
	}
	waits[2].Deadline = time.Now().Add(time.Hour)
	if _, err := Match(&Delivery{ID: "1", Event: "f", Payload: two}, "r", waits); err != nil {
		t.Errorf("before the deadline: %v", err)
	}
	waits[2].Deadline = time.Now().Add(-time.Second)
	if _, err := Match(&Delivery{ID: "1", Event: "f", Payload: two}, "r", waits); !errors.Is(err, ErrRejected) {
		t.Errorf("after the deadline: %v", err)
	}
	before := &Delivery{ID: "1", Event: "f", Payload: two, At: waits[2].Deadline.Add(-time.Second)}
	if _, err := Match(before, "r", waits); err != nil {
		t.Errorf("it arrived before the deadline: %v", err)
	}
	for _, d := range []Delivery{{Event: "f"}, {ID: "1"}} {
		if _, err := Match(&d, "r", waits); err == nil || errors.Is(err, ErrRejected) {
			t.Errorf("Match(%+v) = %v, want an error that is no rejection", d, err)
		}
	}
	if len(waits) != 3 || waits[2].Step != "b" {
		t.Errorf("Match changed the waits: %+v", waits)
	}
}

func TestDelivery_Repeats(t *testing.T) {
	accepted := []Accepted{{Run: "q", Step: "o", Event: "e", ID: "0"}, {Run: "r", Step: "s", Event: "e", ID: "1"}}
	for name, tt := range map[string]struct {
		d    Delivery
		want bool
	}{
		"same":        {Delivery{ID: "1", Event: "e"}, true},
		"named":       {Delivery{ID: "1", Event: "e", Run: "r", Step: "s"}, true},
		"other ID":    {Delivery{ID: "2", Event: "e"}, false},
		"other event": {Delivery{ID: "1", Event: "f"}, false},
		"other run":   {Delivery{ID: "1", Event: "e", Run: "q"}, false},
		"other step":  {Delivery{ID: "1", Event: "e", Step: "o"}, false},
	} {
		if got := tt.d.Repeats(accepted); got != tt.want {
			t.Errorf("%s: Repeats = %v", name, got)
		}
	}
}

// A turn refuses what no step it has come to waits for, and says nothing before it
// has begun its run or after it has ended it.
func TestTurn(t *testing.T) {
	var turn Turn
	d := &Delivery{ID: "1", Event: "e", Payload: json.RawMessage(`1`)}
	refuses := func(want bool) {
		t.Helper()
		if got := errors.Is(turn.Refuses(d), ErrRejected); got != want {
			t.Errorf("Refuses = %v, want a refusal: %v", turn.Refuses(d), want)
		}
	}
	refuses(false)
	turn.Begin("r", nil)
	refuses(true)
	turn.Waits(Wait{Step: "s", Event: "e", Schema: number(t)})
	refuses(false)
	turn.Begin("next", nil)
	refuses(true)
	paused := []Wait{{Step: "s", Event: "e", Schema: number(t)}}
	turn.Begin("resumed", paused)
	refuses(false)
	turn.Waits(paused[0]) // the turn has come to it
	refuses(false)
	turn.End()
	refuses(false)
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
