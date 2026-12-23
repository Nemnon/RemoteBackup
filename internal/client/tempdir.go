package client

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// archiveTempDirName — каталог на выбранном диске, в котором клиент создаёт
// временные архивы до подтверждения публикации сервером.
const archiveTempDirName = "RemoteBackupTemp"

// tempDisk описывает кандидата для размещения временного каталога архивов.
type tempDisk struct {
	Root  string // корень диска или точка монтирования
	Fixed bool   // несъёмный (постоянный) носитель
	Free  uint64 // доступно байт
}

// chooseTempBase выбирает несъёмный диск с наибольшим свободным местом, для
// которого probe подтверждает возможность создать рабочий каталог. Съёмные и
// сетевые носители игнорируются. Возвращает пустую строку, если подходящего
// каталога нет.
func chooseTempBase(cands []tempDisk, probe func(string) error) string {
	ordered := append([]tempDisk(nil), cands...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Free != ordered[j].Free {
			return ordered[i].Free > ordered[j].Free
		}
		return ordered[i].Root < ordered[j].Root
	})
	for _, c := range ordered {
		if !c.Fixed || c.Free == 0 || c.Root == "" {
			continue
		}
		base := filepath.Join(c.Root, archiveTempDirName)
		if probe != nil {
			if err := probe(base); err != nil {
				continue
			}
		}
		return base
	}
	return ""
}

// probeWritableDir создаёт каталог и проверяет запись в него.
func probeWritableDir(dir string) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".rb-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	return os.Remove(name)
}

// prepareTempBase проверяет путь, заданный администратором: он должен быть
// абсолютным, существовать или создаваться и быть доступным для записи.
func prepareTempBase(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("путь не задан")
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("путь %q не является абсолютным", path)
	}
	abs := filepath.Clean(path)
	if err := probeWritableDir(abs); err != nil {
		return "", err
	}
	return abs, nil
}

// configuredTempDir возвращает желаемый временный каталог: сначала настройка из
// веб-интерфейса (переданная сервером), затем локальный -tempdir /
// RB_CLIENT_TEMPDIR. Пустая строка означает автопоиск.
func (a *Agent) configuredTempDir() string {
	a.tempDirMu.Lock()
	serverDir := a.serverTempDir
	a.tempDirMu.Unlock()
	if v := strings.TrimSpace(serverDir); v != "" {
		return v
	}
	return strings.TrimSpace(a.cfg.TempDir)
}

// setServerTempDir применяет настройку временной папки, переданную сервером.
func (a *Agent) setServerTempDir(dir string) {
	dir = strings.TrimSpace(dir)
	a.tempDirMu.Lock()
	old := a.serverTempDir
	a.serverTempDir = dir
	a.tempDirMu.Unlock()
	if old == dir {
		return
	}
	if dir == "" {
		a.cfg.Log.Printf("настройка временной папки от сервера пуста: используется автопоиск")
	} else {
		a.cfg.Log.Printf("настройка временной папки от сервера: %s", dir)
	}
}

// archiveTempBase возвращает базовый каталог для временных архивов. Если
// заданный путь не существует и не может быть создан (или недоступен для
// записи), выполняется автопоиск. Пустая строка означает, что подходящего
// каталога нет и используется рабочий каталог клиента.
func (a *Agent) archiveTempBase() string {
	return a.archiveTempBaseWith(autoArchiveTempBase)
}

func (a *Agent) archiveTempBaseWith(auto func() string) string {
	if desired := a.configuredTempDir(); desired != "" {
		if base, err := prepareTempBase(desired); err == nil {
			return base
		} else {
			a.cfg.Log.Printf("временный каталог %q недоступен: %v; выполняется автопоиск", desired, err)
		}
	}
	if auto == nil {
		return ""
	}
	return auto()
}

// autoArchiveTempBase определяется платформой (tempdir_windows.go и т. д.).
