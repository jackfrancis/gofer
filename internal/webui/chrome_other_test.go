//go:build !unix

package webui

import (
	"os"
	"os/exec"
)

// Without process groups the supervisor can end only Chrome itself.
func ownGroup(*exec.Cmd) {}

func killGroup(pid int) {
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}
