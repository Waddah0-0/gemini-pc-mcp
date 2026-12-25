//go:build windows

package platform

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Pure-Go COM client for Windows UI Automation (UIAutomationCore via ole32/oleaut32).
// Runs on a dedicated MTA OS thread with IUIAutomationCacheRequest + AutomationElementMode_None
// + FindAllBuildCache, eliminating PowerShell/CLR startup (~1.2s, ~60 MB) and JSON serialization.

var (
	clsidCUIAutomation = windows.GUID{
		Data1: 0xff48dba4,
		Data2: 0x60ef,
		Data3: 0x4201,
		Data4: [8]byte{0xaa, 0x87, 0x54, 0x10, 0x3e, 0xef, 0x59, 0x4e},
	}
	iidIUIAutomation = windows.GUID{
		Data1: 0x30cbe57d,
		Data2: 0xd9d0,
		Data3: 0x452a,
		Data4: [8]byte{0xab, 0x13, 0x7a, 0xc5, 0xac, 0x48, 0x25, 0xee},
	}
)

const (
	clsctxInprocServer = 0x1

	uiaTreeScopeElement     = 0x1
	uiaTreeScopeDescendants = 0x4

	uiaAutomationElementModeNone = 0x0

	uiaPropBoundingRectangle = 30001
	uiaPropControlType       = 30003
	uiaPropName              = 30005
	uiaPropIsEnabled         = 30010
	uiaPropAutomationID      = 30011
	uiaPropIsOffscreen       = 30022

	vtI4   = 3
	vtBool = 11
)

// Exact 64-bit Windows COM VARIANT layout (24 bytes on amd64/arm64).
type comVariant struct {
	VT        uint16
	Reserved1 uint16
	Reserved2 uint16
	Reserved3 uint16
	Data      [16]byte
}

func makeVariantBool(v bool) comVariant {
	var out comVariant
	out.VT = vtBool
	if v {
		// VARIANT_TRUE is -1 (0xFFFF).
		out.Data[0] = 0xFF
		out.Data[1] = 0xFF
	}
	return out
}

func makeVariantI4(v int32) comVariant {
	var out comVariant
	out.VT = vtI4
	binary.LittleEndian.PutUint32(out.Data[:4], uint32(v))
	return out
}

// COM vtable wrappers typed as Go pointers to avoid uintptr->unsafe.Pointer conversions.
type comObject struct {
	vtbl *[80]uintptr
}

const (
	// IUnknown
	vtblRelease = 2

	// IUIAutomation
	vtblUIAElementFromHandle               = 6
	vtblUIACreateCacheRequest              = 20
	vtblUIACreatePropertyCondition         = 23
	vtblUIACreateAndCondition              = 25
	vtblUIACreateOrConditionFromNativeArr  = 30

	// IUIAutomationCacheRequest
	vtblCRAddProperty               = 3
	vtblCRPutTreeScope              = 7
	vtblCRPutAutomationElementMode  = 11

	// IUIAutomationElement
	vtblElemFindAllBuildCache        = 8
	vtblElemGetCachedControlType     = 53
	vtblElemGetCachedName            = 55
	vtblElemGetCachedIsEnabled       = 60
	vtblElemGetCachedAutomationID    = 61
	vtblElemGetCachedBoundingRect    = 75

	// IUIAutomationElementArray
	vtblArrGetLength  = 3
	vtblArrGetElement = 4
)

func comRelease(obj *comObject) {
	if obj != nil {
		syscall.SyscallN(obj.vtbl[vtblRelease], uintptr(unsafe.Pointer(obj)))
	}
}

func hrFailed(hr uintptr) bool {
	return int32(hr) < 0
}

func readAndFreeBSTR(bstr *uint16) string {
	if bstr == nil {
		return ""
	}
	defer procSysFreeString.Call(uintptr(unsafe.Pointer(bstr)))
	n, _, _ := procSysStringLen.Call(uintptr(unsafe.Pointer(bstr)))
	if n == 0 {
		return ""
	}
	return windows.UTF16ToString(unsafe.Slice(bstr, int(n)))
}

var interactiveControlTypeIDs = []int32{
	50000, // Button
	50004, // Edit
	50003, // ComboBox
	50002, // CheckBox
	50013, // RadioButton
	50011, // MenuItem
	50019, // TabItem
	50005, // Hyperlink
	50007, // ListItem
	50024, // TreeItem
	50015, // Slider
	50031, // SplitButton
	50029, // DataItem
	50030, // Document
}

