package types

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMessage_GateCalls(t *testing.T) {
	meta := map[string]any{"x": 1}
	m := Message{Meta: meta}
	m.SetGateCalls(nil)
	assert.Nil(t, m.GateCalls())
	assert.Equal(t, map[string]any{"x": 1}, m.Meta, "nothing to record")
	m.SetGateCalls([]string{"a", "b"})
	assert.Equal(t, []string{"a", "b"}, m.GateCalls())
	assert.Len(t, meta, 1, "a map shared with another message is left as it was")
	var bare Message
	bare.SetGateCalls([]string{"a"})
	assert.Equal(t, []string{"a"}, bare.GateCalls())
}
