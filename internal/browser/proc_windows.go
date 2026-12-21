//go:build windows

package browser

import (
	"os/exec"
	"syscall"
)

func configureBrowserCmd(cmd *exec.Cmd, hideWindow bool) {
	if hideWindow {
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	}
}
