package providers

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContextStopError(t *testing.T) {
	errX := errors.New("stopped at a limit")
	unrelated := errors.New("connection reset")
	canceled := func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}
	withCause := func(cause error) context.Context {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(cause)
		return ctx
	}
	live := context.Background()

	tests := []struct {
		name    string
		ctx     context.Context
		err     error
		want    string
		wantIs  []error
		wantNot []error
	}{
		{name: "nil error", ctx: canceled(), err: nil},
		{
			name: "live context keeps the error", ctx: live, err: unrelated,
			want: "connection reset", wantIs: []error{unrelated}, wantNot: []error{context.Canceled},
		},
		{
			name: "plain cancel and an unrelated error", ctx: canceled(), err: unrelated,
			want: "connection reset: context canceled", wantIs: []error{unrelated, context.Canceled},
		},
		{
			name: "custom cause and an unrelated error", ctx: withCause(errX), err: unrelated,
			want:   "connection reset: context canceled: stopped at a limit",
			wantIs: []error{unrelated, context.Canceled, errX},
		},
		{
			name: "error that names only the cause gains the context's error", ctx: withCause(errX), err: errX,
			want: "stopped at a limit: context canceled", wantIs: []error{errX, context.Canceled},
		},
		{
			name: "error that names only the context's error gains the cause", ctx: withCause(errX),
			err:  context.Canceled,
			want: "context canceled: stopped at a limit", wantIs: []error{errX, context.Canceled},
		},
		{
			name: "error that names both is kept", ctx: withCause(errX),
			err:  errors.Join(context.Canceled, errX),
			want: "context canceled\nstopped at a limit", wantIs: []error{errX, context.Canceled},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ContextStopError(tc.ctx, tc.err)
			if tc.err == nil {
				require.NoError(t, got)
				return
			}
			assert.Equal(t, tc.want, got.Error())
			for _, target := range tc.wantIs {
				assert.ErrorIs(t, got, target)
			}
			for _, target := range tc.wantNot {
				assert.NotErrorIs(t, got, target)
			}
		})
	}
	// A live context and an error that already names both come back as the same value.
	assert.Same(t, unrelated, ContextStopError(live, unrelated))
	both := errors.Join(context.Canceled, errX)
	assert.Equal(t, both, ContextStopError(withCause(errX), both))
}
