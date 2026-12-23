//go:build linux

package client

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// autoArchiveTempBase ищет среди смонтированных локальных блочных устройств
// несъёмный носитель с наибольшим свободным местом. Если подходящий каталог
// создать не удалось, используется системный временный каталог.
func autoArchiveTempBase() string {
	f, err := os.Open("/proc/mounts")
	if err != nil {
		return os.TempDir()
	}
	defer f.Close()
	seen := map[string]bool{}
	var cands []tempDisk
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 {
			continue
		}
		dev, mnt, opts := fields[0], fields[1], fields[3]
		if !strings.HasPrefix(dev, "/dev/") || seen[mnt] {
			continue
		}
		if hasMountOpt(opts, "ro") {
			continue
		}
		seen[mnt] = true
		if blockRemovable(dev) {
			continue
		}
		var st syscall.Statfs_t
		if err := syscall.Statfs(mnt, &st); err != nil {
			continue
		}
		free := uint64(st.Bavail) * uint64(st.Bsize)
		cands = append(cands, tempDisk{Root: mnt, Fixed: true, Free: free})
	}
	if base := chooseTempBase(cands, probeWritableDir); base != "" {
		return base
	}
	return os.TempDir()
}

func hasMountOpt(opts, want string) bool {
	for _, o := range strings.Split(opts, ",") {
		if o == want {
			return true
		}
	}
	return false
}

// blockRemovable определяет, является ли блочное устройство съёмным, по sysfs.
// Для раздела проверяется флаг removable родительского диска.
func blockRemovable(dev string) bool {
	name := filepath.Base(dev)
	baseDir := filepath.Join("/sys/class/block", name)
	if b, err := os.ReadFile(filepath.Join(baseDir, "removable")); err == nil {
		return strings.TrimSpace(string(b)) != "0"
	}
	real, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		return false
	}
	if b, err := os.ReadFile(filepath.Join(filepath.Dir(real), "removable")); err == nil {
		return strings.TrimSpace(string(b)) != "0"
	}
	return false
}
