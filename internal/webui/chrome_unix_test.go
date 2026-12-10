//go:build unix

package webui

import (
	"os"
	"os/exec"
	"syscall"
)

// ownGroup starts cmd in a process group of its own, led by it.
func ownGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

// endChrome kills Chrome and every process in its group.
func endChrome(p *os.Process) { _ = syscall.Kill(-p.Pid, syscall.SIGKILL) }

// endLeftovers kills whatever is left in the group of Chrome, which exited: the
// group outlives its leader while any member does.
func endLeftovers(pid int) { _ = syscall.Kill(-pid, syscall.SIGKILL) }
