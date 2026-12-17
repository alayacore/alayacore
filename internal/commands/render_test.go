package commands

import (
	"encoding/json"
	"testing"
)

// TestRenderVideoConfigSet: :video-config-set changes no visible surface — the
// videos it applies to have not been read yet — so the line the CO renders is
// the only place its effect is seen. Both values are rendered: the fps, and the
// resolution as the provider spells it ("default"/"max"), never the raw 0/1.
func TestRenderVideoConfigSet(t *testing.T) {
	tests := []struct {
		name   string
		result string
		want   string
	}{
		{"default resolution", `{"fps":5,"res":0}`, "Video default: 5 fps, resolution default"},
		{"max resolution", `{"fps":5,"res":1}`, "Video default: 5 fps, resolution max"},
		{"fractional rate", `{"fps":0.5,"res":1}`, "Video default: 0.5 fps, resolution max"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RenderResult(CommandNameVideoConfigSet, json.RawMessage(tt.result))
			if got != tt.want {
				t.Errorf("RenderResult(%s, %s) = %q, want %q", CommandNameVideoConfigSet, tt.result, got, tt.want)
			}
		})
	}
}

// A command with no entry has no visible effect of its own to confirm, so it
// renders nothing — the silence is the contract, not an oversight.
func TestRenderResultIsEmptyForAnUnrenderedCommand(t *testing.T) {
	if got := RenderResult(CommandNameCancel, json.RawMessage(`null`)); got != "" {
		t.Errorf("RenderResult(%s) = %q, want the empty string", CommandNameCancel, got)
	}
}