var uiaControlTypeNames = map[int32]string{
	50000: "Button",
	50001: "Calendar",
	50002: "CheckBox",
	50003: "ComboBox",
	50004: "Edit",
	50005: "Hyperlink",
	50006: "Image",
	50007: "ListItem",
	50008: "List",
	50009: "Menu",
	50010: "MenuBar",
	50011: "MenuItem",
	50012: "ProgressBar",
	50013: "RadioButton",
	50014: "ScrollBar",
	50015: "Slider",
	50016: "Spinner",
	50017: "StatusBar",
	50018: "Tab",
	50019: "TabItem",
	50020: "Text",
	50021: "ToolBar",
	50022: "ToolTip",
	50023: "Tree",
	50024: "TreeItem",
	50025: "Custom",
	50026: "Group",
	50027: "Thumb",
	50028: "DataGrid",
	50029: "DataItem",
	50030: "Document",
	50031: "SplitButton",
	50032: "Window",
	50033: "Pane",
	50034: "Header",
	50035: "HeaderItem",
	50036: "Table",
	50037: "TitleBar",
	50038: "Separator",
	50039: "SemanticZoom",
	50040: "AppBar",
}

func uiaControlTypeName(id int32) string {
	if name, ok := uiaControlTypeNames[id]; ok {
		return name
	}
	return fmt.Sprintf("ControlType(%d)", id)
}

