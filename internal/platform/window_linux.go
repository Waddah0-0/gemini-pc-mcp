//go:build linux

package platform

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

func (b *linuxBackend) ListWindows(ctx context.Context, filter string) ([]WindowInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, screen, err := openX11()
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	atoms, err := internWindowAtoms(conn)
	if err != nil {
		return nil, err
	}
	windows, err := x11ClientWindows(conn, screen.Root, atoms)
	if err != nil {
		return nil, err
	}
	active := x11WindowProperty32(conn, screen.Root, atoms.netActiveWindow, atoms.window)
	activeWindow := xproto.Window(0)
	if len(active) > 0 {
		activeWindow = xproto.Window(active[0])
	}
	filter = strings.ToLower(strings.TrimSpace(filter))
	cookies := make([]x11WindowInfoCookies, len(windows))
	for i, window := range windows {
		cookies[i] = sendX11WindowInfoRequests(conn, screen.Root, window, atoms)
	}
	procNames := make(map[uint32]string)
	result := make([]WindowInfo, 0, len(windows))
	for i := range cookies {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		info, err := readX11WindowInfoReplies(cookies[i], atoms, activeWindow, procNames)
		if err != nil || info.Title == "" {
			continue
		}
		if filter != "" && !strings.Contains(strings.ToLower(info.Title), filter) &&
			!strings.Contains(strings.ToLower(info.Process), filter) {
			continue
		}
		result = append(result, info)
	}
	return result, nil
}

func (b *linuxBackend) ManageWindow(ctx context.Context, req WindowManageRequest) (*WindowInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, screen, err := openX11()
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	atoms, err := internWindowAtoms(conn)
	if err != nil {
		return nil, err
	}
	if req.Handle > uint64(^uint32(0)) {
		return nil, fmt.Errorf("window handle %#x is outside the X11 window ID range", req.Handle)
	}
	window := xproto.Window(req.Handle)
	if window == 0 && strings.TrimSpace(req.TitleContains) != "" {
		windows, err := x11ClientWindows(conn, screen.Root, atoms)
		if err != nil {
			return nil, err
		}
		filter := strings.ToLower(strings.TrimSpace(req.TitleContains))
		for _, candidate := range windows {
			info, err := x11WindowInfo(conn, screen.Root, candidate, atoms, 0)
			if err == nil && (strings.Contains(strings.ToLower(info.Title), filter) ||
				strings.Contains(strings.ToLower(info.Process), filter)) {
				window = candidate
				break
			}
		}
		if window == 0 {
			return nil, fmt.Errorf("no window found matching %q", req.TitleContains)
		}
	}
	if window == 0 {
		return nil, errors.New("either handle or title_contains is required")
	}
	if _, err := xproto.GetWindowAttributes(conn, window).Reply(); err != nil {
		return nil, fmt.Errorf("window %#x is unavailable: %w", window, err)
	}
	active := x11WindowProperty32(conn, screen.Root, atoms.netActiveWindow, atoms.window)
	var activeWindow xproto.Window
	if len(active) > 0 {
		activeWindow = xproto.Window(active[0])
	}
	before, err := x11WindowInfo(conn, screen.Root, window, atoms, activeWindow)
	if err != nil {
		return nil, fmt.Errorf("read X11 window state: %w", err)
	}

	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "focus":
		err = sendWindowMessage(conn, screen.Root, window, atoms.netActiveWindow, []uint32{2, 0, 0, 0, 0})
	case "minimize":
		err = sendWindowMessage(conn, screen.Root, window, atoms.wmChangeState, []uint32{3, 0, 0, 0, 0})
	case "maximize":
		err = sendWindowStateMessage(conn, screen.Root, window, atoms, 1)
	case "restore":
		if err = sendWindowStateMessage(conn, screen.Root, window, atoms, 0); err == nil {
			if err = xproto.MapWindowChecked(conn, window).Check(); err == nil {
				err = sendWindowMessage(conn, screen.Root, window, atoms.netActiveWindow, []uint32{2, 0, 0, 0, 0})
			}
		}
	case "close":
		err = sendWindowMessage(conn, screen.Root, window, atoms.netCloseWindow, []uint32{0, 0, 0, 0, 0})
	case "move_resize":
		if req.Width <= 0 || req.Height <= 0 {
			return nil, errors.New("width and height must be > 0 for move_resize")
		}
		if req.X < -32768 || req.X > 32767 || req.Y < -32768 || req.Y > 32767 ||
			req.Width > 65535 || req.Height > 65535 {
			return nil, errors.New("window geometry is outside the X11 coordinate range")
		}
		if before.Maximized {
			if err = sendWindowStateMessage(conn, screen.Root, window, atoms, 0); err != nil {
				return nil, fmt.Errorf("clear maximized state before move_resize: %w", err)
			}
		}
		err = sendWindowMessage(conn, screen.Root, window, atoms.netMoveResizeWindow,
			[]uint32{1 | 0xF00 | 0x2000, uint32(int32(req.X)), uint32(int32(req.Y)), uint32(req.Width), uint32(req.Height)})
	default:
		return nil, fmt.Errorf("unsupported window action %q", req.Action)
	}
	if err != nil {
		return nil, fmt.Errorf("manage X11 window: %w", err)
	}
	if err := sleepContext(ctx, 50*time.Millisecond); err != nil {
		return nil, err
	}
	active = x11WindowProperty32(conn, screen.Root, atoms.netActiveWindow, atoms.window)
	activeWindow = 0
	if len(active) > 0 {
		activeWindow = xproto.Window(active[0])
	}
	info, err := x11WindowInfo(conn, screen.Root, window, atoms, activeWindow)
	if err != nil {
		if action == "close" {
			return &before, nil
		}
		return nil, fmt.Errorf("read updated X11 window state: %w", err)
	}
	return &info, nil
}

