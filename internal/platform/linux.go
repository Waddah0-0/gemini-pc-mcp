//go:build linux

package platform

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

type linuxBackend struct {
	smoothMouse bool
}

// New returns the Linux platform implementation.
func New() Platform {
	return &linuxBackend{smoothMouse: true}
}

func (b *linuxBackend) InitDPI() error {
	conn, _, err := openX11()
	if err != nil {
		return err
	}
	conn.Close()
	return nil
}

func (b *linuxBackend) SystemInfo(_ context.Context) (*SystemInfo, error) {
	hostname, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("get hostname: %w", err)
	}
	currentUser, err := user.Current()
	if err != nil {
		return nil, fmt.Errorf("get current user: %w", err)
	}
	workingDir, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("get working directory: %w", err)
	}

	info := &SystemInfo{
		Hostname:   hostname,
		Username:   currentUser.Username,
		OS:         runtime.GOOS,
		Arch:       runtime.GOARCH,
		NumCPU:     runtime.NumCPU(),
		LocalIPs:   localIPs(),
		WorkingDir: workingDir,
		Timestamp:  time.Now().UTC(),
	}
	info.TotalMemoryMB, info.AvailMemoryMB = linuxMemoryInfo()
	info.UptimeSeconds = linuxUptime()
	info.Disks = linuxDisks()
	return info, nil
}

func (b *linuxBackend) ClipboardGet(ctx context.Context) (string, error) {
	if err := requireX11(); err != nil {
		return "", err
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "xclip", "-selection", "clipboard", "-out")
	output, err := cmd.Output()
	if err != nil {
		return "", desktopCommandError("read clipboard (install xclip)", err)
	}
	return string(output), nil
}

func (b *linuxBackend) ClipboardSet(ctx context.Context, text string) error {
	if err := requireX11(); err != nil {
		return err
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "xclip", "-selection", "clipboard", "-in")
	cmd.Stdin = bytes.NewBufferString(text)
	if err := cmd.Run(); err != nil {
		return desktopCommandError("write clipboard (install xclip)", err)
	}
	return nil
}

func (b *linuxBackend) ListProcesses(_ context.Context, filter string) ([]ProcessInfo, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("read /proc: %w", err)
	}
	filter = strings.ToLower(strings.TrimSpace(filter))
	pageSize := uint64(os.Getpagesize())
	processes := make([]ProcessInfo, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid64, err := strconv.ParseUint(entry.Name(), 10, 32)
		if err != nil || pid64 == 0 {
			continue
		}
		pid := uint32(pid64)
		stat, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue
		}
		name, ppid, threads, ok := parseLinuxProcStat(string(stat))
		if !ok || (filter != "" && !strings.Contains(strings.ToLower(name), filter)) {
			continue
		}
		process := ProcessInfo{PID: pid, PPID: ppid, Name: name, Threads: threads}
		if statm, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "statm")); err == nil {
			fields := strings.Fields(string(statm))
			if len(fields) > 1 {
				if residentPages, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
					process.MemMB = residentPages * pageSize / (1024 * 1024)
				}
			}
		}
		processes = append(processes, process)
	}
	sort.Slice(processes, func(i, j int) bool {
		if processes[i].MemMB != processes[j].MemMB {
			return processes[i].MemMB > processes[j].MemMB
		}
		return processes[i].PID < processes[j].PID
	})
	return processes, nil
}

func (b *linuxBackend) KillProcess(_ context.Context, pid uint32, force bool) error {
	if pid <= 1 {
		return fmt.Errorf("refusing to signal PID %d", pid)
	}
	process, err := os.FindProcess(int(pid))
	if err != nil {
		return err
	}
	signal := syscall.SIGTERM
	if force {
		signal = syscall.SIGKILL
	}
	if err := process.Signal(signal); err != nil {
		return fmt.Errorf("send %s to PID %d: %w", signal, pid, err)
	}
	return nil
}

func (b *linuxBackend) SetSmoothMouse(enabled bool) {
	b.smoothMouse = enabled
}

