package chat_test

import (
	"reflect"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
)

// Compile-time half of the seal: every part type must satisfy the interface, so
// dropping a marker from any of them stops this file from compiling.
var (
	_ chat.ContentPart = (*chat.TextPart)(nil)
	_ chat.ContentPart = (*chat.ReasoningPart)(nil)
	_ chat.ContentPart = (*chat.ImagePart)(nil)
	_ chat.ContentPart = (*chat.VideoPart)(nil)
	_ chat.ContentPart = (*chat.AudioPart)(nil)
	_ chat.ContentPart = (*chat.DocumentPart)(nil)
	_ chat.ContentPart = (*chat.ToolInputPart)(nil)
	_ chat.ContentPart = (*chat.ToolOutputPart)(nil)
)

// unmarkedPart embeds the metadata every part shares, so it inherits every
// accessor ContentPart requires — but it declares no marker. It exists to prove
// the seal holds: were the marker ever moved onto ContentPartMeta, this type
// would satisfy the interface and the test below would fail.
type unmarkedPart struct{ chat.ContentPartMeta }

// TestContentPartIsSealed pins the seal at runtime: only the marked parts are
// content parts, and embedding the shared metadata is not by itself enough.
func TestContentPartIsSealed(t *testing.T) {
	it := reflect.TypeOf((*chat.ContentPart)(nil)).Elem()
	if reflect.TypeOf(&unmarkedPart{}).Implements(it) {
		t.Fatal("ContentPart is not sealed: a type with no marker satisfies it")
	}
}
