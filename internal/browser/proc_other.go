//go:build !windows

package browser

import "os/exec"

func configureBrowserCmd(_ *exec.Cmd, _ bool) {}
