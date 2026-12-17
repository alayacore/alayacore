//go:build !windows

package terminal

import (
	"os"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/wire"
)

// A file whose reported size says nothing — a character device like /dev/zero,
// whose Stat size is 0 — is still bounded by the media limit: the read is capped
// rather than trusted to end. attachmentValue used to Stat by path and then
// ReadFile by path, and the second call read such a file to its end, which for
// /dev/zero is never.
func TestAttachmentValue_CapsAFileWhoseSizeSaysNothing(t *testing.T) {
	if _, err := os.Stat("/dev/zero"); err != nil {
		t.Skip("no /dev/zero on this host")
	}

	value, problem := attachmentValue(attachment{path: "/dev/zero", kind: wire.KindImage})
	if value != "" {
		t.Errorf("attachmentValue() = %q, want no value for an over-limit attachment", value)
	}
	if !strings.Contains(problem, "16MB media limit") {
		t.Errorf("problem = %q, want it to name the limit", problem)
	}
}
