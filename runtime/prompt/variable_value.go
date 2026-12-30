package prompt

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"unicode/utf8"
)

// ErrVariableValue reports a value that does not fit its variable's type or validation.
var ErrVariableValue = errors.New("the value does not fit its variable")

// The types a variable can have. One without a type is a string.
const (
	variableString  = "string"
	variableNumber  = "number"
	variableBoolean = "boolean"
	variableObject  = "object"
	variableArray   = "array"
)

// CheckVariableValue checks a value, in the forms encoding/json decodes to, against the
// type and validation of its variable (RFC 0003). An error matches ErrVariableValue and
// leaves the value out: it can be anything a caller sent.
func CheckVariableValue(v *VariableMetadata, value any) error {
	fail := func(format string, args ...any) error {
		return fmt.Errorf("%w: variable %q: %s", ErrVariableValue, v.Name, fmt.Sprintf(format, args...))
	}
	want := v.Type
	if want == "" {
		want = variableString
	}
	if got := variableTypeOf(value); got != want {
		return fail("it has to be of type %s, not %s", want, got)
	}
	rules := validationFromMap(v.Validation)
	if rules == nil {
		return nil
	}
	if len(rules.Enum) > 0 && !isOneOf(rules.Enum, value) {
		return fail("it is not one of its enum values")
	}
	switch value := value.(type) {
	case string:
		return checkText(rules, value, fail)
	case float64:
		if rules.Minimum != nil && value < *rules.Minimum {
			return fail("it is below the minimum of %v", *rules.Minimum)
		}
		if rules.Maximum != nil && value > *rules.Maximum {
			return fail("it is above the maximum of %v", *rules.Maximum)
		}
	}
	return nil
}

func checkText(rules *VariableValidation, value string, fail func(string, ...any) error) error {
	length := utf8.RuneCountInString(value)
	if rules.MinLength != nil && length < *rules.MinLength {
		return fail("it is shorter than min_length %d", *rules.MinLength)
	}
	if rules.MaxLength != nil && length > *rules.MaxLength {
		return fail("it is longer than max_length %d", *rules.MaxLength)
	}
	if rules.Pattern == "" {
		return nil
	}
	pattern, err := regexp.Compile(rules.Pattern)
	if err != nil {
		return fail("its pattern is not valid: %v", err)
	}
	if !pattern.MatchString(value) {
		return fail("it does not match its pattern")
	}
	return nil
}

// isOneOf reports whether allowed, as authored in YAML or JSON, holds value.
func isOneOf(allowed []any, value any) bool {
	raw, err := json.Marshal(allowed)
	if err != nil {
		return false
	}
	var decoded []any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return false
	}
	for _, a := range decoded {
		if reflect.DeepEqual(a, value) {
			return true
		}
	}
	return false
}

// isEnumJSON reports whether text is, as JSON, one of the values v's enum allows: an
// object, an array or a number has more than one way to be written.
func isEnumJSON(v *VariableMetadata, text string) bool {
	var value any
	if json.Unmarshal([]byte(text), &value) != nil {
		return false
	}
	rules := validationFromMap(v.Validation)
	return rules != nil && isOneOf(rules.Enum, value)
}

func variableTypeOf(value any) string {
	switch value.(type) {
	case string:
		return variableString
	case float64:
		return variableNumber
	case bool:
		return variableBoolean
	case map[string]any:
		return variableObject
	case []any:
		return variableArray
	default:
		return "null"
	}
}
