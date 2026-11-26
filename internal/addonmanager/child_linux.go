//go:build linux

package addonmanager

import (
	"os/exec"
	"syscall"
)

// The creating thread is kept alive until Wait returns in manager.go. Linux
// delivers Pdeathsig when that thread dies, including an ungraceful Core exit.
func configureChildLifecycle(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
