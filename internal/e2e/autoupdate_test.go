package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"remotebackup/internal/client"
	"remotebackup/internal/server"
)

// goTool находит компилятор Go для сборки настоящего бинарника клиента и
// тестовой «новой версии» в тесте самообновления.
func goTool(t *testing.T) string {
	t.Helper()
	exe := "go"
	if runtime.GOOS == "windows" {
		exe = "go.exe"
	}
	if p := filepath.Join(runtime.GOROOT(), "bin", exe); fileExists(p) {
		return p
	}
	if p, err := exec.LookPath("go"); err == nil {
		return p
	}
	t.Skip("компилятор Go недоступен для сборки бинарников в тесте самообновления")
	return ""
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

func runGoBuild(t *testing.T, goBin, dir, out string, args ...string) {
	t.Helper()
	cmdArgs := append([]string{"build", "-o", out}, args...)
	cmd := exec.Command(goBin, cmdArgs...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if outBytes, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go %s: %v\n%s", strings.Join(cmdArgs, " "), err, outBytes)
	}
}

// TestClientAutoUpdateEndToEnd проверяет полный цикл самообновления на
// настоящих бинарниках: сервер видит устаревшую версию простаивающего
// клиента, отправляет update_client, клиент скачивает сборку по HTTP с порта
// агента, проверяет SHA-256, заменяет свой исполняемый файл и
// перезапускается с новой версией (которая в тесте только отмечает факт
// своего запуска).
func TestClientAutoUpdateEndToEnd(t *testing.T) {
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" {
		t.Skip("самообновление поддерживается в Windows и Linux")
	}
	// Клиент допускает только один экземпляр на машине; если он уже запущен
	// (например, рабочий клиент), тест пропускается, чтобы не мешать ему.
	release, err := client.AcquireInstanceLock("remote-backup-client")
	if err != nil {
		t.Skipf("на машине уже запущен экземпляр клиента: %v", err)
	}
	release()
	goBin := goTool(t)
	root := t.TempDir()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	binName := "remote-backup-client"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	clientDir := filepath.Join(root, "client")
	if err := os.MkdirAll(clientDir, 0755); err != nil {
		t.Fatal(err)
	}
	clientExe := filepath.Join(clientDir, binName)
	runGoBuild(t, goBin, repoRoot, clientExe, "./cmd/client")

	// «Новая версия» — маленькая программа, которая отмечает свой запуск рядом
	// с собой и завершается.
	fakeSrcDir := filepath.Join(root, "fake-src")
	if err := os.MkdirAll(fakeSrcDir, 0755); err != nil {
		t.Fatal(err)
	}
	fakeSrc := `package main

import (
	"os"
	"path/filepath"
	"time"
)

func main() {
	exe, err := os.Executable()
	if err != nil {
		os.Exit(3)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(exe), "started.marker"), []byte("started"), 0644); err != nil {
		os.Exit(4)
	}
	time.Sleep(200 * time.Millisecond)
}
`
	if err := os.WriteFile(filepath.Join(fakeSrcDir, "main.go"), []byte(fakeSrc), 0644); err != nil {
		t.Fatal(err)
	}
	newExe := filepath.Join(root, "new-client", binName)
	if err := os.MkdirAll(filepath.Dir(newExe), 0755); err != nil {
		t.Fatal(err)
	}
	runGoBuild(t, goBin, fakeSrcDir, newExe, "main.go")
	newBytes, err := os.ReadFile(newExe)
	if err != nil {
		t.Fatal(err)
	}
	wantHash := sha256.Sum256(newBytes)

	// Раскладываем сборку в каталоге обновлений сервера:
	// <clients>/9.9.9/<os>-<arch>/remote-backup-client[.exe].
	clientsDir := filepath.Join(root, "clients")
	releaseDir := filepath.Join(clientsDir, "9.9.9", runtime.GOOS+"-"+runtime.GOARCH)
	if err := os.MkdirAll(releaseDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(releaseDir, binName), newBytes, 0755); err != nil {
		t.Fatal(err)
	}

	logger := log.New(io.Discard, "", 0)
	if testing.Verbose() {
		logger = log.New(os.Stderr, "[srv-auto] ", log.Ltime|log.Lmicroseconds)
	}
	srv, err := server.New(server.Config{
		WebAddr:           "127.0.0.1:0",
		AgentAddr:         "127.0.0.1:0",
		DataDir:           filepath.Join(root, "server-data"),
		ClientsDir:        clientsDir,
		AdminPassword:     "test-password",
		PollInterval:      80 * time.Millisecond,
		ClientUpdateRetry: time.Second,
		Log:               logger,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		srv.Close()
		t.Fatalf("server.Start: %v", err)
	}
	t.Cleanup(func() { srv.Close() })

	workDir := filepath.Join(root, "work")
	rootsDir := filepath.Join(root, "roots")
	if err := os.MkdirAll(rootsDir, 0755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	oldCmd := exec.Command(clientExe, "-server", srv.AgentAddr(), "-workdir", workDir, "-roots", rootsDir)
	oldCmd.Stdout = &out
	oldCmd.Stderr = &out
	if err := oldCmd.Start(); err != nil {
		t.Fatalf("запуск старого клиента: %v", err)
	}
	t.Cleanup(func() {
		if oldCmd.Process != nil {
			_ = oldCmd.Process.Kill()
		}
	})
	oldDone := make(chan error, 1)
	go func() { oldDone <- oldCmd.Wait() }()

	// Ждём, пока новая версия будет запущена помощником обновления.
	marker := filepath.Join(clientDir, "started.marker")
	deadline := time.Now().Add(40 * time.Second)
	for {
		if fileExists(marker) {
			break
		}
		select {
		case werr := <-oldDone:
			// Старый процесс мог завершиться до того, как новый успел создать
			// маркер (помощник запускает новую версию уже после его выхода).
			if werr != nil {
				t.Fatalf("старый клиент завершился с ошибкой: %v\nвывод:\n%s", werr, out.String())
			}
			oldDone <- werr
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("новая версия клиента не была запущена за отведённое время\nвывод:\n%s", out.String())
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Старый процесс должен был завершиться штатно (ErrRestarting -> код 0).
	select {
	case werr := <-oldDone:
		if werr != nil {
			t.Fatalf("старый клиент завершился с ошибкой: %v\nвывод:\n%s", werr, out.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("старый клиент не завершился после запуска новой версии\nвывод:\n%s", out.String())
	}

	// Исполняемый файл заменён новой версией.
	gotBytes, err := os.ReadFile(clientExe)
	if err != nil {
		t.Fatalf("чтение заменённого файла клиента: %v", err)
	}
	if sha256.Sum256(gotBytes) != wantHash {
		t.Fatalf("исполняемый файл клиента не заменён новой версией (размер %d, ожидался %d)", len(gotBytes), len(newBytes))
	}
}
