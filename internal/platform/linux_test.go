//go:build linux

package platform

import (
	"bytes"
	"context"
	"image/jpeg"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jezek/xgb/xtest"
)

func TestParseLinuxProcStat(t *testing.T) {
	fields := []string{"S", "7"}
	for len(fields) <= 17 {
		fields = append(fields, "0")
	}
	fields[17] = "5"
	name, ppid, threads, ok := parseLinuxProcStat("42 (worker (pool)) " + strings.Join(fields, " "))
	if !ok {
		t.Fatal("expected valid proc stat")
	}
	if name != "worker (pool)" || ppid != 7 || threads != 5 {
		t.Fatalf("unexpected proc stat values: name=%q ppid=%d threads=%d", name, ppid, threads)
	}
}

func TestSplitCommandArgs(t *testing.T) {
	args, err := splitCommandArgs(`--title "My app" 'two words' escaped\ value`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--title", "My app", "two words", "escaped value"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("splitCommandArgs() = %#v, want %#v", args, want)
	}
}

func TestSplitCommandArgsRejectsUnterminatedInput(t *testing.T) {
	for _, input := range []string{`--title "unfinished`, `trailing\`} {
		if _, err := splitCommandArgs(input); err == nil {
			t.Errorf("splitCommandArgs(%q) succeeded, want an error", input)
		}
	}
}

func TestLinuxKeySym(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  uint32
	}{
		{input: "A", want: 'A'},
		{input: "ctrl", want: 0xffe3},
		{input: "F12", want: 0xffc9},
	} {
		got, err := linuxKeySym(tc.input)
		if err != nil {
			t.Fatalf("linuxKeySym(%q): %v", tc.input, err)
		}
		if uint32(got) != tc.want {
			t.Errorf("linuxKeySym(%q) = %#x, want %#x", tc.input, got, tc.want)
		}
	}
}

func TestColorFromX11Pixel(t *testing.T) {
	got := colorFromX11Pixel(0x00336699, 0x00ff0000, 0x0000ff00, 0x000000ff)
	if got.R != 0x33 || got.G != 0x66 || got.B != 0x99 || got.A != 0xff {
		t.Fatalf("unexpected decoded color: %#v", got)
	}
}

func TestRecyclePathMovesFileToTrash(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	source := filepath.Join(home, "to-trash.txt")
	if err := os.WriteFile(source, []byte("trash me"), 0o600); err != nil {
		t.Fatal(err)
	}

	backend := New()
	if err := backend.RecyclePath(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Fatalf("source still exists or stat failed unexpectedly: %v", err)
	}
	filesDir := filepath.Join(home, ".local", "share", "Trash", "files")
	entries, err := os.ReadDir(filesDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("trash contains %d files, want one", len(entries))
	}
}

func TestX11DisplayEnumerationWhenRequested(t *testing.T) {
	if os.Getenv("GEMINI_PC_MCP_TEST_X11") != "1" {
		t.Skip("set GEMINI_PC_MCP_TEST_X11=1 to run against an active X11 session")
	}
	displays, err := New().ListDisplays(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(displays) == 0 || displays[0].Width <= 0 || displays[0].Height <= 0 {
		t.Fatalf("invalid display list: %#v", displays)
	}

	conn, _, err := openX11()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := xtest.Init(conn); err != nil {
		t.Fatalf("initialize XTEST: %v", err)
	}
	if _, _, err := x11Keycode(conn, 'a'); err != nil {
		t.Fatalf("lookup keyboard mapping: %v", err)
	}

	capture, err := New().CaptureScreen(t.Context(), ScreenCaptureOptions{DisplayIndex: 0, MaxWidth: 640})
	if err != nil {
		t.Fatalf("capture primary X11 display: %v", err)
	}
	if len(capture.JPEG) == 0 {
		t.Fatal("primary display capture returned no JPEG data")
	}
	config, err := jpeg.DecodeConfig(bytes.NewReader(capture.JPEG))
	if err != nil {
		t.Fatalf("decode captured JPEG header: %v", err)
	}
	if capture.MIMEType != "image/jpeg" || config.Width != capture.ImageWidth || config.Height != capture.ImageHeight {
		t.Fatalf("capture metadata mismatch: mime=%q dimensions=%dx%d metadata=%dx%d",
			capture.MIMEType, config.Width, config.Height, capture.ImageWidth, capture.ImageHeight)
	}
}
