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
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	psapi    = windows.NewLazySystemDLL("psapi.dll")

	procSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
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
)

const (
	cfUnicodeText            = 13
	gmemMoveable             = 0x0002
	driveFixed               = 3
	dpiAwarenessPerMonitorV2 = ^uintptr(3) // (DPI_AWARENESS_CONTEXT)-4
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
	smoothMouse bool

	displayMu  sync.Mutex
	displays   []DisplayInfo
	displaysAt time.Time
}

// New returns the native Windows Platform implementation (pure Go Win32 syscalls, no CGo).
func New() Platform {
	globalUIA.mu.Lock()
	globalUIA.closed = false
	globalUIA.mu.Unlock()
	return &windowsBackend{smoothMouse: true}
}

func (b *windowsBackend) SetSmoothMouse(enabled bool) {
	b.smoothMouse = enabled
}

func (b *windowsBackend) Close() error {
	globalUIA.mu.Lock()
	defer globalUIA.mu.Unlock()
	globalUIA.closed = true
	globalUIA.resetLocked()
	return nil
}

// Warmup pre-starts the persistent PowerShell UI Automation worker asynchronously
// so the first ui_inspect or ui_click call avoids cold-start latency.
func (b *windowsBackend) Warmup() {
	go func() {
		globalUIA.mu.Lock()
		if !globalUIA.closed {
			_ = globalUIA.ensureStartedLocked()
		}
		globalUIA.mu.Unlock()
	}()
}

// InitDPI enables Per-Monitor DPI Awareness v2 so screenshots and mouse coordinates stay 1:1.
func (b *windowsBackend) InitDPI() error {
	if err := procSetProcessDpiAwarenessContext.Find(); err != nil {
		return nil
	}
	_, _, _ = procSetProcessDpiAwarenessContext.Call(dpiAwarenessPerMonitorV2)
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
func (b *windowsBackend) ClipboardGet(_ context.Context) (string, error) {
	if r, _, _ := procIsClipboardFormatAvailable.Call(cfUnicodeText); r == 0 {
		return "", nil
	}
	if err := openClipboardWithRetry(); err != nil {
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
func (b *windowsBackend) ClipboardSet(_ context.Context, text string) error {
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

	if err := openClipboardWithRetry(); err != nil {
		procGlobalFree.Call(hMem)
		return err
	}
	defer procCloseClipboard.Call()

	procEmptyClipboard.Call()
	r, _, err := procSetClipboardData.Call(cfUnicodeText, hMem)
	if r == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("SetClipboardData failed: %w", err)
	}
	return nil
}

// ListProcesses enumerates running processes using CreateToolhelp32Snapshot + GetProcessMemoryInfo.
func (b *windowsBackend) ListProcesses(_ context.Context, filter string) ([]ProcessInfo, error) {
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

	filterLower := strings.ToLower(strings.TrimSpace(filter))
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

	sort.Slice(out, func(i, j int) bool {
		if out[i].MemMB != out[j].MemMB {
			return out[i].MemMB > out[j].MemMB
		}
		return out[i].PID < out[j].PID
	})
	return out, nil
}

// KillProcess terminates a Windows process by PID.
func (b *windowsBackend) KillProcess(_ context.Context, pid uint32, _ bool) error {
	if pid == 0 {
		return errors.New("refusing to kill PID 0")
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
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_VM_READ, false, pid)
	if err != nil {
		return 0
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

func openClipboardWithRetry() error {
	for i := 0; i < 10; i++ {
		if r, _, _ := procOpenClipboard.Call(0); r != 0 {
			return nil
		}
		time.Sleep(15 * time.Millisecond)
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
