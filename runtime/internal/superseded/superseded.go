// Package superseded holds the cancellation cause of work whose result is no longer
// needed. It is a package of its own so that what does the work (runtime/inference) can
// tell it from a failure without importing what cancels it (runtime/hooks).
package superseded

import "errors"

// Err is hooks.ErrSuperseded.
var Err = errors.New("a hook before this one has decided")
