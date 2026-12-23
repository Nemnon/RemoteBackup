//go:build !windows

package client

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// acquireInstanceLock захватывает эксклюзивную неблокирующую блокировку flock
// на общесистемном файле в /tmp. Блокировка привязана к открытому файлу и
// автоматически снимается ОС при завершении процесса, поэтому устаревшие
// блокировки после аварийного завершения не мешают запуску. Файл блокировки
// намеренно не удаляется: удаление создаёт гонку между открытием и flock.
func acquireInstanceLock(name string) (func(), error) {
	path := filepath.Join("/tmp", name+".lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0666)
	if err != nil {
		// Файл мог быть создан другим пользователем с правами только на чтение;
		// flock работает и на дескрипторе, открытом только для чтения.
		if errors.Is(err, os.ErrPermission) {
			f, err = os.Open(path)
		}
		if err != nil {
			return nil, fmt.Errorf("открытие файла блокировки %s: %w", path, err)
		}
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrInstanceAlreadyRunning
		}
		return nil, fmt.Errorf("flock %s: %w", path, err)
	}
	// Записываем PID для диагностики (необязательно; на дескрипторе только
	// для чтения запись недоступна).
	if err := f.Truncate(0); err == nil {
		_, _ = f.Seek(0, 0)
		_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
