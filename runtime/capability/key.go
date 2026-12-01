package capability

import (
	"errors"
	"fmt"
	"maps"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
)

// ErrSessionValueMissing is wrapped by the error a capability's Bind returns
// when the session holds no value under a Key the capability needs.
var ErrSessionValueMissing = errors.New("capability: session value missing")

// Key names a session-owned value of type T that a capability's Bind reads,
// such as the workflow's transition executor. A capability package declares
// its keys; the session owner sets values under them with [SetValue].
type Key[T any] struct{ name string }

// NewKey returns a Key for values of type T under name. Names must be unique
// across capabilities; prefix them with the capability's Name. NewKey panics
// on an empty name: keys are package-level declarations, so an empty one is a
// programming error that would otherwise collide with every other empty key.
func NewKey[T any](name string) Key[T] {
	if name == "" {
		panic("capability: NewKey needs a non-empty name")
	}
	return Key[T]{name: name}
}

// Name returns the key's name.
func (k Key[T]) Name() string { return k.name }

// SetValue sets the value under k on v. The view's other values are kept,
// and views copied from v before the call do not see the change.
func SetValue[T any](v *SessionView, k Key[T], value T) {
	values := make(map[string]any, len(v.values)+1)
	maps.Copy(values, v.values)
	values[k.name] = value
	v.values = values
}

// Value returns the value under k, and whether it holds one of type T. A
// value present under k's name but of another type is reported as absent and
// logged at Warn: the session owner set the wrong thing.
func Value[T any](v SessionView, k Key[T]) (T, bool) {
	var zero T
	raw, present := v.values[k.name]
	if !present {
		return zero, false
	}
	value, ok := raw.(T)
	if !ok {
		logger.Warn("capability: session value has the wrong type",
			"key", k.name, "want", fmt.Sprintf("%T", zero), "got", fmt.Sprintf("%T", raw))
		return zero, false
	}
	return value, true
}

// MissingValue returns the error a Bind returns when the session holds no
// usable value under k.
func MissingValue[T any](capabilityName string, k Key[T]) error {
	return fmt.Errorf("%w: %s needs %q", ErrSessionValueMissing, capabilityName, k.name)
}
