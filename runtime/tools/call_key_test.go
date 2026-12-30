package tools_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

func TestCallOrigin_ForCall(t *testing.T) {
	origin := tools.CallOrigin{ConversationID: "c", StepAttempt: "r/pay#1"}
	key := func(place, tool, args string) string {
		return origin.ForCall(place, tool, json.RawMessage(args)).CallKey
	}
	const args = `{"to": "ann", "id": 9007199254740993}`
	want := key("1.2", "pay", args)
	assert.Regexp(t, `^r/pay#1/call-1\.2-[0-9a-f]{16}$`, want)
	assert.Equal(t, want, key("1.2", "pay", `{"id":9007199254740993,"to":"ann"}`), "however it is written")
	assert.Regexp(t, `^r/pay#1/call-[0-9a-f]{16}$`, key("", "pay", args))
	for name, other := range map[string]string{
		"place":        key("1.3", "pay", args),
		"tool":         key("1.2", "refund", args),
		"argument":     key("1.2", "pay", `{"to": "bob", "id": 9007199254740993}`),
		"last digit":   key("1.2", "pay", `{"to": "ann", "id": 9007199254740992}`),
		"no arguments": key("1.2", "pay", ``),
	} {
		assert.NotEqual(t, want, other, "another %s is another call", name)
	}

	assert.Equal(t, tools.CallOrigin{ConversationID: "c"},
		tools.CallOrigin{ConversationID: "c"}.ForCall("1.2", "pay", json.RawMessage(args)), "outside a composition")
}
