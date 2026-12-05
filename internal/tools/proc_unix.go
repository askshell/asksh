//go:build unix

package tools

import (
	"os"
	"os/exec"
	"syscall"
	"time"
)

func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killProcessGroup(proc *os.Process) {
	if proc == nil || proc.Pid <= 0 {
		return
	}
	pgid := -proc.Pid
	_ = syscall.Kill(pgid, syscall.SIGTERM)
	time.AfterFunc(200*time.Millisecond, func() {
		_ = syscall.Kill(pgid, syscall.SIGKILL)
	})
}
