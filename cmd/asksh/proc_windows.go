//go:build windows

package main

import (
	"context"
	"os"
	"os/exec"
	"os/signal"
)

func detachDaemonCmd(_ *exec.Cmd) {}

func signalDaemonStop(pid int) error {
	if pid <= 0 {
		return nil
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return proc.Kill()
}

func daemonSignalNotifyCtx(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt)
}
