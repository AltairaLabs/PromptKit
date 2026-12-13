package types

import "testing"

// The Meta keys the runtime sets to steer what it does with a message are
// reserved; a key an application or remote sender chooses is not.
func TestIsReservedMetaKey(t *testing.T) {
	cases := map[string]bool{
		MetaExcludedFromModel: true,
		MetaMessageID:         true,
		MetaBlockedInput:      true,
		MetaToolsOffered:      true,
		MetaPresentedOutputs:  true,
		MetaInterruptedCause:  true,
		MetaHeardPrefix:       true,
		MetaInjectedContext:   true,
		"_anything":           true,
		"channel":             false,
		"user_id":             false,
		"":                    false,
		"x_":                  false,
	}
	for key, want := range cases {
		if got := IsReservedMetaKey(key); got != want {
			t.Errorf("IsReservedMetaKey(%q) = %v, want %v", key, got, want)
		}
	}
}
