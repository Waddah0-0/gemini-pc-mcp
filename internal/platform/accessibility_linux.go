//go:build linux

package platform

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/godbus/dbus/v5"
)

const (
	atspiAccessibleInterface = "org.a11y.atspi.Accessible"
	atspiComponentInterface  = "org.a11y.atspi.Component"
	atspiActionInterface     = "org.a11y.atspi.Action"
	atspiEditableInterface   = "org.a11y.atspi.EditableText"
	atspiPropertiesInterface = "org.freedesktop.DBus.Properties"
	atspiDesktopService      = "org.a11y.atspi.Registry"
	atspiDesktopPath         = "/org/a11y/atspi/accessible/root"
	atspiCoordinateScreen    = uint32(0)
	atspiStateEnabled        = uint32(8)
	atspiStateEditable       = uint32(7)
	atspiStateCollapsed      = uint32(5)
	atspiStateSensitive      = uint32(24)
	atspiStateShowing        = uint32(25)
	atspiStateVisible        = uint32(30)
	atspiMaxVisitedNodes     = 5000
	atspiMaxDepth            = 64
	atspiMaxConcurrentNodes  = 8
)

type atspiObjectRef struct {
	BusName string
	Path    dbus.ObjectPath
}

type atspiRectangle struct {
	X      int32
	Y      int32
	Width  int32
	Height int32
}

type atspiTreeNode struct {
	ref   atspiObjectRef
	depth int
}

func (b *linuxBackend) InspectUI(ctx context.Context, opts UIInspectOptions) ([]UIElement, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	target, err := b.findUIInspectionWindow(ctx, opts.WindowHandle)
	if err != nil {
		return nil, "", err
	}
	conn, err := connectATSPI(ctx)
	if err != nil {
		return nil, target.Title, err
	}
	defer conn.Close()

	windowRef, err := findATSPIWindow(ctx, conn, target)
	if err != nil {
		return nil, target.Title, err
	}
	elems, err := inspectATSPIDescendants(ctx, conn, windowRef, opts)
	if err != nil {
		return nil, target.Title, err
	}
	return elems, target.Title, nil
}

func (b *linuxBackend) findUIInspectionWindow(ctx context.Context, handle uint64) (WindowInfo, error) {
	windows, err := b.ListWindows(ctx, "")
	if err != nil {
		return WindowInfo{}, err
	}
	for _, window := range windows {
		if handle != 0 && window.Handle == handle {
			return window, nil
		}
		if handle == 0 && window.Active {
			return window, nil
		}
	}
	if handle != 0 {
		return WindowInfo{}, fmt.Errorf("X11 window %#x is not available for accessibility inspection", handle)
	}
	return WindowInfo{}, errors.New("no active X11 window found for accessibility inspection")
}

func connectATSPI(ctx context.Context) (*dbus.Conn, error) {
	sessionBus, err := dbus.SessionBus()
	if err != nil {
		return nil, fmt.Errorf("connect to the desktop D-Bus session: %w", err)
	}
	var address string
	call := sessionBus.Object("org.a11y.Bus", dbus.ObjectPath("/org/a11y/bus")).
		CallWithContext(ctx, "org.a11y.Bus.GetAddress", 0)
	if err := call.Store(&address); err != nil {
		return nil, fmt.Errorf("locate the AT-SPI accessibility bus: %w", err)
	}
	if strings.TrimSpace(address) == "" {
		return nil, errors.New("the desktop returned an empty AT-SPI bus address")
	}
	conn, err := dbus.Connect(address, dbus.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("connect to the AT-SPI accessibility bus: %w", err)
	}
	return conn, nil
}

