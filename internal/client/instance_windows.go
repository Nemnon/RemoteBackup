//go:build windows

package client

import (
	"fmt"
	"syscall"
	"unsafe"
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procCreateMutexW = kernel32.NewProc("CreateMutexW")
)

const (
	errAlreadyExists syscall.Errno = 183 // ERROR_ALREADY_EXISTS
	errAccessDenied  syscall.Errno = 5   // ERROR_ACCESS_DENIED
)

// acquireInstanceLock создаёт именованный мьютекс в глобальном пространстве
// имён Windows. Пока первый процесс держит дескриптор, любой другой процесс
// (в любом сеансе, включая службу и интерактивного пользователя) получает
// ERROR_ALREADY_EXISTS и не запускается. При завершении процесса, в том числе
// аварийном, дескриптор закрывается ОС и блокировка исчезает.
func acquireInstanceLock(name string) (func(), error) {
	namePtr, err := syscall.UTF16PtrFromString(`Global\` + name)
	if err != nil {
		return nil, err
	}
	r1, _, e := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(namePtr)))
	handle := syscall.Handle(r1)
	if handle == 0 {
		if e == errAlreadyExists || e == errAccessDenied {
			return nil, ErrInstanceAlreadyRunning
		}
		return nil, fmt.Errorf("CreateMutexW: %w", e)
	}
	if e == errAlreadyExists {
		_ = syscall.CloseHandle(handle)
		return nil, ErrInstanceAlreadyRunning
	}
	return func() {
		// Мьютекс не захватывался (bInitialOwner=0), поэтому достаточно
		// закрыть дескриптор: объект уничтожается, когда дескрипторов не остаётся.
		_ = syscall.CloseHandle(handle)
	}, nil
}
