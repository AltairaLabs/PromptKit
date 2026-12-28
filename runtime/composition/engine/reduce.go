package engine

import (
	"errors"
	"fmt"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
)

// NamedOutput pairs a parallel branch id with its decoded output, in branch order.
type NamedOutput struct {
	ID     string
	Output any
}

// checkReducer reports a reducer this runtime cannot apply. A step checks it
// before it runs anything, so no output is produced only to be lost. A pack
// with a strategy of another runtime's opens with a warning (see
// composition.Available.HostDefined).
func checkReducer(r *composition.Reducer) error {
	if r == nil {
		return errors.New("missing reducer")
	}
	switch r.Strategy {
	case composition.ReduceAppend, composition.ReduceReplace, composition.ReduceBarrier:
		return nil
	default:
		return fmt.Errorf("reduce.strategy %q is not supported by this runtime", r.Strategy)
	}
}

// reduce merges parallel branch outputs per the reducer strategy and returns the
// merged value. Callers bind the result to the scope key named by r.Into;
// reduce itself does not touch scope. r must have passed checkReducer.
func reduce(r *composition.Reducer, outs []NamedOutput) any {
	switch r.Strategy {
	case composition.ReduceReplace:
		if len(outs) == 0 {
			return nil
		}
		return outs[len(outs)-1].Output
	case composition.ReduceBarrier:
		m := make(map[string]any, len(outs))
		for _, o := range outs {
			m[o.ID] = o.Output
		}
		return m
	default: // composition.ReduceAppend
		list := make([]any, 0, len(outs))
		for _, o := range outs {
			list = append(list, o.Output)
		}
		return list
	}
}
