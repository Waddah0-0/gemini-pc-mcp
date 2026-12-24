//go:build windows

package platform

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/user"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	psapi    = windows.NewLazySystemDLL("psapi.dll")
	ole32    = windows.NewLazySystemDLL("ole32.dll")
	oleaut32 = windows.NewLazySystemDLL("oleaut32.dll")

	procSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	procSetProcessDPIAware            = user32.NewProc("SetProcessDPIAware")
	procOpenClipboard                 = user32.NewProc("OpenClipboard")
	procCloseClipboard                = user32.NewProc("CloseClipboard")
	procEmptyClipboard                = user32.NewProc("EmptyClipboard")
	procGetClipboardData              = user32.NewProc("GetClipboardData")
	procSetClipboardData              = user32.NewProc("SetClipboardData")
	procIsClipboardFormatAvailable    = user32.NewProc("IsClipboardFormatAvailable")

	procGlobalAlloc             = kernel32.NewProc("GlobalAlloc")
	procGlobalLock              = kernel32.NewProc("GlobalLock")
	procGlobalUnlock            = kernel32.NewProc("GlobalUnlock")
	procGlobalFree              = kernel32.NewProc("GlobalFree")
	procGlobalSize              = kernel32.NewProc("GlobalSize")
	procRtlMoveMemory           = kernel32.NewProc("RtlMoveMemory")
	procGlobalMemoryStatusEx    = kernel32.NewProc("GlobalMemoryStatusEx")
	procGetTickCount64          = kernel32.NewProc("GetTickCount64")
	procGetLogicalDriveStringsW = kernel32.NewProc("GetLogicalDriveStringsW")
	procGetDriveTypeW           = kernel32.NewProc("GetDriveTypeW")

	procGetProcessMemoryInfo = psapi.NewProc("GetProcessMemoryInfo")

	procCoInitializeEx   = ole32.NewProc("CoInitializeEx")
	procCoUninitialize   = ole32.NewProc("CoUninitialize")
	procCoCreateInstance = ole32.NewProc("CoCreateInstance")

	procSysFreeString = oleaut32.NewProc("SysFreeString")
	procSysStringLen  = oleaut32.NewProc("SysStringLen")
)

const (
	cfUnicodeText             = 13
	gmemMoveable              = 0x0002
	driveFixed                = 3
	dpiAwarenessPerMonitorV2  = ^uintptr(3) // (DPI_AWARENESS_CONTEXT)-4
	processPerMonitorDPIAware = 2
	coinitMultithreaded       = 0x0
	coinitApartmentThreaded   = 0x2
	coinitDisableOLE1DDE      = 0x4
)

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

type processMemoryCounters struct {
	CB                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

type windowsBackend struct {
	smoothMouse atomic.Bool

	displayMu  sync.Mutex
	displays   []DisplayInfo
	displaysAt time.Time

	capture captureCache
	comUIA  comUIAWorker
	uia     uiaWorker
}

// New returns the native Windows Platform implementation (pure Go Win32 syscalls, no CGo).
func New() Platform {
	b := &windowsBackend{}
	b.smoothMouse.Store(true)
	return b
}

func (b *windowsBackend) SetSmoothMouse(enabled bool) {
	b.smoothMouse.Store(enabled)
}

func (b *windowsBackend) Close() error {
	b.capture.close()
	b.comUIA.close()
	b.uia.close()
	return nil
}

// Warmup pre-starts the native COM UI Automation worker asynchronously
// so the first ui_inspect or ui_click call avoids cold-start latency.
func (b *windowsBackend) Warmup() {
	go func() {
		if err := b.comUIA.warmup(); err != nil {
			b.uia.warmup()
		}
	}()
}

// InitDPI enables Per-Monitor DPI Awareness v2 (with older-Windows fallbacks)
// so screenshots and mouse coordinates stay 1:1.
func (b *windowsBackend) InitDPI() error {
	if procSetProcessDpiAwarenessContext.Find() == nil {
		if r, _, _ := procSetProcessDpiAwarenessContext.Call(dpiAwarenessPerMonitorV2); r != 0 {
			return nil
		}
	}
	if procSetProcessDpiAwareness.Find() == nil {
		if hr, _, _ := procSetProcessDpiAwareness.Call(processPerMonitorDPIAware); hr == 0 {
			return nil
		}
	}
	if procSetProcessDPIAware.Find() == nil {
		_, _, _ = procSetProcessDPIAware.Call()
	}
	return nil
}

// SystemInfo collects native Windows hardware, OS, memory, disk, and network info.
func (b *windowsBackend) SystemInfo(_ context.Context) (*SystemInfo, error) {
	hostname, _ := os.Hostname()
	username := ""
	if u, err := user.Current(); err == nil {
		username = u.Username
	}
	wd, _ := os.Getwd()

	info := &SystemInfo{
		Hostname:   hostname,
		Username:   username,
		OS:         runtime.GOOS,
		Arch:       runtime.GOARCH,
		NumCPU:     runtime.NumCPU(),
		LocalIPs:   localIPs(),
		WorkingDir: wd,
		Timestamp:  time.Now().UTC(),
	}

	var ms memoryStatusEx
	ms.Length = uint32(unsafe.Sizeof(ms))
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&ms))); r != 0 {
		info.TotalMemoryMB = ms.TotalPhys / (1024 * 1024)
		info.AvailMemoryMB = ms.AvailPhys / (1024 * 1024)
	}

	if r, _, _ := procGetTickCount64.Call(); r != 0 {
		info.UptimeSeconds = uint64(r) / 1000
	}

	info.Disks = listFixedDisks()
	return info, nil
}

