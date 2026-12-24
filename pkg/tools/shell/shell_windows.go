//go:build windows

package shell

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}

func resolveSystemShellBinary(name string) string {
	root := strings.TrimSpace(os.Getenv("SystemRoot"))
	if root == "" {
		return name
	}
	var candidate string
	switch strings.ToLower(name) {
	case "powershell.exe":
		candidate = filepath.Join(root, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	case "cmd.exe":
		candidate = filepath.Join(root, "System32", "cmd.exe")
	default:
		return name
	}
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		return candidate
	}
	return name
}