func findATSPIWindow(ctx context.Context, conn *dbus.Conn, target WindowInfo) (atspiObjectRef, error) {
	desktop := atspiObjectRef{BusName: atspiDesktopService, Path: dbus.ObjectPath(atspiDesktopPath)}
	apps, err := atspiChildren(ctx, conn, desktop)
	if err != nil {
		return atspiObjectRef{}, fmt.Errorf("list AT-SPI applications: %w", err)
	}
	if len(apps) == 0 {
		return atspiObjectRef{}, errors.New("the AT-SPI desktop has no registered applications")
	}

	var matchingApps []atspiObjectRef
	matchedSet := make(map[string]struct{})
	if target.PID != 0 {
		pids := make([]uint32, len(apps))
		sem := make(chan struct{}, atspiMaxConcurrentNodes)
		var wg sync.WaitGroup
		for i, app := range apps {
			wg.Add(1)
			go func(idx int, busName string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				if pid, err := atspiConnectionPID(ctx, conn, busName); err == nil {
					pids[idx] = pid
				}
			}(i, app.BusName)
		}
		wg.Wait()
		for i, app := range apps {
			if pids[i] == target.PID {
				matchingApps = append(matchingApps, app)
				matchedSet[atspiNodeKey(app)] = struct{}{}
			}
		}
	}
	if len(matchingApps) > 0 {
		if ref, ok := bestATSPIWindow(ctx, conn, matchingApps, target, false); ok {
			return ref, nil
		}
		for _, app := range matchingApps {
			children, err := atspiChildren(ctx, conn, app)
			if err == nil && len(children) == 1 {
				return children[0], nil
			}
		}
	}
	remainingApps := apps
	if len(matchedSet) > 0 {
		remainingApps = make([]atspiObjectRef, 0, len(apps)-len(matchedSet))
		for _, app := range apps {
			if _, seen := matchedSet[atspiNodeKey(app)]; !seen {
				remainingApps = append(remainingApps, app)
			}
		}
	}
	if len(remainingApps) > 0 {
		if ref, ok := bestATSPIWindow(ctx, conn, remainingApps, target, true); ok {
			return ref, nil
		}
	}
	return atspiObjectRef{}, fmt.Errorf(
		"no AT-SPI window matched X11 window %q (pid %d); ensure the target application exposes its accessibility tree",
		target.Title, target.PID,
	)
}

func atspiNodeKey(ref atspiObjectRef) string {
	return ref.BusName + "\x00" + string(ref.Path)
}

func atspiConnectionPID(ctx context.Context, conn *dbus.Conn, busName string) (uint32, error) {
	var pid uint32
	err := conn.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.GetConnectionUnixProcessID", 0, busName).Store(&pid)
	return pid, err
}

func bestATSPIWindow(ctx context.Context, conn *dbus.Conn, apps []atspiObjectRef, target WindowInfo, requireTitleMatch bool) (atspiObjectRef, bool) {
	type appBest struct {
		ref   atspiObjectRef
		score int
	}
	results := make([]appBest, len(apps))
	sem := make(chan struct{}, atspiMaxConcurrentNodes)
	var wg sync.WaitGroup
	for i, app := range apps {
		wg.Add(1)
		go func(idx int, app atspiObjectRef) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			children, err := atspiChildren(ctx, conn, app)
			candidates := children
			if err != nil || len(candidates) == 0 {
				candidates = []atspiObjectRef{app}
			}
			localBest := appBest{}
			for _, candidate := range candidates {
				if ctx.Err() != nil {
					break
				}
				score, err := atspiWindowScore(ctx, conn, candidate, target, requireTitleMatch)
				if err == nil && score > localBest.score {
					localBest = appBest{ref: candidate, score: score}
				}
			}
			results[idx] = localBest
		}(i, app)
	}
	wg.Wait()

	bestScore := 0
	var best atspiObjectRef
	for _, r := range results {
		if r.score > bestScore {
			bestScore = r.score
			best = r.ref
		}
	}
	return best, bestScore > 0
}

func atspiWindowScore(ctx context.Context, conn *dbus.Conn, ref atspiObjectRef, target WindowInfo, requireTitleMatch bool) (int, error) {
	properties, err := atspiProperties(ctx, conn, ref)
	if err != nil {
		return 0, err
	}
	name := atspiStringProperty(properties, "Name")
	var rect *atspiRectangle
	if bounds, err := atspiExtents(ctx, conn, ref); err == nil {
		rect = &bounds
	}
	return atspiWindowScoreValue(name, target, rect, requireTitleMatch), nil
}

var atspiQuoteReplacer = strings.NewReplacer(
	"\u2018", "'",
	"\u2019", "'",
	"\u201C", `"`,
	"\u201D", `"`,
	"\u2013", "-",
	"\u2014", "-",
)

func normalizeATSPIQuery(s string) string {
	s = strings.ToLower(atspiQuoteReplacer.Replace(s))
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	return strings.Join(fields, " ")
}

func atspiWindowScoreValue(name string, target WindowInfo, rect *atspiRectangle, requireTitleMatch bool) int {
	name = normalizeATSPIQuery(name)
	title := normalizeATSPIQuery(target.Title)
	score := 0
	switch {
	case name != "" && title != "" && name == title:
		score = 1000
	case name != "" && title != "" && (strings.Contains(name, title) || strings.Contains(title, name)):
		score = 500
	}
	if requireTitleMatch && score == 0 {
		return 0
	}
	if rect != nil {
		if overlap := rectangleOverlapRatio(*rect, target); overlap > 0 {
			score += int(math.Round(overlap * 200))
		}
	}
	return score
}