func (b *linuxBackend) LaunchApp(ctx context.Context, target, args, workingDir string) error {
	target = strings.TrimSpace(target)
	if target == "" {
		return errors.New("target is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var cmd *exec.Cmd
	stat, statErr := os.Stat(target)
	openWithDesktop := strings.Contains(target, "://") ||
		(statErr == nil && (stat.IsDir() || !stat.Mode().IsRegular() || stat.Mode().Perm()&0o111 == 0))
	if openWithDesktop {
		cmd = exec.Command("xdg-open", "--", target)
	} else {
		parsedArgs, err := splitCommandArgs(args)
		if err != nil {
			return fmt.Errorf("parse application arguments: %w", err)
		}
		if statErr == nil && !filepath.IsAbs(target) && !strings.ContainsRune(target, filepath.Separator) {
			target = "." + string(filepath.Separator) + target
		}
		cmd = exec.Command(target, parsedArgs...)
	}
	if workingDir != "" {
		cmd.Dir = workingDir
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("launch %q: %w", target, err)
	}
	go func() {
		if err := cmd.Wait(); err != nil {
			log.Printf("launched application %q exited with an error: %v", target, err)
		}
	}()
	return nil
}

func (b *linuxBackend) Notify(ctx context.Context, title, message string) error {
	if title == "" {
		title = "PC Control (gemini-pc-mcp)"
	}
	return runDesktopCommand(ctx, "notify-send", "--", title, message)
}

func (b *linuxBackend) MediaControl(ctx context.Context, action string, steps int) error {
	action = strings.ToLower(strings.TrimSpace(action))
	switch action {
	case "play_pause":
		return runDesktopCommand(ctx, "playerctl", "play-pause")
	case "play":
		return runDesktopCommand(ctx, "playerctl", "play")
	case "pause":
		return runDesktopCommand(ctx, "playerctl", "pause")
	case "next":
		return runDesktopCommand(ctx, "playerctl", "next")
	case "prev", "previous":
		return runDesktopCommand(ctx, "playerctl", "previous")
	case "stop":
		return runDesktopCommand(ctx, "playerctl", "stop")
	case "mute":
		return runDesktopCommand(ctx, "wpctl", "set-mute", "@DEFAULT_AUDIO_SINK@", "toggle")
	case "volume_up", "volume_down":
		if steps <= 0 {
			steps = 1
		}
		if steps > 50 {
			steps = 50
		}
		delta := fmt.Sprintf("%d%%+", steps*5)
		if action == "volume_down" {
			delta = fmt.Sprintf("%d%%-", steps*5)
		}
		return runDesktopCommand(ctx, "wpctl", "set-volume", "@DEFAULT_AUDIO_SINK@", delta)
	default:
		return fmt.Errorf("unsupported media_control action %q", action)
	}
}

func (b *linuxBackend) RecyclePath(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if absPath == string(filepath.Separator) {
		return errors.New("refusing to move the filesystem root to trash")
	}
	if _, err := os.Lstat(absPath); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home directory: %w", err)
	}
	dataDir := strings.TrimSpace(os.Getenv("XDG_DATA_HOME"))
	if dataDir == "" || !filepath.IsAbs(dataDir) {
		dataDir = filepath.Join(home, ".local", "share")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return fmt.Errorf("create XDG data directory: %w", err)
	}
	trashDir, relativeRoot, err := linuxTrashDirectory(absPath, dataDir)
	if err != nil {
		return err
	}
	if pathContains(trashDir, absPath) {
		return errors.New("path is already inside the user trash")
	}
	if pathContains(absPath, trashDir) {
		return errors.New("cannot move a directory containing the user trash into itself")
	}
	filesDir := filepath.Join(trashDir, "files")
	infoDir := filepath.Join(trashDir, "info")
	for _, dir := range []string{filesDir, infoDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create trash directory: %w", err)
		}
	}
	trashInfoPath, err := linuxTrashInfoPath(absPath, relativeRoot)
	if err != nil {
		return err
	}

	random := make([]byte, 6)
	if _, err := rand.Read(random); err != nil {
		return fmt.Errorf("generate trash entry name: %w", err)
	}
	name := filepath.Base(absPath) + "." + hex.EncodeToString(random)
	infoPath := filepath.Join(infoDir, name+".trashinfo")
	infoFile, err := os.OpenFile(infoPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create trash metadata: %w", err)
	}
	_, writeErr := fmt.Fprintf(infoFile, "[Trash Info]\nPath=%s\nDeletionDate=%s\n", trashInfoPath, time.Now().Format("2006-01-02T15:04:05"))
	closeErr := infoFile.Close()
	if writeErr != nil {
		_ = os.Remove(infoPath)
		return fmt.Errorf("write trash metadata: %w", writeErr)
	}
	if closeErr != nil {
		_ = os.Remove(infoPath)
		return fmt.Errorf("close trash metadata: %w", closeErr)
	}
	if err := ctx.Err(); err != nil {
		_ = os.Remove(infoPath)
		return err
	}
	if err := os.Rename(absPath, filepath.Join(filesDir, name)); err != nil {
		_ = os.Remove(infoPath)
		return fmt.Errorf("move path to user trash: %w", err)
	}
	return nil
}

