//go:build windows

package tunnel

import (
	"os/exec"
	"syscall"
	"time"
)

func configureTunnelCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.WaitDelay = 3 * time.Second
}