func rectangleOverlapRatio(rect atspiRectangle, target WindowInfo) float64 {
	left := max(int(rect.X), target.X)
	top := max(int(rect.Y), target.Y)
	right := min(int(rect.X+rect.Width), target.X+target.Width)
	bottom := min(int(rect.Y+rect.Height), target.Y+target.Height)
	if right <= left || bottom <= top || target.Width <= 0 || target.Height <= 0 {
		return 0
	}
	overlap := float64((right - left) * (bottom - top))
	area := float64(target.Width * target.Height)
	return overlap / area
}

func inspectATSPIDescendants(ctx context.Context, conn *dbus.Conn, root atspiObjectRef, opts UIInspectOptions) ([]UIElement, error) {
	maxElements := opts.MaxElements
	if maxElements <= 0 {
		maxElements = 150
	}
	if maxElements > 400 {
		maxElements = 400
	}

	queue, err := atspiChildren(ctx, conn, root)
	if err != nil {
		return nil, fmt.Errorf("read AT-SPI window children: %w", err)
	}
	visited := make(map[string]struct{})
	nodes := appendUniqueATSPINodes(nil, queue, 1, visited)
	results := make([]UIElement, 0, min(maxElements, 64))
	query := normalizeATSPIQuery(opts.Query)

	for cursor := 0; cursor < len(nodes); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batchEnd := min(cursor+atspiMaxConcurrentNodes, len(nodes))
		batch := nodes[cursor:batchEnd]
		cursor = batchEnd

		nodeResults := make([]atspiNodeResult, len(batch))
		var workers sync.WaitGroup
		for i, node := range batch {
			workers.Add(1)
			go func(index int, node atspiTreeNode) {
				defer workers.Done()
				nodeResults[index] = inspectATSPINode(ctx, conn, node, opts.InteractiveOnly, query)
			}(i, node)
		}
		workers.Wait()
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		for _, nodeResult := range nodeResults {
			if nodeResult.include {
				results = append(results, nodeResult.element)
				if len(results) >= maxElements {
					return results, nil
				}
			}
			if nodeResult.childrenErr == nil {
				nodes = appendUniqueATSPINodes(nodes, nodeResult.children, nodeResult.depth+1, visited)
			}
		}
	}
	return results, nil
}

type atspiNodeResult struct {
	element     UIElement
	include     bool
	children    []atspiObjectRef
	childrenErr error
	depth       int
}

func inspectATSPINode(ctx context.Context, conn *dbus.Conn, node atspiTreeNode, interactiveOnly bool, query string) atspiNodeResult {
	result := atspiNodeResult{depth: node.depth}
	states, err := atspiStates(ctx, conn, node.ref)
	if err != nil || !atspiTraversable(states) {
		return result
	}

	var childResults chan atspiChildrenResult
	if node.depth < atspiMaxDepth {
		childResults = make(chan atspiChildrenResult, 1)
		go func() {
			children, err := atspiChildren(ctx, conn, node.ref)
			childResults <- atspiChildrenResult{children: children, err: err}
		}()
	}

	result.element, result.include, _ = atspiElementWithStates(ctx, conn, node.ref, interactiveOnly, query, states)
	if childResults != nil {
		children := <-childResults
		result.children = children.children
		result.childrenErr = children.err
	}
	return result
}

func appendUniqueATSPINodes(nodes []atspiTreeNode, children []atspiObjectRef, depth int, visited map[string]struct{}) []atspiTreeNode {
	remaining := atspiMaxVisitedNodes - len(nodes)
	if remaining <= 0 || len(children) == 0 {
		return nodes
	}
	unique := make([]atspiObjectRef, 0, min(len(children), remaining))
	for _, child := range children {
		if len(unique) >= remaining {
			break
		}
		key := atspiNodeKey(child)
		if _, seen := visited[key]; seen {
			continue
		}
		visited[key] = struct{}{}
		unique = append(unique, child)
	}
	return appendATSPINodes(nodes, unique, depth)
}

