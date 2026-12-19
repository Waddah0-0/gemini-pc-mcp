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

	"github.com/jezek/xgb/xproto"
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
		{input: "spacebar", want: 0x20},
		{input: "bs", want: 0xff08},
		{input: "apps", want: 0xff67},
		{input: "add", want: 0xffab},
		{input: "subtract", want: 0xffad},
		{input: "multiply", want: 0xffaa},
		{input: "divide", want: 0xffaf},
		{input: "numpad0", want: 0xffb0},
		{input: "numpad9", want: 0xffb9},
		{input: "F12", want: 0xffc9},
		{input: "F13", want: 0xffca},
		{input: "F24", want: 0xffd5},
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

func TestX11MappingRangesAvoidByteOverflow(t *testing.T) {
	ranges, err := x11MappingRanges(0, 255)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ranges, [][2]byte{{0, 255}, {255, 1}}) {
		t.Fatalf("x11MappingRanges(0, 255) = %#v", ranges)
	}
}

func TestX11KeyboardMappingUsesOnlyBaseAndShiftLevels(t *testing.T) {
	mapping := x11KeyboardMapping{
		minKeycode: 8,
		perKeycode: 4,
		keysyms: []xproto.Keysym{
			0, 0, 'x', 'y',
			0, 'A', 0, 0,
		},
	}
	keycode, needsShift, err := mapping.keycode('A')
	if err != nil || keycode != 9 || !needsShift {
		t.Fatalf("level-1 lookup = (%d, %t, %v), want (9, true, nil)", keycode, needsShift, err)
	}
	if _, _, err := mapping.keycode('x'); err == nil {
		t.Fatal("AltGr level-2 keysym should not be treated as Shift")
	}
}

func TestColorFromX11Pixel(t *testing.T) {
	got := colorFromX11Pixel(0x00336699, 0x00ff0000, 0x0000ff00, 0x000000ff)
	if got.R != 0x33 || got.G != 0x66 || got.B != 0x99 || got.A != 0xff {
		t.Fatalf("unexpected decoded color: %#v", got)
	}
}

func TestPrimaryDisplayFirst(t *testing.T) {
	displays := []DisplayInfo{
		{Index: 0, Name: "secondary", Primary: false},
		{Index: 1, Name: "primary", Primary: true},
		{Index: 2, Name: "other", Primary: false},
	}
	got := primaryDisplayFirst(displays)
	if got[0].Name != "primary" || !got[0].Primary {
		t.Fatalf("primary display was not sorted first: %#v", got)
	}
	for i := range got {
		if got[i].Index != i {
			t.Errorf("display %q has index %d, want %d", got[i].Name, got[i].Index, i)
		}
	}
}

func TestClipWindowCaptureToRootBounds(t *testing.T) {
	captureX, captureY, originX, originY, width, height, ok := clipWindowCapture(90, 90, 11, 11, 100, 100)
	if !ok || captureX != 0 || captureY != 0 || originX != 90 || originY != 90 || width != 10 || height != 10 {
		t.Fatalf("right/bottom clipped window = (%d,%d,%d,%d,%d,%d,%t)",
			captureX, captureY, originX, originY, width, height, ok)
	}

	captureX, captureY, originX, originY, width, height, ok = clipWindowCapture(-5, -4, 10, 10, 100, 100)
	if !ok || captureX != 5 || captureY != 4 || originX != 0 || originY != 0 || width != 5 || height != 6 {
		t.Fatalf("left/top clipped window = (%d,%d,%d,%d,%d,%d,%t)",
			captureX, captureY, originX, originY, width, height, ok)
	}

	if _, _, _, _, _, _, ok := clipWindowCapture(101, 0, 10, 10, 100, 100); ok {
		t.Fatal("window completely outside root should not be captured")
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

func TestLinuxTrashInfoPathUsesVolumeRelativePath(t *testing.T) {
	tests := []struct {
		name         string
		source       string
		relativeRoot string
		want         string
	}{
		{name: "home trash remains absolute", source: "/home/user/My File.txt", want: "/home/user/My%20File.txt"},
		{name: "volume trash is relative", source: "/mnt/data/My File.txt", relativeRoot: "/mnt/data", want: "My%20File.txt"},
		{name: "nested volume path is relative", source: "/mnt/data/folder/My File.txt", relativeRoot: "/mnt/data", want: "folder/My%20File.txt"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := linuxTrashInfoPath(test.source, test.relativeRoot)
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("linuxTrashInfoPath() = %q, want %q", got, test.want)
			}
		})
	}
	if _, err := linuxTrashInfoPath("/mnt/elsewhere/file", "/mnt/data"); err == nil {
		t.Fatal("expected source outside volume root to be rejected")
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

func TestLinuxTypingXvfb(t *testing.T) {
	if os.Getenv("GEMINI_PC_MCP_TEST_XVFB") != "1" {
		t.Skip("requires an isolated Xvfb display with xclip")
	}
	conn, screen, err := openX11()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := xproto.ChangeWindowAttributesChecked(conn, screen.Root, xproto.CwEventMask, []uint32{xproto.EventMaskKeyPress}).Check(); err != nil {
		t.Fatal(err)
	}
	b := &linuxBackend{}
	ctx := t.Context()
	if err := b.typeASCIIText(ctx, "\r\n\rX\n"); err != nil {
		t.Fatal(err)
	}
	enter, _, err := x11Keycode(conn, 0xff0d)
	if err != nil {
		t.Fatal(err)
	}
	conn.Sync()
	count := 0
	for {
		event, err := conn.PollForEvent()
		if err != nil {
			t.Fatal(err)
		}
		if event == nil {
			break
		}
		if key, ok := event.(xproto.KeyPressEvent); ok && byte(key.Detail) == enter {
			count++
		}
	}
	if count != 3 {
		t.Fatalf("got %d Enter presses, want 3", count)
	}
	if _, err := b.ClipboardGet(ctx); err == nil {
		t.Fatal("expected an empty selection on a fresh Xvfb display")
	}
	for _, text := range []string{"こんにちは", "مرحبا"} {
		if err := b.typeUnicodeText(ctx, text); err != nil {
			t.Fatal(err)
		}
		// The first paste has no prior text. The second must restore the first.
		if got, err := b.ClipboardGet(ctx); err != nil || got != "こんにちは" {
			t.Fatalf("clipboard after %q = %q, %v", text, got, err)
		}
	}
}
