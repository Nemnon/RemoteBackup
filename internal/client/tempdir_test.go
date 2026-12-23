package client

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestChooseTempBaseSelectsLargestFixedWritable(t *testing.T) {
	root := t.TempDir()
	// Несъёмные диски с разным свободным местом; съёмный диск с самым большим
	// местом должен игнорироваться.
	bigRemovable := filepath.Join(root, "removable")
	bigFixed := filepath.Join(root, "big-fixed")
	smallFixed := filepath.Join(root, "small-fixed")
	for _, d := range []string{bigRemovable, bigFixed, smallFixed} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	cands := []tempDisk{
		{Root: smallFixed, Fixed: true, Free: 100},
		{Root: bigRemovable, Fixed: false, Free: 1 << 40},
		{Root: bigFixed, Fixed: true, Free: 500},
	}
	got := chooseTempBase(cands, probeWritableDir)
	want := filepath.Join(bigFixed, archiveTempDirName)
	if got != want {
		t.Fatalf("выбран %q, ожидался %q", got, want)
	}
	if fi, err := os.Stat(want); err != nil || !fi.IsDir() {
		t.Fatalf("каталог %s не создан: %v", want, err)
	}

	// Если на самом большом диске каталог создать нельзя, берётся следующий.
	got = chooseTempBase(cands, func(dir string) error {
		if strings.HasPrefix(dir, bigFixed) {
			return errors.New("нет прав")
		}
		return probeWritableDir(dir)
	})
	want = filepath.Join(smallFixed, archiveTempDirName)
	if got != want {
		t.Fatalf("при недоступном диске выбран %q, ожидался %q", got, want)
	}

	// Только съёмные диски или нулевое место — пустой результат.
	if got := chooseTempBase([]tempDisk{{Root: bigRemovable, Fixed: false, Free: 999}}, probeWritableDir); got != "" {
		t.Fatalf("съёмный диск не должен выбираться: %q", got)
	}
	if got := chooseTempBase([]tempDisk{{Root: bigFixed, Fixed: true, Free: 0}}, probeWritableDir); got != "" {
		t.Fatalf("диск с нулевым свободным местом не должен выбираться: %q", got)
	}
}

func TestArchiveTempBaseConfiguredAndAutoFallback(t *testing.T) {
	root := t.TempDir()
	autoDir := filepath.Join(root, "auto")
	auto := func() string { return autoDir }
	a := &Agent{cfg: Config{WorkDir: filepath.Join(root, "work"), Log: discardLogger()}}

	// Без настроек и без -tempdir используется автопоиск.
	if got := a.archiveTempBaseWith(auto); got != autoDir {
		t.Fatalf("без настройки выбран %q, ожидался автопоиск %q", got, autoDir)
	}

	// Указанный путь, которого ещё нет, создаётся и используется.
	desired := filepath.Join(root, "custom", "temp")
	a.setServerTempDir(desired)
	if got := a.archiveTempBaseWith(auto); got != desired {
		t.Fatalf("выбран %q, ожидался заданный каталог %q", got, desired)
	}
	if fi, err := os.Stat(desired); err != nil || !fi.IsDir() {
		t.Fatalf("заданный каталог %s не создан: %v", desired, err)
	}

	// Путь, который невозможно создать (родитель — файл), приводит к автопоиску.
	blocker := filepath.Join(root, "blocker-file")
	if err := os.WriteFile(blocker, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	a.setServerTempDir(filepath.Join(blocker, "sub"))
	if got := a.archiveTempBaseWith(auto); got != autoDir {
		t.Fatalf("при несоздаваемом пути выбран %q, ожидался автопоиск %q", got, autoDir)
	}

	// Относительный путь не принимается — автопоиск.
	a.setServerTempDir("relative/temp")
	if got := a.archiveTempBaseWith(auto); got != autoDir {
		t.Fatalf("при относительном пути выбран %q, ожидался автопоиск %q", got, autoDir)
	}

	// При пустой настройке сервера используется локальный -tempdir.
	local := filepath.Join(root, "local-temp")
	a.cfg.TempDir = local
	a.setServerTempDir("")
	if got := a.archiveTempBaseWith(auto); got != local {
		t.Fatalf("выбран %q, ожидался локальный каталог %q", got, local)
	}

	// Настройка сервера имеет приоритет над локальным -tempdir, а при её
	// недоступности снова используется автопоиск.
	serverDir := filepath.Join(root, "server-temp")
	a.setServerTempDir(serverDir)
	if got := a.archiveTempBaseWith(auto); got != serverDir {
		t.Fatalf("выбран %q, ожидался серверный каталог %q", got, serverDir)
	}
	a.setServerTempDir(filepath.Join(blocker, "sub"))
	if got := a.archiveTempBaseWith(auto); got != autoDir {
		t.Fatalf("при недоступной настройке сервера выбран %q, ожидался автопоиск %q", got, autoDir)
	}
}

func TestRemoveArchiveStagingKeepsConfiguredParent(t *testing.T) {
	root := t.TempDir()
	a := &Agent{cfg: Config{WorkDir: filepath.Join(root, "work"), Log: discardLogger()}}

	// Автоматический каталог RemoteBackupTemp удаляется целиком, если пуст.
	autoBase := filepath.Join(root, archiveTempDirName)
	autoDir := filepath.Join(autoBase, "run-r1")
	if err := os.MkdirAll(autoDir, 0755); err != nil {
		t.Fatal(err)
	}
	a.removeArchiveStaging("r1", filepath.Join(autoDir, "a.rbz"))
	if _, err := os.Stat(autoBase); !os.IsNotExist(err) {
		t.Fatalf("пустой %s должен быть удалён: %v", autoBase, err)
	}

	// Заданный администратором каталог не удаляется, даже если опустел.
	customBase := filepath.Join(root, "custom-temp")
	customDir := filepath.Join(customBase, "run-r2")
	if err := os.MkdirAll(customDir, 0755); err != nil {
		t.Fatal(err)
	}
	a.removeArchiveStaging("r2", filepath.Join(customDir, "a.rbz"))
	if _, err := os.Stat(customDir); !os.IsNotExist(err) {
		t.Fatalf("каталог запуска %s должен быть удалён: %v", customDir, err)
	}
	if fi, err := os.Stat(customBase); err != nil || !fi.IsDir() {
		t.Fatalf("заданный каталог %s не должен удаляться: %v", customBase, err)
	}
}
