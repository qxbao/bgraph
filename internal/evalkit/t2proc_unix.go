//go:build unix

package evalkit

import (
	"os/exec"
	"syscall"
)

// setProcGroup starts cmd in its own process group so killGroup can stop the test runners it spawns (zig build test binaries,
// BEAM ports) along with it.
func setProcGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

func killGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