func linuxTrashInfoPath(sourcePath, relativeRoot string) (string, error) {
	trashPath := sourcePath
	if relativeRoot != "" {
		var err error
		trashPath, err = filepath.Rel(relativeRoot, sourcePath)
		if err != nil {
			return "", fmt.Errorf("make trash path relative to volume root: %w", err)
		}
		if trashPath == "." || trashPath == ".." || strings.HasPrefix(trashPath, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("trash path %q is outside volume root %q", sourcePath, relativeRoot)
		}
	}
	return (&url.URL{Path: trashPath}).EscapedPath(), nil
}

func linuxTrashDirectory(sourcePath, dataDir string) (string, string, error) {
	sourceParent, err := filepath.EvalSymlinks(filepath.Dir(sourcePath))
	if err != nil {
		return "", "", fmt.Errorf("resolve source parent: %w", err)
	}
	sourceInfo, err := os.Stat(sourceParent)
	if err != nil {
		return "", "", fmt.Errorf("inspect source filesystem: %w", err)
	}
	dataInfo, err := os.Stat(dataDir)
	if err != nil {
		return "", "", fmt.Errorf("inspect XDG data filesystem: %w", err)
	}
	sourceStat, sourceOK := sourceInfo.Sys().(*syscall.Stat_t)
	dataStat, dataOK := dataInfo.Sys().(*syscall.Stat_t)
	if !sourceOK || !dataOK {
		return "", "", errors.New("could not identify filesystem for trash operation")
	}
	if sourceStat.Dev == dataStat.Dev {
		return filepath.Join(dataDir, "Trash"), "", nil
	}

	mountRoot, err := linuxMountRoot(sourceParent, uint64(sourceStat.Dev))
	if err != nil {
		return "", "", err
	}
	if sourcePath == mountRoot {
		return "", "", errors.New("cannot move a mounted filesystem root to trash")
	}
	trashDir := filepath.Join(mountRoot, fmt.Sprintf(".Trash-%d", os.Getuid()))
	if err := os.Mkdir(trashDir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", "", fmt.Errorf("create volume trash at %s: %w", trashDir, err)
	}
	info, err := os.Lstat(trashDir)
	if err != nil {
		return "", "", fmt.Errorf("inspect volume trash: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || int(stat.Uid) != os.Getuid() {
		return "", "", fmt.Errorf("volume trash %s is not a directory owned by the current user", trashDir)
	}
	return trashDir, mountRoot, nil
}

func linuxMountRoot(path string, device uint64) (string, error) {
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return "", fmt.Errorf("read mount table: %w", err)
	}
	best := ""
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		mountPath := unescapeMountField(fields[1])
		if !pathContains(mountPath, path) || len(mountPath) <= len(best) {
			continue
		}
		info, err := os.Stat(mountPath)
		if err != nil {
			continue
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if ok && uint64(stat.Dev) == device {
			best = mountPath
		}
	}
	if best == "" {
		return "", fmt.Errorf("could not find mount point for filesystem containing %s", path)
	}
	return best, nil
}

func (b *linuxBackend) PowerAction(ctx context.Context, action string, brightness int) error {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "lock":
		return runDesktopCommand(ctx, "loginctl", "lock-session")
	case "sleep":
		return runDesktopCommand(ctx, "systemctl", "suspend")
	case "brightness":
		if brightness < 0 || brightness > 100 {
			return errors.New("brightness must be between 0 and 100")
		}
		return runDesktopCommand(ctx, "brightnessctl", "set", fmt.Sprintf("%d%%", brightness))
	default:
		return fmt.Errorf("unsupported power action %q", action)
	}
}

func (b *linuxBackend) Close() error { return nil }

func openX11() (*xgb.Conn, *xproto.ScreenInfo, error) {
	display := strings.TrimSpace(os.Getenv("DISPLAY"))
	if display == "" {
		return nil, nil, errors.New("X11 DISPLAY is not set; desktop control requires an active X11 session")
	}
	conn, err := xgb.NewConnDisplay(display)
	if err != nil {
		return nil, nil, fmt.Errorf("connect to X11 display %q: %w", display, err)
	}
	setup := xproto.Setup(conn)
	if int(conn.DefaultScreen) >= len(setup.Roots) {
		conn.Close()
		return nil, nil, fmt.Errorf("X11 display %q has no default screen", display)
	}
	return conn, setup.DefaultScreen(conn), nil
}

