//go:build !windows

package tunnel

import (
	"os/exec"
	"time"
)

func configureTunnelCmd(cmd *exec.Cmd) {
	cmd.WaitDelay = 3 * time.Second
}