func cleanUIAText(s string) string {
	if s == "" {
		return ""
	}
	needsClean := false
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 {
			needsClean = true
			break
		}
	}
	if !needsClean {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 {
			b.WriteByte(' ')
		} else {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// normalizeUIAQuery matches the PowerShell worker's query normalization:
// lowercase, smart quotes -> ASCII quotes, collapsed whitespace.
func normalizeUIAQuery(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		switch r {
		case '\u2018', '\u2019':
			r = '\''
		case '\u201C', '\u201D':
			r = '"'
		}
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' || r == '\v' {
			if !prevSpace && b.Len() > 0 {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		prevSpace = false
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

type comUIAReq struct {
	hwnd            uintptr
	maxElements     int
	interactiveOnly bool
	query           string
	resCh           chan comUIARes
}

type comUIARes struct {
	elems []UIElement
	err   error
}

type comUIAWorker struct {
	mu     sync.Mutex
	closed bool
	reqCh  chan comUIAReq
	stopCh chan struct{}
	doneCh chan struct{}
	initErr error
}

func (w *comUIAWorker) ensureStarted() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("COM UIA worker closed")
	}
	if w.reqCh != nil {
		return w.initErr
	}
	if w.initErr != nil {
		return w.initErr
	}

	reqCh := make(chan comUIAReq)
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	readyCh := make(chan error, 1)

	go w.runLoop(reqCh, stopCh, doneCh, readyCh)
	err := <-readyCh
	if err != nil {
		<-doneCh
		w.initErr = err
		return err
	}
	w.reqCh = reqCh
	w.stopCh = stopCh
	w.doneCh = doneCh
	return nil
}

func (w *comUIAWorker) warmup() error {
	return w.ensureStarted()
}

func (w *comUIAWorker) close() {
	w.mu.Lock()
	w.closed = true
	stopCh := w.stopCh
	doneCh := w.doneCh
	w.reqCh = nil
	w.stopCh = nil
	w.doneCh = nil
	w.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	if doneCh != nil {
		<-doneCh
	}
}

func (w *comUIAWorker) query(ctx context.Context, hwnd uintptr, maxElements int, interactiveOnly bool, filterQuery string) ([]UIElement, error) {
	if err := w.ensureStarted(); err != nil {
		return nil, err
	}
	w.mu.Lock()
	if w.closed || w.reqCh == nil {
		w.mu.Unlock()
		return nil, errors.New("COM UIA worker closed")
	}
	reqCh := w.reqCh
	stopCh := w.stopCh
	w.mu.Unlock()

	req := comUIAReq{
		hwnd:            hwnd,
		maxElements:     maxElements,
		interactiveOnly: interactiveOnly,
		query:           filterQuery,
		resCh:           make(chan comUIARes, 1),
	}

	timeout := time.NewTimer(8 * time.Second)
	defer timeout.Stop()

	select {
	case reqCh <- req:
	case <-stopCh:
		return nil, errors.New("COM UIA worker closed")
	case <-timeout.C:
		return nil, errors.New("COM UIA worker busy/timed out")
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	select {
	case res := <-req.resCh:
		return res.elems, res.err
	case <-stopCh:
		return nil, errors.New("COM UIA worker closed")
	case <-timeout.C:
		return nil, errors.New("COM UIA inspect timed out")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type comUIASession struct {
	uia             *comObject
	cacheReq        *comObject
	notOffscreen    *comObject
	interactiveCond *comObject
}

func (s *comUIASession) release() {
	comRelease(s.interactiveCond)
	comRelease(s.notOffscreen)
	comRelease(s.cacheReq)
	comRelease(s.uia)
}

func initCOMUIASession() (*comUIASession, error) {
	var uia *comObject
	hr, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidCUIAutomation)),
		0,
		clsctxInprocServer,
		uintptr(unsafe.Pointer(&iidIUIAutomation)),
		uintptr(unsafe.Pointer(&uia)),
	)
	if hrFailed(hr) || uia == nil {
		return nil, fmt.Errorf("CoCreateInstance(CUIAutomation) failed: 0x%X", uint32(hr))
	}

	sess := &comUIASession{uia: uia}
	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			sess.release()
		}
	}()

	// Create CacheRequest for Name, AutomationId, ControlType, BoundingRectangle, IsEnabled, IsOffscreen.
	hr, _, _ = syscall.SyscallN(uia.vtbl[vtblUIACreateCacheRequest], uintptr(unsafe.Pointer(uia)), uintptr(unsafe.Pointer(&sess.cacheReq)))
	if hrFailed(hr) || sess.cacheReq == nil {
		return nil, fmt.Errorf("CreateCacheRequest failed: 0x%X", uint32(hr))
	}
	for _, propID := range []int32{
		uiaPropName,
		uiaPropAutomationID,
		uiaPropControlType,
		uiaPropBoundingRectangle,
		uiaPropIsEnabled,
		uiaPropIsOffscreen,
	} {
		hr, _, _ = syscall.SyscallN(sess.cacheReq.vtbl[vtblCRAddProperty], uintptr(unsafe.Pointer(sess.cacheReq)), uintptr(propID))
		if hrFailed(hr) {
			return nil, fmt.Errorf("CacheRequest.AddProperty(%d) failed: 0x%X", propID, uint32(hr))
		}
	}
	// Cache element properties only, without creating live remote COM proxies per descendant.
	_, _, _ = syscall.SyscallN(sess.cacheReq.vtbl[vtblCRPutTreeScope], uintptr(unsafe.Pointer(sess.cacheReq)), uiaTreeScopeElement)
	_, _, _ = syscall.SyscallN(sess.cacheReq.vtbl[vtblCRPutAutomationElementMode], uintptr(unsafe.Pointer(sess.cacheReq)), uiaAutomationElementModeNone)

	// IsOffscreen == false condition.
	vFalse := makeVariantBool(false)
	hr, _, _ = syscall.SyscallN(
		uia.vtbl[vtblUIACreatePropertyCondition],
		uintptr(unsafe.Pointer(uia)),
		uintptr(uiaPropIsOffscreen),
		uintptr(unsafe.Pointer(&vFalse)),
		uintptr(unsafe.Pointer(&sess.notOffscreen)),
	)
	runtime.KeepAlive(&vFalse)
	if hrFailed(hr) || sess.notOffscreen == nil {
		return nil, fmt.Errorf("CreatePropertyCondition(IsOffscreen) failed: 0x%X", uint32(hr))
	}

	// Interactive control types OR condition, ANDed with IsOffscreen == false.
	typeConds := make([]*comObject, 0, len(interactiveControlTypeIDs))
	defer func() {
		for _, c := range typeConds {
			comRelease(c)
		}
	}()
	for _, ct := range interactiveControlTypeIDs {
		vCT := makeVariantI4(ct)
		var c *comObject
		hr, _, _ = syscall.SyscallN(
			uia.vtbl[vtblUIACreatePropertyCondition],
			uintptr(unsafe.Pointer(uia)),
			uintptr(uiaPropControlType),
			uintptr(unsafe.Pointer(&vCT)),
			uintptr(unsafe.Pointer(&c)),
		)
		runtime.KeepAlive(&vCT)
		if hrFailed(hr) || c == nil {
			return nil, fmt.Errorf("CreatePropertyCondition(ControlType=%d) failed: 0x%X", ct, uint32(hr))
		}
		typeConds = append(typeConds, c)
	}

	var orCond *comObject
	hr, _, _ = syscall.SyscallN(
		uia.vtbl[vtblUIACreateOrConditionFromNativeArr],
		uintptr(unsafe.Pointer(uia)),
		uintptr(unsafe.Pointer(&typeConds[0])),
		uintptr(len(typeConds)),
		uintptr(unsafe.Pointer(&orCond)),
	)
	if hrFailed(hr) || orCond == nil {
		return nil, fmt.Errorf("CreateOrConditionFromNativeArray failed: 0x%X", uint32(hr))
	}
	defer comRelease(orCond)

	hr, _, _ = syscall.SyscallN(
		uia.vtbl[vtblUIACreateAndCondition],
		uintptr(unsafe.Pointer(uia)),
		uintptr(unsafe.Pointer(sess.notOffscreen)),
		uintptr(unsafe.Pointer(orCond)),
		uintptr(unsafe.Pointer(&sess.interactiveCond)),
	)
	if hrFailed(hr) || sess.interactiveCond == nil {
		return nil, fmt.Errorf("CreateAndCondition failed: 0x%X", uint32(hr))
	}

	cleanupOnErr = false
	return sess, nil
}

