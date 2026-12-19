//go:build windows

package platform

import (
	"encoding/json"
	"testing"
)

func TestSanitizeJSONControlChars(t *testing.T) {
	// LinkedIn accessibility labels can include raw ASCII bell (\x07 / \a) bytes.
	raw := "[{\"name\":\"Awab Ali\x07 commented\",\"control_type\":\"Button\",\"automation_id\":\"btn\x01ok\",\"center_x\":100,\"center_y\":200}]"
	clean := sanitizeJSONControlChars(raw)

	var elems []UIElement
	if err := json.Unmarshal([]byte(clean), &elems); err != nil {
		t.Fatalf("expected sanitized UIA JSON to unmarshal cleanly, got: %v", err)
	}
	if len(elems) != 1 || elems[0].CenterX != 100 || elems[0].CenterY != 200 {
		t.Fatalf("unexpected parsed elements: %+v", elems)
	}
}

func TestParseVirtualKeyAliases(t *testing.T) {
	cases := map[string]uint16{
		"add":      0xBB,
		"plus":     0xBB,
		"+":        0xBB,
		"=":        0xBB,
		"subtract": 0xBD,
		"minus":    0xBD,
		"-":        0xBD,
		"multiply": 0x6A,
		"divide":   0x6F,
		"numpad0":  0x60,
		"numpad9":  0x69,
		"spacebar": 0x20,
		"bs":       0x08,
		"apps":     0x5D,
	}
	for k, want := range cases {
		vk, _, err := parseVirtualKey(k)
		if err != nil {
			t.Errorf("parseVirtualKey(%q) unexpected error: %v", k, err)
			continue
		}
		if vk != want {
			t.Errorf("parseVirtualKey(%q) = 0x%X, want 0x%X", k, vk, want)
		}
	}
}