func appendATSPINodes(nodes []atspiTreeNode, children []atspiObjectRef, depth int) []atspiTreeNode {
	remaining := atspiMaxVisitedNodes - len(nodes)
	if remaining <= 0 {
		return nodes
	}
	if len(children) > remaining {
		children = children[:remaining]
	}
	for _, child := range children {
		nodes = append(nodes, atspiTreeNode{ref: child, depth: depth})
	}
	return nodes
}

type atspiChildrenResult struct {
	children []atspiObjectRef
	err      error
}

func atspiElementWithStates(ctx context.Context, conn *dbus.Conn, ref atspiObjectRef, interactiveOnly bool, query string, states []uint32) (UIElement, bool, error) {
	if !atspiTraversable(states) {
		return UIElement{}, false, nil
	}

	var data atspiElementDetails
	var editable bool
	if interactiveOnly && query == "" {
		// Skip GetAll(Properties) on non-interactive containers before fetching labels.
		var interfacesErr error
		var wg sync.WaitGroup
		wg.Go(func() {
			data.interfaces, interfacesErr = atspiInterfaces(ctx, conn, ref)
		})
		role, roleErr := atspiRoleName(ctx, conn, ref)
		wg.Wait()
		if err := errors.Join(interfacesErr, roleErr); err != nil {
			return UIElement{}, false, err
		}
		data.role = role
		if !containsString(data.interfaces, atspiComponentInterface) {
			return UIElement{}, false, nil
		}
		editable = containsString(data.interfaces, atspiEditableInterface) || atspiHasState(states, atspiStateEditable)
		if !atspiInteractive(data.role, data.interfaces, editable) {
			return UIElement{}, false, nil
		}
		props, err := atspiProperties(ctx, conn, ref)
		if err != nil {
			return UIElement{}, false, err
		}
		data.properties = props
	} else {
		var match bool
		var err error
		data, match, err = readATSPIElementData(ctx, conn, ref, query)
		if err != nil || !match {
			return UIElement{}, false, err
		}
		if !containsString(data.interfaces, atspiComponentInterface) {
			return UIElement{}, false, nil
		}
		editable = containsString(data.interfaces, atspiEditableInterface) || atspiHasState(states, atspiStateEditable)
		if interactiveOnly && !atspiInteractive(data.role, data.interfaces, editable) {
			return UIElement{}, false, nil
		}
	}

	name := atspiStringProperty(data.properties, "Name")
	automationID := atspiStringProperty(data.properties, "AccessibleId")
	if !interactiveOnly && name == "" && automationID == "" {
		return UIElement{}, false, nil
	}

	rect, err := atspiExtents(ctx, conn, ref)
	if err != nil || !atspiRectOnScreen(rect) {
		return UIElement{}, false, err
	}
	x, y, width, height := int(rect.X), int(rect.Y), int(rect.Width), int(rect.Height)
	return UIElement{
		Name:         name,
		ControlType:  atspiControlType(data.role, editable),
		AutomationID: automationID,
		X:            x,
		Y:            y,
		Width:        width,
		Height:       height,
		CenterX:      x + width/2,
		CenterY:      y + height/2,
		Enabled:      atspiHasState(states, atspiStateEnabled) || atspiHasState(states, atspiStateSensitive),
	}, true, nil
}

func atspiRectOnScreen(rect atspiRectangle) bool {
	return rect.Width > 1 && rect.Height > 1 && rect.X+rect.Width > 0 && rect.Y+rect.Height > 0
}

type atspiElementDetails struct {
	properties map[string]dbus.Variant
	interfaces []string
	role       string
}

func readATSPIElementData(ctx context.Context, conn *dbus.Conn, ref atspiObjectRef, query string) (atspiElementDetails, bool, error) {
	var data atspiElementDetails
	var propertiesErr, interfacesErr error
	var wg sync.WaitGroup
	readProperties := func() {
		data.properties, propertiesErr = atspiProperties(ctx, conn, ref)
	}
	if query == "" {
		wg.Go(readProperties)
	} else {
		// Reject nonmatches before issuing either metadata request.
		readProperties()
		if propertiesErr != nil {
			return data, false, propertiesErr
		}
		name := normalizeATSPIQuery(atspiStringProperty(data.properties, "Name"))
		id := normalizeATSPIQuery(atspiStringProperty(data.properties, "AccessibleId"))
		normQuery := normalizeATSPIQuery(query)
		if !strings.Contains(name, normQuery) && !strings.Contains(id, normQuery) {
			return data, false, nil
		}
	}

	wg.Go(func() {
		data.interfaces, interfacesErr = atspiInterfaces(ctx, conn, ref)
	})
	role, roleErr := atspiRoleName(ctx, conn, ref)
	wg.Wait()
	data.role = role
	err := errors.Join(propertiesErr, interfacesErr, roleErr)
	return data, err == nil, err
}

