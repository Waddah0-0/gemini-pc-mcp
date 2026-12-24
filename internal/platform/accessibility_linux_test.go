//go:build linux

package platform

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestATSPIDBusConnectionWhenRequested(t *testing.T) {
	if os.Getenv("GEMINI_PC_MCP_TEST_ATSPI") != "1" {
		t.Skip("set GEMINI_PC_MCP_TEST_ATSPI=1 to check the desktop accessibility bus")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := connectATSPI(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	children, err := atspiChildren(ctx, conn, atspiObjectRef{
		BusName: atspiDesktopService,
		Path:    dbus.ObjectPath(atspiDesktopPath),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(children) == 0 {
		t.Fatal("AT-SPI desktop has no registered applications")
	}
	pid, err := atspiConnectionPID(ctx, conn, children[0].BusName)
	if err != nil {
		t.Fatal(err)
	}
	if pid == 0 {
		t.Fatal("AT-SPI application bus name returned an empty process ID")
	}
}

func TestATSPITargetWindowWhenRequested(t *testing.T) {
	title := os.Getenv("GEMINI_PC_MCP_TEST_ATSPI_WINDOW_TITLE")
	if title == "" {
		t.Skip("set GEMINI_PC_MCP_TEST_ATSPI_WINDOW_TITLE to inspect a specific X11 window")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	backend := New()
	windows, err := backend.ListWindows(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	var target *WindowInfo
	for i := range windows {
		if strings.Contains(windows[i].Title, title) {
			target = &windows[i]
			break
		}
	}
	if target == nil {
		t.Fatalf("no X11 window title contains %q", title)
	}
	if os.Getenv("GEMINI_PC_MCP_TEST_ATSPI_DEBUG") == "1" {
		t.Logf("matched X11 window title: %q", target.Title)
	}
	for _, interactiveOnly := range []bool{false, true} {
		elements, _, err := backend.InspectUI(ctx, UIInspectOptions{
			WindowHandle:    target.Handle,
			MaxElements:     400,
			InteractiveOnly: interactiveOnly,
		})
		if err != nil {
			if strings.Contains(err.Error(), "no AT-SPI window matched") {
				t.Log("target app is not registered in AT-SPI; inspection returned an explicit match error")
				return
			}
			t.Fatal(err)
		}
		if len(elements) == 0 {
			if os.Getenv("GEMINI_PC_MCP_TEST_ATSPI_DEBUG") == "1" {
				diagnoseATSPITargetWindow(t, ctx, backend, target)
			}
			t.Fatalf("AT-SPI returned no accessible elements for interactive_only=%t", interactiveOnly)
		}
	}
}

func testATSPIElement(ctx context.Context, conn *dbus.Conn, ref atspiObjectRef, interactiveOnly bool, query string) (UIElement, bool, error) {
	states, err := atspiStates(ctx, conn, ref)
	if err != nil {
		return UIElement{}, false, err
	}
	return atspiElementWithStates(ctx, conn, ref, interactiveOnly, query, states)
}

func diagnoseATSPITargetWindow(t *testing.T, ctx context.Context, backend Platform, target *WindowInfo) {
	t.Helper()
	conn, err := connectATSPI(ctx)
	if err != nil {
		t.Logf("connect AT-SPI: %v", err)
		return
	}
	defer conn.Close()
	root, err := findATSPIWindow(ctx, conn, *target)
	if err != nil {
		t.Logf("find AT-SPI window: %v", err)
		return
	}
	children, err := atspiChildren(ctx, conn, root)
	if err != nil {
		t.Logf("read window children: %v", err)
		return
	}
	t.Logf("AT-SPI root child count: %d", len(children))
	for i, child := range children[:min(len(children), 12)] {
		role, roleErr := atspiRoleName(ctx, conn, child)
		states, stateErr := atspiStates(ctx, conn, child)
		interfaces, interfaceErr := atspiInterfaces(ctx, conn, child)
		rect, rectErr := atspiExtents(ctx, conn, child)
		_, include, elementErr := testATSPIElement(ctx, conn, child, false, "")
		t.Logf("child %d: role=%q states=%v interfaces=%v rect=%+v included=%t errors=[%v %v %v %v %v]",
			i, role, states, interfaces, rect, include, roleErr, stateErr, interfaceErr, rectErr, elementErr)
	}
}

func TestATSPIRoleMapping(t *testing.T) {
	tests := []struct {
		role     string
		editable bool
		want     string
	}{
		{role: "push button", want: "Button"},
		{role: "entry", want: "Edit"},
		{role: "text", want: "Text"},
		{role: "text", editable: true, want: "Edit"},
		{role: "page tab", want: "TabItem"},
	}
	for _, test := range tests {
		if got := atspiControlType(test.role, test.editable); got != test.want {
			t.Errorf("atspiControlType(%q, %t) = %q, want %q", test.role, test.editable, got, test.want)
		}
	}
}

func TestATSPIVisibilityStateValues(t *testing.T) {
	if atspiStateCollapsed != 5 || atspiStateSensitive != 24 || atspiStateShowing != 25 || atspiStateVisible != 30 {
		t.Fatalf("AT-SPI state values are incorrect: collapsed=%d sensitive=%d showing=%d visible=%d",
			atspiStateCollapsed, atspiStateSensitive, atspiStateShowing, atspiStateVisible)
	}
	if !atspiVisible([]uint32{(1 << 25) | (1 << 30)}) {
		t.Fatal("SHOWING and VISIBLE states should include an element")
	}
	if atspiVisible([]uint32{1 << 24}) {
		t.Fatal("SENSITIVE state alone should not make an element visible")
	}
	if !atspiHasState([]uint32{0, 1 << (33 - 32)}, 33) || atspiHasState([]uint32{1}, 33) {
		t.Fatal("AT-SPI state values spanning multiple 32-bit words were decoded incorrectly")
	}
}

func TestATSPICollapsedAndInvisibleNodesAreNotTraversed(t *testing.T) {
	if !atspiTraversable([]uint32{1 << atspiStateVisible}) {
		t.Fatal("visible node should be traversable")
	}
	if atspiTraversable([]uint32{1 << atspiStateCollapsed}) {
		t.Fatal("collapsed node should not be traversable")
	}
	if atspiTraversable([]uint32{1 << atspiStateSensitive}) {
		t.Fatal("invisible node should not be traversable")
	}

	_, include, err := atspiElementWithStates(t.Context(), nil, atspiObjectRef{
		BusName: "org.example.App",
		Path:    dbus.ObjectPath("/org/example/element"),
	}, false, "", []uint32{1<<atspiStateCollapsed | 1<<atspiStateVisible})
	if err != nil || include {
		t.Fatalf("collapsed node should be skipped without D-Bus calls: include=%t err=%v", include, err)
	}
}

func TestAppendATSPINodesKeepsPartialTreeWithinLimit(t *testing.T) {
	nodes := make([]atspiTreeNode, atspiMaxVisitedNodes-1)
	children := []atspiObjectRef{
		{BusName: "org.example.App", Path: dbus.ObjectPath("/first")},
		{BusName: "org.example.App", Path: dbus.ObjectPath("/second")},
	}
	got := appendATSPINodes(nodes, children, 2)
	if len(got) != atspiMaxVisitedNodes {
		t.Fatalf("node count = %d, want capped count %d", len(got), atspiMaxVisitedNodes)
	}
	if got[len(got)-1].ref.Path != children[0].Path {
		t.Fatalf("truncated tree retained %q, want first child %q", got[len(got)-1].ref.Path, children[0].Path)
	}
}

func TestATSPIInteractiveFilter(t *testing.T) {
	if !atspiInteractive("panel", []string{atspiActionInterface}, false) {
		t.Fatal("action interface should make an element interactive")
	}
	if !atspiInteractive("text", nil, true) {
		t.Fatal("editable text should be interactive")
	}
	if atspiInteractive("panel", nil, false) {
		t.Fatal("non-action panel should not be interactive")
	}
	if !atspiInteractive("password text", nil, false) {
		t.Fatal("password text should be interactive")
	}
}

func TestATSPIRectOnScreenAndNormalization(t *testing.T) {
	if atspiRectOnScreen(atspiRectangle{X: -10000, Y: -10000, Width: 100, Height: 30}) {
		t.Fatal("off-screen negative rectangle should be rejected")
	}
	if !atspiRectOnScreen(atspiRectangle{X: -10, Y: 5, Width: 50, Height: 20}) {
		t.Fatal("partially visible rectangle should be accepted")
	}
	if got := normalizeATSPIQuery("  Don\u2019t\t\nSave \u201CNow\u201D "); got != `don't save "now"` {
		t.Fatalf("normalizeATSPIQuery() = %q", got)
	}
	if got := atspiControlType("\u00e9lement", false); got != "\u00c9lement" {
		t.Fatalf("atspiControlType non-ASCII = %q, want %q", got, "\u00c9lement")
	}
}

func TestAppendUniqueATSPINodesDedupesBeforeBudget(t *testing.T) {
	visited := make(map[string]struct{})
	dup := atspiObjectRef{BusName: "org.example.App", Path: "/dup"}
	fresh := atspiObjectRef{BusName: "org.example.App", Path: "/fresh"}
	nodes := appendUniqueATSPINodes(nil, []atspiObjectRef{dup, dup, fresh, dup}, 1, visited)
	if len(nodes) != 2 {
		t.Fatalf("unique node count = %d, want 2", len(nodes))
	}
}

func TestRectangleOverlapRatio(t *testing.T) {
	target := WindowInfo{X: 10, Y: 20, Width: 100, Height: 80}
	if got := rectangleOverlapRatio(atspiRectangle{X: 10, Y: 20, Width: 100, Height: 80}, target); got != 1 {
		t.Fatalf("full overlap = %v, want 1", got)
	}
	if got := rectangleOverlapRatio(atspiRectangle{X: 60, Y: 20, Width: 100, Height: 80}, target); got != 0.5 {
		t.Fatalf("half overlap = %v, want 0.5", got)
	}
}

func TestATSPIWindowFallbackRequiresTitleMatch(t *testing.T) {
	target := WindowInfo{Title: "Brave", X: 10, Y: 20, Width: 100, Height: 80}
	overlappingWindow := atspiRectangle{X: 10, Y: 20, Width: 100, Height: 80}

	if got := atspiWindowScoreValue("Visual Studio Code", target, &overlappingWindow, true); got != 0 {
		t.Fatalf("unrelated app scored %d with a full geometry overlap, want 0", got)
	}
	if got := atspiWindowScoreValue("Brave", target, &overlappingWindow, true); got <= 0 {
		t.Fatalf("title-matching app scored %d, want a positive score", got)
	}
}

func TestATSPIQuerySkipsMetadataForNonmatches(t *testing.T) {
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		t.Skip("requires a session bus (dbus-run-session)")
	}
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ref := atspiObjectRef{BusName: conn.Names()[0], Path: "/test"}
	var properties, interfaces, roles atomic.Int32
	if err := conn.ExportMethodTable(map[string]any{
		"GetAll": func(string) (map[string]dbus.Variant, *dbus.Error) {
			properties.Add(1)
			return map[string]dbus.Variant{
				"Name":         dbus.MakeVariant("Save File"),
				"AccessibleId": dbus.MakeVariant("button42"),
			}, nil
		},
	}, ref.Path, atspiPropertiesInterface); err != nil {
		t.Fatal(err)
	}
	if err := conn.ExportMethodTable(map[string]any{
		"GetInterfaces": func() ([]string, *dbus.Error) {
			interfaces.Add(1)
			return []string{atspiComponentInterface}, nil
		},
		"GetRoleName": func() (string, *dbus.Error) {
			roles.Add(1)
			return "button", nil
		},
	}, ref.Path, atspiAccessibleInterface); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for _, query := range []string{"missing", "save", "42", ""} {
		data, match, err := readATSPIElementData(ctx, conn, ref, query)
		want := query != "missing"
		if err != nil || match != want {
			t.Fatalf("%q: match=%t err=%v", query, match, err)
		}
		var calls int32
		if want {
			calls = 1
			if data.role != "button" || len(data.interfaces) != 1 {
				t.Fatalf("%q: incomplete metadata: %+v", query, data)
			}
		}
		if p, i, r := properties.Swap(0), interfaces.Swap(0), roles.Swap(0); p != 1 || i != calls || r != calls {
			t.Fatalf("%q: GetAll=%d GetInterfaces=%d GetRoleName=%d", query, p, i, r)
		}
	}
}
