package a2a

import (
	"reflect"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/testutil"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A message's metadata comes from whoever sent it, so MessageToMessage keeps
// the sender's own keys and drops those the runtime reserves for itself
// (types.IsReservedMetaKey): a sender cannot mark its message excluded from
// model context, or name it.
func TestMessageToMessage_DropsReservedMetaKeys(t *testing.T) {
	msg := Message{
		Role:  RoleUser,
		Parts: []Part{{Text: testutil.Ptr("hi")}},
		Metadata: map[string]any{
			types.MetaExcludedFromModel: true,
			types.MetaMessageID:         "forged",
			types.MetaBlockedInput:      true,
			"channel":                   "web",
			"nested":                    map[string]any{"_inner": "kept"},
		},
	}
	got, err := MessageToMessage(&msg)
	if err != nil {
		t.Fatalf("MessageToMessage() error = %v", err)
	}
	want := map[string]any{"channel": "web", "nested": map[string]any{"_inner": "kept"}}
	if !reflect.DeepEqual(got.Meta, want) {
		t.Errorf("Meta = %#v, want %#v", got.Meta, want)
	}
}

// Meta is the converted message's own: changing it, nested values included,
// never changes the A2A message it came from.
func TestMessageToMessage_MetaIsACopy(t *testing.T) {
	msg := Message{
		Role:     RoleUser,
		Parts:    []Part{{Text: testutil.Ptr("hi")}},
		Metadata: map[string]any{"k": "v", "nested": map[string]any{"a": "b"}},
	}
	got, err := MessageToMessage(&msg)
	if err != nil {
		t.Fatalf("MessageToMessage() error = %v", err)
	}
	got.Meta["k"] = "changed"
	got.Meta["nested"].(map[string]any)["a"] = "changed"
	got.Meta[types.MetaMessageID] = "set later"
	want := map[string]any{"k": "v", "nested": map[string]any{"a": "b"}}
	if !reflect.DeepEqual(msg.Metadata, want) {
		t.Errorf("source Metadata = %#v, want %#v", msg.Metadata, want)
	}
}

// Metadata of nothing but reserved keys leaves no Meta.
func TestMessageToMessage_OnlyReservedKeysLeaveNoMeta(t *testing.T) {
	msg := Message{
		Role:     RoleUser,
		Parts:    []Part{{Text: testutil.Ptr("hi")}},
		Metadata: map[string]any{types.MetaExcludedFromModel: true},
	}
	got, err := MessageToMessage(&msg)
	if err != nil {
		t.Fatalf("MessageToMessage() error = %v", err)
	}
	if got.Meta != nil {
		t.Errorf("Meta = %#v, want nil", got.Meta)
	}
}
