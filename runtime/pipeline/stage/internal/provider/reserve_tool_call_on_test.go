package provider

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// reserveOnTarget is a limiter and recorder that does not reserve.
type reserveOnTarget struct {
	stop     error
	admitted []int
	recorded int
}

func (r *reserveOnTarget) CheckToolCall(admitted int) error {
	r.admitted = append(r.admitted, admitted)
	return r.stop
}

func (r *reserveOnTarget) RecordToolCalls(n int) { r.recorded += n }

func TestReserveToolCallOn_LimiterStopIsReturned(t *testing.T) {
	stop := errors.New("budget spent")
	target := &reserveOnTarget{stop: stop}

	slot, err := ReserveToolCallOn(target)

	require.ErrorIs(t, err, stop)
	assert.Nil(t, slot)
	assert.Equal(t, []int{0}, target.admitted)
	assert.Equal(t, 0, target.recorded)
}

func TestReserveToolCallOn_ConfirmRecordsAndReleaseDoesNot(t *testing.T) {
	target := &reserveOnTarget{}

	confirmed, err := ReserveToolCallOn(target)
	require.NoError(t, err)
	confirmed.Confirm()
	assert.Equal(t, 1, target.recorded)

	released, err := ReserveToolCallOn(target)
	require.NoError(t, err)
	released.Release()
	assert.Equal(t, 1, target.recorded)
	assert.Equal(t, []int{0, 0}, target.admitted)
}

func TestReserveToolCallOn_TargetWithoutRecorderConfirmsNothing(t *testing.T) {
	slot, err := ReserveToolCallOn(nil)
	require.NoError(t, err)

	assert.NotPanics(t, slot.Confirm)
	assert.NotPanics(t, slot.Release)
}