func requireX11() error {
	conn, _, err := openX11()
	if err != nil {
		return err
	}
	conn.Close()
	return nil
}

func runDesktopCommand(ctx context.Context, name string, args ...string) error {
	if _, err := exec.LookPath(name); err != nil {
		return fmt.Errorf("%s is required for this desktop operation: %w", name, err)
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, name, args...)
	if output, err := cmd.CombinedOutput(); err != nil {
		return desktopCommandError(name, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output))))
	}
	return nil
}

func desktopCommandError(operation string, err error) error {
	if errors.Is(err, exec.ErrNotFound) {
		return fmt.Errorf("%s: required command was not found: %w", operation, err)
	}
	return fmt.Errorf("%s: %w", operation, err)
}

func parseLinuxProcStat(stat string) (name string, ppid, threads uint32, ok bool) {
	open := strings.IndexByte(stat, '(')
	close := strings.LastIndexByte(stat, ')')
	if open < 0 || close <= open {
		return "", 0, 0, false
	}
	fields := strings.Fields(stat[close+1:])
	if len(fields) <= 17 {
		return "", 0, 0, false
	}
	parent, err := strconv.ParseUint(fields[1], 10, 32)
	if err != nil {
		return "", 0, 0, false
	}
	threadCount, err := strconv.ParseUint(fields[17], 10, 32)
	if err != nil {
		return "", 0, 0, false
	}
	return stat[open+1 : close], uint32(parent), uint32(threadCount), true
}

func linuxMemoryInfo() (totalMB, availableMB uint64) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		value, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch strings.TrimSuffix(fields[0], ":") {
		case "MemTotal":
			totalMB = value / 1024
		case "MemAvailable":
			availableMB = value / 1024
		}
	}
	return totalMB, availableMB
}

func linuxUptime() uint64 {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0
	}
	seconds, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || seconds < 0 {
		return 0
	}
	return uint64(seconds)
}

func linuxDisks() []DiskInfo {
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return nil
	}
	skip := map[string]bool{
		"autofs": true, "cgroup": true, "cgroup2": true, "configfs": true,
		"debugfs": true, "devpts": true, "devtmpfs": true, "fusectl": true,
		"mqueue": true, "proc": true, "pstore": true, "securityfs": true,
		"sysfs": true, "tmpfs": true,
	}
	seen := make(map[string]bool)
	var disks []DiskInfo
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || skip[fields[2]] {
			continue
		}
		mountPath := unescapeMountField(fields[1])
		if seen[mountPath] {
			continue
		}
		seen[mountPath] = true
		var stat syscall.Statfs_t
		if err := syscall.Statfs(mountPath, &stat); err != nil {
			continue
		}
		total := uint64(stat.Blocks) * uint64(stat.Bsize)
		free := uint64(stat.Bavail) * uint64(stat.Bsize)
		disks = append(disks, DiskInfo{
			Path:    mountPath,
			TotalGB: round1(float64(total) / (1024 * 1024 * 1024)),
			FreeGB:  round1(float64(free) / (1024 * 1024 * 1024)),
		})
	}
	return disks
}

func unescapeMountField(field string) string {
	replacer := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return replacer.Replace(field)
}

func pathContains(parent, target string) bool {
	relative, err := filepath.Rel(parent, target)
	if err != nil {
		return false
	}
	return relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
}

func splitCommandArgs(input string) ([]string, error) {
	var args []string
	var current strings.Builder
	var quote rune
	escaped, started := false, false
	for _, char := range input {
		switch {
		case escaped:
			current.WriteRune(char)
			escaped, started = false, true
		case char == '\\' && quote != '\'':
			escaped, started = true, true
		case quote != 0 && char == quote:
			quote = 0
		case quote == 0 && (char == '\'' || char == '"'):
			quote, started = char, true
		case quote == 0 && (char == ' ' || char == '\t' || char == '\n'):
			if started {
				args = append(args, current.String())
				current.Reset()
				started = false
			}
		default:
			current.WriteRune(char)
			started = true
		}
	}
	if escaped {
		return nil, errors.New("trailing escape character")
	}
	if quote != 0 {
		return nil, errors.New("unmatched quote")
	}
	if started {
		args = append(args, current.String())
	}
	return args, nil
}

func localIPs() []string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var ips []string
	for _, addr := range addrs {
		if ipnet, ok := addr.(*net.IPNet); ok && !ipnet.IP.IsLoopback() && ipnet.IP.To4() != nil {
			ips = append(ips, ipnet.IP.String())
		}
	}
	return ips
}
