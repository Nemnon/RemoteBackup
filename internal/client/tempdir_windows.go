//go:build windows

package client

import (
	"os"
	"syscall"
	"unsafe"
)

var (
	modKernel32             = syscall.NewLazyDLL("kernel32.dll")
	procGetDriveTypeW       = modKernel32.NewProc("GetDriveTypeW")
	procGetDiskFreeSpaceExW = modKernel32.NewProc("GetDiskFreeSpaceExW")
)

const driveFixed = 3 // DRIVE_FIXED из winbase.h

func driveType(root string) uint32 {
	p, err := syscall.UTF16PtrFromString(root)
	if err != nil {
		return 0
	}
	r, _, _ := procGetDriveTypeW.Call(uintptr(unsafe.Pointer(p)))
	return uint32(r)
}

func diskFreeBytes(root string) uint64 {
	p, err := syscall.UTF16PtrFromString(root)
	if err != nil {
		return 0
	}
	var avail, total, totalFree uint64
	r, _, _ := procGetDiskFreeSpaceExW.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&avail)),
		uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&totalFree)),
	)
	if r == 0 {
		return 0
	}
	return avail
}

// autoArchiveTempBase перебирает существующие диски Windows, оставляет только
// несъёмные (DRIVE_FIXED: винчестеры и SSD, без USB-флешек, CD/DVD и сетевых
// дисков) и выбирает диск с наибольшим свободным местом, доступным процессу.
func autoArchiveTempBase() string {
	var cands []tempDisk
	for ch := 'A'; ch <= 'Z'; ch++ {
		root := string(ch) + ":\\"
		fi, err := os.Stat(root)
		if err != nil || !fi.IsDir() {
			continue
		}
		tp := driveType(root)
		fixed := tp == driveFixed
		var free uint64
		if fixed {
			free = diskFreeBytes(root)
		}
		cands = append(cands, tempDisk{Root: root, Fixed: fixed, Free: free})
	}
	return chooseTempBase(cands, probeWritableDir)
}
