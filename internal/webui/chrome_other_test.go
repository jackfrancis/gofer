//go:build !unix

package webui

import (
	"os"
	"os/exec"
)

// Without process groups the supervisor can end only Chrome itself.
func ownGroup(*exec.Cmd) {}

// endChrome kills Chrome through the handle it was started with, which never
// names another process: once Chrome has been waited for, Kill does nothing.
func endChrome(p *os.Process) { _ = p.Kill() }

// endLeftovers does nothing: with no group, nothing Chrome left can be reached,
// and its PID, reopened, may name another process by now.
func endLeftovers(int) {}
