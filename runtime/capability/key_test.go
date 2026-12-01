package capability

import (
	"bytes"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
)

type thing struct{ n int }

var (
	thingKey = NewKey[*thing]("test.thing")
	sameName = NewKey[string]("test.thing")
	otherKey = NewKey[int]("test.other")
)

func TestValue_RoundTripsUnderItsKey(t *testing.T) {
	var v SessionView
	_, ok := Value(v, thingKey)
	assert.False(t, ok, "nothing set")

	want := &thing{n: 7}
	SetValue(&v, thingKey, want)
	got, ok := Value(v, thingKey)
	assert.True(t, ok)
	assert.Same(t, want, got)
	assert.Equal(t, "test.thing", thingKey.Name())

	_, ok = Value(v, otherKey)
	assert.False(t, ok, "another key sees nothing")
}

func TestSetValue_DoesNotReachEarlierCopies(t *testing.T) {
	var v SessionView
	SetValue(&v, otherKey, 1)
	before := v
	SetValue(&v, otherKey, 2)
	SetValue(&v, thingKey, &thing{})

	got, _ := Value(before, otherKey)
	assert.Equal(t, 1, got)
	_, ok := Value(before, thingKey)
	assert.False(t, ok)
	got, _ = Value(v, otherKey)
	assert.Equal(t, 2, got)
}

func TestValue_WrongTypeIsAbsentAndWarned(t *testing.T) {
	var buf bytes.Buffer
	logger.SetOutput(&buf)
	t.Cleanup(func() { logger.SetOutput(nil) })

	var v SessionView
	SetValue(&v, sameName, "not a thing")
	got, ok := Value(v, thingKey)
	assert.False(t, ok)
	assert.Nil(t, got)
	assert.Contains(t, buf.String(), "session value has the wrong type")
	assert.Contains(t, buf.String(), "*capability.thing")
}

func TestMissingValue(t *testing.T) {
	err := MissingValue("workflow", thingKey)
	assert.True(t, errors.Is(err, ErrSessionValueMissing))
	assert.Equal(t, `capability: session value missing: workflow needs "test.thing"`, err.Error())
}

func TestNewKey_PanicsOnAnEmptyName(t *testing.T) {
	assert.PanicsWithValue(t, "capability: NewKey needs a non-empty name", func() { NewKey[int]("") })
	assert.Equal(t, "x", NewKey[int]("x").Name())
}