type x11WindowAtoms struct {
	window              xproto.Atom
	utf8String          xproto.Atom
	netClientList       xproto.Atom
	netClientStacking   xproto.Atom
	netActiveWindow     xproto.Atom
	netWMName           xproto.Atom
	netWMPID            xproto.Atom
	netWMState          xproto.Atom
	netWMStateHidden    xproto.Atom
	netMaxVert          xproto.Atom
	netMaxHorz          xproto.Atom
	netCloseWindow      xproto.Atom
	netMoveResizeWindow xproto.Atom
	wmName              xproto.Atom
	wmChangeState       xproto.Atom
}

func internWindowAtoms(conn *xgb.Conn) (x11WindowAtoms, error) {
	names := []string{
		"WINDOW", "UTF8_STRING", "_NET_CLIENT_LIST", "_NET_CLIENT_LIST_STACKING",
		"_NET_ACTIVE_WINDOW", "_NET_WM_NAME", "_NET_WM_PID", "_NET_WM_STATE",
		"_NET_WM_STATE_HIDDEN", "_NET_WM_STATE_MAXIMIZED_VERT", "_NET_WM_STATE_MAXIMIZED_HORZ",
		"_NET_CLOSE_WINDOW", "_NET_MOVERESIZE_WINDOW",
		"WM_NAME", "WM_CHANGE_STATE",
	}
	cookies := make([]xproto.InternAtomCookie, len(names))
	for i, name := range names {
		cookies[i] = xproto.InternAtom(conn, false, uint16(len(name)), name)
	}
	values := make([]xproto.Atom, len(names))
	for i, name := range names {
		reply, err := cookies[i].Reply()
		if err != nil {
			return x11WindowAtoms{}, fmt.Errorf("intern X11 atom %s: %w", name, err)
		}
		values[i] = reply.Atom
	}
	return x11WindowAtoms{
		window: values[0], utf8String: values[1], netClientList: values[2],
		netClientStacking: values[3], netActiveWindow: values[4], netWMName: values[5],
		netWMPID: values[6], netWMState: values[7], netWMStateHidden: values[8],
		netMaxVert: values[9], netMaxHorz: values[10],
		netCloseWindow: values[11], netMoveResizeWindow: values[12],
		wmName: values[13], wmChangeState: values[14],
	}, nil
}

func x11ClientWindows(conn *xgb.Conn, root xproto.Window, atoms x11WindowAtoms) ([]xproto.Window, error) {
	for _, atom := range []xproto.Atom{atoms.netClientStacking, atoms.netClientList} {
		values := x11WindowProperty32(conn, root, atom, atoms.window)
		if len(values) > 0 {
			windows := make([]xproto.Window, 0, len(values))
			for _, value := range values {
				if value != 0 {
					windows = append(windows, xproto.Window(value))
				}
			}
			return windows, nil
		}
	}
	tree, err := xproto.QueryTree(conn, root).Reply()
	if err != nil {
		return nil, fmt.Errorf("query X11 root window tree: %w", err)
	}
	return tree.Children, nil
}

type x11WindowInfoCookies struct {
	window   xproto.Window
	geometry xproto.GetGeometryCookie
	origin   xproto.TranslateCoordinatesCookie
	attrs    xproto.GetWindowAttributesCookie
	netName  xproto.GetPropertyCookie
	wmName   xproto.GetPropertyCookie
	pid      xproto.GetPropertyCookie
	state    xproto.GetPropertyCookie
}

func sendX11WindowInfoRequests(conn *xgb.Conn, root, window xproto.Window, atoms x11WindowAtoms) x11WindowInfoCookies {
	return x11WindowInfoCookies{
		window:   window,
		geometry: xproto.GetGeometry(conn, xproto.Drawable(window)),
		origin:   xproto.TranslateCoordinates(conn, window, root, 0, 0),
		attrs:    xproto.GetWindowAttributes(conn, window),
		netName:  xproto.GetProperty(conn, false, window, atoms.netWMName, atoms.utf8String, 0, 1024),
		wmName:   xproto.GetProperty(conn, false, window, atoms.wmName, xproto.GetPropertyTypeAny, 0, 1024),
		pid:      xproto.GetProperty(conn, false, window, atoms.netWMPID, xproto.AtomCardinal, 0, 4096),
		state:    xproto.GetProperty(conn, false, window, atoms.netWMState, xproto.AtomAtom, 0, 4096),
	}
}

