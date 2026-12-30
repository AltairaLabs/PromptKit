package stage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
)

// stepOpening is the user message of a step whose input has none, as when all of it
// fills variables of the prompt. Providers do not answer a request without one.
const stepOpening = "Begin."

// stepInputError fails a step whose input does not fit its prompt. Another attempt has
// the same input.
type stepInputError struct{ err error }

func (e *stepInputError) Error() string { return e.err.Error() }

// Unwrap returns what does not fit.
func (e *stepInputError) Unwrap() error { return e.err }

// NonRetryable implements engine.NonRetryable.
func (*stepInputError) NonRetryable() bool { return true }

// bindStepInput splits a step's resolved input between its prompt and the user message
// (RFC 0023). When the pack has the input written as an object, the keys that name a
// variable of the prompt fill it, and the others are the message. Any other input is the
// message, whatever it resolved to, so that what fills a variable can be seen in the pack.
func bindStepInput(
	step *composition.Step, variables []prompt.VariableMetadata, input json.RawMessage,
) (filled map[string]string, message string, err error) {
	if step.Input == nil || step.Input.Object == nil {
		return nil, orOpening(stepInputToText(input)), nil
	}
	var fields map[string]any
	if err := json.Unmarshal(input, &fields); err != nil {
		return nil, "", fmt.Errorf("reading the step's input: %w", err)
	}
	for i := range variables {
		v := &variables[i]
		value, given := fields[v.Name]
		if !given {
			continue
		}
		if err := prompt.CheckVariableValue(v, value); err != nil {
			return nil, "", &stepInputError{err: err}
		}
		if filled == nil {
			filled = map[string]string{}
		}
		filled[v.Name] = jsonOrText(value)
		delete(fields, v.Name)
	}
	if len(fields) == 0 {
		return filled, stepOpening, nil
	}
	return filled, jsonOrText(fields), nil
}

func orOpening(message string) string {
	if strings.TrimSpace(message) == "" {
		return stepOpening
	}
	return message
}

// jsonOrText is a decoded JSON value as a model reads it: a string as it is, and anything
// else as JSON, without the escapes json.Marshal has for &, < and >.
func jsonOrText(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return jsonText(value)
}

// jsonText is value as JSON without those escapes. value is one JSON can have.
func jsonText(value any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(value)
	return strings.TrimSuffix(buf.String(), "\n")
}