func atspiChildren(ctx context.Context, conn *dbus.Conn, ref atspiObjectRef) ([]atspiObjectRef, error) {
	var children []atspiObjectRef
	err := conn.Object(ref.BusName, ref.Path).
		CallWithContext(ctx, atspiAccessibleInterface+".GetChildren", 0).
		Store(&children)
	return children, err
}

func atspiProperties(ctx context.Context, conn *dbus.Conn, ref atspiObjectRef) (map[string]dbus.Variant, error) {
	properties := make(map[string]dbus.Variant)
	err := conn.Object(ref.BusName, ref.Path).
		CallWithContext(ctx, atspiPropertiesInterface+".GetAll", 0, atspiAccessibleInterface).
		Store(&properties)
	return properties, err
}

func atspiStringProperty(properties map[string]dbus.Variant, name string) string {
	if value, ok := properties[name]; ok {
		text, _ := value.Value().(string)
		return text
	}
	return ""
}

func atspiInterfaces(ctx context.Context, conn *dbus.Conn, ref atspiObjectRef) ([]string, error) {
	var interfaces []string
	err := conn.Object(ref.BusName, ref.Path).
		CallWithContext(ctx, atspiAccessibleInterface+".GetInterfaces", 0).
		Store(&interfaces)
	return interfaces, err
}

func atspiRoleName(ctx context.Context, conn *dbus.Conn, ref atspiObjectRef) (string, error) {
	var role string
	err := conn.Object(ref.BusName, ref.Path).
		CallWithContext(ctx, atspiAccessibleInterface+".GetRoleName", 0).
		Store(&role)
	return role, err
}

func atspiStates(ctx context.Context, conn *dbus.Conn, ref atspiObjectRef) ([]uint32, error) {
	var states []uint32
	err := conn.Object(ref.BusName, ref.Path).
		CallWithContext(ctx, atspiAccessibleInterface+".GetState", 0).
		Store(&states)
	return states, err
}

func atspiExtents(ctx context.Context, conn *dbus.Conn, ref atspiObjectRef) (atspiRectangle, error) {
	var rect atspiRectangle
	err := conn.Object(ref.BusName, ref.Path).
		CallWithContext(ctx, atspiComponentInterface+".GetExtents", 0, atspiCoordinateScreen).
		Store(&rect)
	return rect, err
}

func atspiVisible(states []uint32) bool {
	if len(states) == 0 {
		return true
	}
	return atspiHasState(states, atspiStateShowing) || atspiHasState(states, atspiStateVisible)
}

func atspiTraversable(states []uint32) bool {
	return atspiVisible(states) && !atspiHasState(states, atspiStateCollapsed)
}

func atspiHasState(states []uint32, state uint32) bool {
	// GetState returns 32-state bitset words, not a list of state IDs.
	word := int(state / 32)
	return word < len(states) && states[word]&(uint32(1)<<(state%32)) != 0
}

func atspiInteractive(role string, interfaces []string, editable bool) bool {
	if containsString(interfaces, atspiActionInterface) || editable {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "push button", "toggle button", "check box", "radio button", "combo box",
		"entry", "password text", "link", "menu item", "page tab", "list item", "tree item",
		"slider", "spin button", "switch", "table cell":
		return true
	default:
		return false
	}
}

func atspiControlType(role string, editable bool) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "push button":
		return "Button"
	case "toggle button":
		return "ToggleButton"
	case "check box":
		return "CheckBox"
	case "radio button":
		return "RadioButton"
	case "combo box":
		return "ComboBox"
	case "entry", "password text":
		return "Edit"
	case "text":
		if editable {
			return "Edit"
		}
		return "Text"
	case "link":
		return "Hyperlink"
	case "page tab":
		return "TabItem"
	case "menu item":
		return "MenuItem"
	case "list item":
		return "ListItem"
	case "tree item":
		return "TreeItem"
	case "slider":
		return "Slider"
	case "spin button":
		return "SpinButton"
	case "table cell":
		return "DataItem"
	default:
		words := strings.Fields(strings.ToLower(strings.TrimSpace(role)))
		for i, word := range words {
			if r, size := utf8.DecodeRuneInString(word); size > 0 {
				words[i] = string(unicode.ToUpper(r)) + word[size:]
			}
		}
		return strings.Join(words, "")
	}
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
