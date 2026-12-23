//go:build !windows

package client

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// configureUpdateHelperCmd отвязывает помощника обновления от терминала и
// группы процессов родителя, чтобы он пережил его завершение.
func configureUpdateHelperCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// processIsZombie сообщает, что процесс уже завершился, но ещё не обработан
// родителем (на Linux это видно по состоянию Z в /proc/<pid>/stat). Для такого
// процесса файлы уже закрыты, а блокировка экземпляра снята.
func processIsZombie(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	i := bytes.LastIndexByte(b, ')')
	if i < 0 || i+2 >= len(b) {
		return false
	}
	return b[i+2] == 'Z'
}

// waitForProcessExit ожидает завершения процесса pid (не дольше timeout).
func waitForProcessExit(pid int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if err == nil && processIsZombie(pid) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("истёк срок ожидания завершения процесса %d", pid)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