func readX11WindowInfoReplies(c x11WindowInfoCookies, atoms x11WindowAtoms, activeWindow xproto.Window, procNames map[uint32]string) (WindowInfo, error) {
	geometry, geomErr := c.geometry.Reply()
	origin, originErr := c.origin.Reply()
	attrs, attrsErr := c.attrs.Reply()
	netNameReply, netNameErr := c.netName.Reply()
	wmNameReply, wmNameErr := c.wmName.Reply()
	pidReply, pidErr := c.pid.Reply()
	stateReply, stateErr := c.state.Reply()

	if geomErr != nil {
		return WindowInfo{}, geomErr
	}
	if originErr != nil {
		return WindowInfo{}, originErr
	}
	if attrsErr != nil {
		return WindowInfo{}, attrsErr
	}

	var title string
	if netNameErr == nil && len(netNameReply.Value) > 0 {
		title = strings.TrimSpace(strings.TrimRight(string(netNameReply.Value), "\x00"))
	}
	if title == "" && wmNameErr == nil && len(wmNameReply.Value) > 0 {
		title = strings.TrimSpace(strings.TrimRight(string(wmNameReply.Value), "\x00"))
	}

	var pid uint32
	if pidErr == nil {
		if pidValues := decodeX11Property32(pidReply); len(pidValues) > 0 {
			pid = pidValues[0]
		}
	}
	process := ""
	if pid != 0 {
		if cached, ok := procNames[pid]; ok {
			process = cached
		} else {
			process = linuxProcessName(pid)
			if procNames != nil {
				procNames[pid] = process
			}
		}
	}

	minimized, maxVert, maxHorz := false, false, false
	if stateErr == nil {
		for _, value := range decodeX11Property32(stateReply) {
			switch xproto.Atom(value) {
			case atoms.netWMStateHidden:
				minimized = true
			case atoms.netMaxVert:
				maxVert = true
			case atoms.netMaxHorz:
				maxHorz = true
			}
		}
	}
	return WindowInfo{
		Handle:    uint64(c.window),
		Title:     title,
		Process:   process,
		PID:       pid,
		X:         int(origin.DstX),
		Y:         int(origin.DstY),
		Width:     int(geometry.Width),
		Height:    int(geometry.Height),
		Active:    c.window == activeWindow,
		Minimized: minimized || attrs.MapState != xproto.MapStateViewable,
		Maximized: maxVert && maxHorz,
	}, nil
}

func x11WindowInfo(conn *xgb.Conn, root, window xproto.Window, atoms x11WindowAtoms, activeWindow xproto.Window) (WindowInfo, error) {
	cookies := sendX11WindowInfoRequests(conn, root, window, atoms)
	return readX11WindowInfoReplies(cookies, atoms, activeWindow, nil)
}

func x11WindowProperty32(conn *xgb.Conn, window xproto.Window, property, propertyType xproto.Atom) []uint32 {
	reply, err := xproto.GetProperty(conn, false, window, property, propertyType, 0, 4096).Reply()
	if err != nil {
		return nil
	}
	return decodeX11Property32(reply)
}

func decodeX11Property32(reply *xproto.GetPropertyReply) []uint32 {
	if reply == nil || reply.Format != 32 || len(reply.Value) < 4 {
		return nil
	}
	values := make([]uint32, len(reply.Value)/4)
	for i := range values {
		values[i] = binary.LittleEndian.Uint32(reply.Value[i*4 : i*4+4])
	}
	return values
}

func sendWindowMessage(conn *xgb.Conn, root, window xproto.Window, atom xproto.Atom, data []uint32) error {
	event := xproto.ClientMessageEvent{
		Format: 32, Window: window, Type: atom,
		Data: xproto.ClientMessageDataUnionData32New(data),
	}
	return xproto.SendEventChecked(conn, false, root,
		xproto.EventMaskSubstructureNotify|xproto.EventMaskSubstructureRedirect,
		string(event.Bytes())).Check()
}

func sendWindowStateMessage(conn *xgb.Conn, root, window xproto.Window, atoms x11WindowAtoms, action uint32) error {
	event := xproto.ClientMessageEvent{
		Format: 32, Window: window, Type: atoms.netWMState,
		Data: xproto.ClientMessageDataUnionData32New([]uint32{action, uint32(atoms.netMaxVert), uint32(atoms.netMaxHorz), 2, 0}),
	}
	return xproto.SendEventChecked(conn, false, root,
		xproto.EventMaskSubstructureNotify|xproto.EventMaskSubstructureRedirect,
		string(event.Bytes())).Check()
}

func linuxProcessName(pid uint32) string {
	if pid == 0 {
		return ""
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err == nil {
		return strings.TrimSpace(string(data))
	}
	data, err = os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return ""
	}
	name, _, _, ok := parseLinuxProcStat(string(data))
	if !ok {
		return ""
	}
	return name
}