func (s *comUIASession) inspect(hwnd uintptr, maxElements int, interactiveOnly bool, filterQuery string) ([]UIElement, error) {
	var root *comObject
	hr, _, _ := syscall.SyscallN(
		s.uia.vtbl[vtblUIAElementFromHandle],
		uintptr(unsafe.Pointer(s.uia)),
		hwnd,
		uintptr(unsafe.Pointer(&root)),
	)
	if hrFailed(hr) || root == nil {
		return []UIElement{}, nil
	}
	defer comRelease(root)

	cond := s.notOffscreen
	if interactiveOnly {
		cond = s.interactiveCond
	}

	var arr *comObject
	hr, _, _ = syscall.SyscallN(
		root.vtbl[vtblElemFindAllBuildCache],
		uintptr(unsafe.Pointer(root)),
		uiaTreeScopeDescendants,
		uintptr(unsafe.Pointer(cond)),
		uintptr(unsafe.Pointer(s.cacheReq)),
		uintptr(unsafe.Pointer(&arr)),
	)
	if hrFailed(hr) || arr == nil {
		return []UIElement{}, nil
	}
	defer comRelease(arr)

	var length int32
	hr, _, _ = syscall.SyscallN(arr.vtbl[vtblArrGetLength], uintptr(unsafe.Pointer(arr)), uintptr(unsafe.Pointer(&length)))
	if hrFailed(hr) || length <= 0 {
		return []UIElement{}, nil
	}

	qNorm := normalizeUIAQuery(filterQuery)
	capHint := int(length)
	if capHint > maxElements {
		capHint = maxElements
	}
	results := make([]UIElement, 0, capHint)

	for i := int32(0); i < length && len(results) < maxElements; i++ {
		var el *comObject
		hr, _, _ = syscall.SyscallN(arr.vtbl[vtblArrGetElement], uintptr(unsafe.Pointer(arr)), uintptr(i), uintptr(unsafe.Pointer(&el)))
		if hrFailed(hr) || el == nil {
			continue
		}

		var rect winRect
		hrRect, _, _ := syscall.SyscallN(el.vtbl[vtblElemGetCachedBoundingRect], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&rect)))
		w := int(rect.Right - rect.Left)
		h := int(rect.Bottom - rect.Top)
		if hrFailed(hrRect) || w <= 1 || h <= 1 {
			comRelease(el)
			continue
		}

		var nameBSTR, aidBSTR *uint16
		_, _, _ = syscall.SyscallN(el.vtbl[vtblElemGetCachedName], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&nameBSTR)))
		_, _, _ = syscall.SyscallN(el.vtbl[vtblElemGetCachedAutomationID], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&aidBSTR)))
		name := cleanUIAText(readAndFreeBSTR(nameBSTR))
		aid := cleanUIAText(readAndFreeBSTR(aidBSTR))

		if qNorm != "" {
			if !strings.Contains(normalizeUIAQuery(name), qNorm) && !strings.Contains(normalizeUIAQuery(aid), qNorm) {
				comRelease(el)
				continue
			}
		} else if !interactiveOnly && name == "" && aid == "" {
			comRelease(el)
			continue
		}

		var ctID int32
		var enabled int32
		_, _, _ = syscall.SyscallN(el.vtbl[vtblElemGetCachedControlType], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&ctID)))
		_, _, _ = syscall.SyscallN(el.vtbl[vtblElemGetCachedIsEnabled], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&enabled)))
		comRelease(el)

		x := int(rect.Left)
		y := int(rect.Top)
		results = append(results, UIElement{
			Name:         name,
			ControlType:  uiaControlTypeName(ctID),
			AutomationID: aid,
			X:            x,
			Y:            y,
			Width:        w,
			Height:       h,
			CenterX:      x + w/2,
			CenterY:      y + h/2,
			Enabled:      enabled != 0,
		})
	}
	return results, nil
}

func (w *comUIAWorker) runLoop(reqCh <-chan comUIAReq, stopCh <-chan struct{}, doneCh chan<- struct{}, readyCh chan<- error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(doneCh)

	hr, _, _ := procCoInitializeEx.Call(0, coinitMultithreaded)
	if hrFailed(hr) {
		readyCh <- fmt.Errorf("CoInitializeEx(MTA) failed: 0x%X", uint32(hr))
		return
	}
	defer procCoUninitialize.Call()

	sess, err := initCOMUIASession()
	if err != nil {
		readyCh <- err
		return
	}
	defer sess.release()

	readyCh <- nil

	for {
		select {
		case <-stopCh:
			return
		case req := <-reqCh:
			elems, qErr := sess.inspect(req.hwnd, req.maxElements, req.interactiveOnly, req.query)
			req.resCh <- comUIARes{elems: elems, err: qErr}
		}
	}
}
