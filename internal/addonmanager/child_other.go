//go:build !linux

package addonmanager

import "os/exec"

// Distribution and real-process acceptance target Linux. Other platforms
// retain normal explicit shutdown for local compilation and unit tests.
func configureChildLifecycle(cmd *exec.Cmd) {}