// ClipboardGet reads UTF-16 text from the Windows clipboard.
func (b *windowsBackend) ClipboardGet(ctx context.Context) (string, error) {
	if r, _, _ := procIsClipboardFormatAvailable.Call(cfUnicodeText); r == 0 {
		return "", nil
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := openClipboardWithRetry(ctx); err != nil {
		return "", err
	}
	defer procCloseClipboard.Call()

	h, _, err := procGetClipboardData.Call(cfUnicodeText)
	if h == 0 {
		return "", fmt.Errorf("GetClipboardData failed: %w", err)
	}
	ptr, _, err := procGlobalLock.Call(h)
	if ptr == 0 {
		return "", fmt.Errorf("GlobalLock failed: %w", err)
	}
	defer procGlobalUnlock.Call(h)

	sizeBytes, _, _ := procGlobalSize.Call(h)
	if sizeBytes < 2 {
		return "", nil
	}
	if sizeBytes > 16*1024*1024 {
		sizeBytes = 16 * 1024 * 1024
	}
	buf := make([]uint16, sizeBytes/2)
	_, _, _ = procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&buf[0])), ptr, uintptr(len(buf)*2))
	return windows.UTF16ToString(buf), nil
}

// ClipboardSet writes UTF-16 text to the Windows clipboard.
func (b *windowsBackend) ClipboardSet(ctx context.Context, text string) error {
	encoded := utf16.Encode([]rune(text))
	encoded = append(encoded, 0)
	byteLen := uintptr(len(encoded) * 2)

	hMem, _, err := procGlobalAlloc.Call(gmemMoveable, byteLen)
	if hMem == 0 {
		return fmt.Errorf("GlobalAlloc failed: %w", err)
	}
	ptr, _, err := procGlobalLock.Call(hMem)
	if ptr == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("GlobalLock failed: %w", err)
	}
	_, _, _ = procRtlMoveMemory.Call(ptr, uintptr(unsafe.Pointer(&encoded[0])), byteLen)
	procGlobalUnlock.Call(hMem)

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := openClipboardWithRetry(ctx); err != nil {
		procGlobalFree.Call(hMem)
		return err
	}
	defer procCloseClipboard.Call()

	if r, _, err := procEmptyClipboard.Call(); r == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("EmptyClipboard failed: %w", err)
	}
	r, _, err := procSetClipboardData.Call(cfUnicodeText, hMem)
	if r == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("SetClipboardData failed: %w", err)
	}
	return nil
}

// ListProcesses enumerates running processes using NtQuerySystemInformation in a single syscall
// (with CreateToolhelp32Snapshot fallback).
func (b *windowsBackend) ListProcesses(_ context.Context, filter string) ([]ProcessInfo, error) {
	filterLower := strings.ToLower(strings.TrimSpace(filter))
	out, err := listProcessesNT(filterLower)
	if err != nil {
		out, err = listProcessesToolhelp(filterLower)
		if err != nil {
			return nil, err
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].MemMB != out[j].MemMB {
			return out[i].MemMB > out[j].MemMB
		}
		return out[i].PID < out[j].PID
	})
	return out, nil
}

var ntProcBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 512*1024)
		return &b
	},
}

