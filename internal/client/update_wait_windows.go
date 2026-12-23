//go:build windows

package client

import (
	"fmt"
	"os/exec"
	"syscall"
	"time"
)

var (
	procOpenProcess         = kernel32.NewProc("OpenProcess")
	procWaitForSingleObject = kernel32.NewProc("WaitForSingleObject")
)

const (
	processSynchronize = 0x00100000
	createNewProcGroup = 0x00000200
	detachedProcess    = 0x00000008
	waitObject0        = 0x00000000
	waitAbandoned      = 0x00000080
	errorInvalidParam  = 87 // ERROR_INVALID_PARAMETER — процесса с таким PID нет
)

// configureUpdateHelperCmd запускает помощника обновления в отдельной группе
// процессов без консоли, чтобы он не зависел от родителя и не завершился
// вместе с его консолью.
func configureUpdateHelperCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewProcGroup | detachedProcess}
}

// waitForProcessExit ожидает завершения процесса pid (не дольше timeout).
func waitForProcessExit(pid int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		h, _, callErr := procOpenProcess.Call(processSynchronize, 0, uintptr(pid))
		if h == 0 {
			if errno, ok := callErr.(syscall.Errno); ok && errno == errorInvalidParam {
				// Процесса с таким PID уже нет.
				return nil
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("не удалось открыть процесс %d для ожидания: %v", pid, callErr)
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		remaining := time.Until(deadline)
		if remaining < 0 {
			remaining = 0
		}
		ms := uint32(remaining / time.Millisecond)
		if ms > 250 {
			ms = 250
		}
		r, _, _ := procWaitForSingleObject.Call(h, uintptr(ms))
		_ = syscall.CloseHandle(syscall.Handle(h))
		if r == waitObject0 || r == waitAbandoned {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("истёк срок ожидания завершения процесса %d", pid)
		}
	}
}
