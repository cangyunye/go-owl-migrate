//go:build !windows

package cmd

import (
	"errors"
	"os"
	"syscall"
)

// processAliveOS probes the PID with signal 0 without delivering anything.
// EPERM means the process exists but belongs to another user.
func processAliveOS(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = proc.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}