func listProcessesNT(filterLower string) ([]ProcessInfo, error) {
	const maxBufSize = 32 * 1024 * 1024

	bufPtr := ntProcBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer func() {
		if cap(buf) <= 4*1024*1024 {
			*bufPtr = buf
			ntProcBufPool.Put(bufPtr)
		}
	}()

	for {
		var retLen uint32
		err := windows.NtQuerySystemInformation(
			windows.SystemProcessInformation,
			unsafe.Pointer(&buf[0]),
			uint32(len(buf)),
			&retLen,
		)
		if err == nil {
			break
		}
		if err != windows.STATUS_INFO_LENGTH_MISMATCH {
			return nil, err
		}
		nextSize := uint32(len(buf)) * 2
		if retLen+64*1024 > nextSize {
			nextSize = retLen + 64*1024
		}
		if nextSize > maxBufSize {
			return nil, errors.New("NtQuerySystemInformation buffer exceeded limit")
		}
		buf = make([]byte, nextSize)
	}

	minStruct := unsafe.Sizeof(windows.SYSTEM_PROCESS_INFORMATION{})
	var out []ProcessInfo
	offset := uintptr(0)
	for offset+minStruct <= uintptr(len(buf)) {
		spi := (*windows.SYSTEM_PROCESS_INFORMATION)(unsafe.Pointer(&buf[offset]))
		pid := uint32(spi.UniqueProcessID)
		name := spi.ImageName.String()
		if name == "" && pid == 0 {
			name = "[System Process]"
		}
		if filterLower == "" || strings.Contains(strings.ToLower(name), filterLower) {
			out = append(out, ProcessInfo{
				PID:     pid,
				PPID:    uint32(spi.InheritedFromUniqueProcessID),
				Name:    name,
				MemMB:   uint64(spi.WorkingSetSize) / (1024 * 1024),
				Threads: spi.NumberOfThreads,
			})
		}
		if spi.NextEntryOffset == 0 {
			break
		}
		next := offset + uintptr(spi.NextEntryOffset)
		if next <= offset || next >= uintptr(len(buf)) {
			break
		}
		offset = next
	}
	return out, nil
}

func listProcessesToolhelp(filterLower string) ([]ProcessInfo, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("CreateToolhelp32Snapshot: %w", err)
	}
	defer windows.CloseHandle(snap)

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snap, &entry); err != nil {
		return nil, fmt.Errorf("Process32First: %w", err)
	}

	var out []ProcessInfo
	for {
		name := windows.UTF16ToString(entry.ExeFile[:])
		if filterLower == "" || strings.Contains(strings.ToLower(name), filterLower) {
			out = append(out, ProcessInfo{
				PID:     entry.ProcessID,
				PPID:    entry.ParentProcessID,
				Name:    name,
				MemMB:   queryProcessMemMB(entry.ProcessID),
				Threads: entry.Threads,
			})
		}
		if err := windows.Process32Next(snap, &entry); err != nil {
			break
		}
	}
	return out, nil
}

// KillProcess terminates a Windows process by PID.
func (b *windowsBackend) KillProcess(_ context.Context, pid uint32, _ bool) error {
	if pid == 0 || pid == 4 {
		return fmt.Errorf("refusing to kill protected system PID %d", pid)
	}
	if pid == uint32(os.Getpid()) {
		return errors.New("refusing to kill current process")
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return fmt.Errorf("OpenProcess(%d): %w", pid, err)
	}
	defer windows.CloseHandle(h)
	if err := windows.TerminateProcess(h, 1); err != nil {
		return fmt.Errorf("TerminateProcess(%d): %w", pid, err)
	}
	return nil
}

func queryProcessMemMB(pid uint32) uint64 {
	if pid == 0 {
		return 0
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		h, err = windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_VM_READ, false, pid)
		if err != nil {
			return 0
		}
	}
	defer windows.CloseHandle(h)
	var pmc processMemoryCounters
	pmc.CB = uint32(unsafe.Sizeof(pmc))
	r, _, _ := procGetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&pmc)), uintptr(pmc.CB))
	if r == 0 {
		return 0
	}
	return uint64(pmc.WorkingSetSize) / (1024 * 1024)
}

func openClipboardWithRetry(ctx context.Context) error {
	for i := 0; i < 10; i++ {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if r, _, _ := procOpenClipboard.Call(0); r != 0 {
			return nil
		}
		if ctx != nil {
			if err := sleepCtx(ctx, 15*time.Millisecond); err != nil {
				return err
			}
		} else {
			time.Sleep(15 * time.Millisecond)
		}
	}
	return errors.New("clipboard is busy (could not acquire OpenClipboard)")
}

func listFixedDisks() []DiskInfo {
	buf := make([]uint16, 256)
	n, _, _ := procGetLogicalDriveStringsW.Call(uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])))
	if n == 0 || int(n) > len(buf) {
		return nil
	}
	var disks []DiskInfo
	start := 0
	for i := 0; i < int(n); i++ {
		if buf[i] == 0 {
			if i > start {
				drive := windows.UTF16ToString(buf[start:i])
				ptr, err := windows.UTF16PtrFromString(drive)
				if err == nil {
					dt, _, _ := procGetDriveTypeW.Call(uintptr(unsafe.Pointer(ptr)))
					if dt == driveFixed {
						var freeAvail, totalBytes, totalFree uint64
						if err := windows.GetDiskFreeSpaceEx(ptr, &freeAvail, &totalBytes, &totalFree); err == nil {
							disks = append(disks, DiskInfo{
								Path:    drive,
								TotalGB: round1(float64(totalBytes) / (1024 * 1024 * 1024)),
								FreeGB:  round1(float64(freeAvail) / (1024 * 1024 * 1024)),
							})
						}
					}
				}
			}
			start = i + 1
		}
	}
	return disks
}

func localIPs() []string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var ips []string
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() && ipnet.IP.To4() != nil {
			ips = append(ips, ipnet.IP.String())
		}
	}
	return ips
}
