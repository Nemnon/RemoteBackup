package client

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestMain обслуживает внутренние режимы, которые запускаются как отдельные
// процессы в тесте самообновления:
//   - RB_INTERNAL_UPDATE=1 — помощник обновления (RunUpdateHelper);
//   - RB_TEST_CHILD_RECORD — «новая версия клиента», записывающая аргументы,
//     каталог и окружение и завершающаяся;
//   - RB_TEST_SLEEP_FILE — процесс-«старый клиент», ждущий файл-сигнал.
func TestMain(m *testing.M) {
	if os.Getenv("RB_TEST_INVALID_STD") == "1" {
		invalidateStandardStreams()
	}
	if os.Getenv(updateEnvMarker) == "1" {
		os.Exit(RunUpdateHelper())
	}
	if rec := os.Getenv("RB_TEST_CHILD_RECORD"); rec != "" {
		os.Exit(runRecordedChild(rec))
	}
	if sig := os.Getenv("RB_TEST_SLEEP_FILE"); sig != "" {
		for {
			if _, err := os.Stat(sig); err == nil {
				os.Exit(0)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	os.Exit(m.Run())
}

type childRecord struct {
	Args          []string `json:"args"`
	Cwd           string   `json:"cwd"`
	HasUpdateEnv  bool     `json:"has_update_env"`
	HasHelperVars bool     `json:"has_helper_vars"`
}

func runRecordedChild(recordPath string) int {
	rec := childRecord{Args: os.Args[1:]}
	rec.Cwd, _ = os.Getwd()
	rec.HasUpdateEnv = os.Getenv(updateEnvMarker) != ""
	for _, k := range []string{updateEnvTarget, updateEnvSource, updateEnvSHA256, updateEnvSize, updateEnvPID, updateEnvArgs} {
		if os.Getenv(k) != "" {
			rec.HasHelperVars = true
		}
	}
	b, _ := json.Marshal(rec)
	_ = os.WriteFile(recordPath, b, 0644)
	return 0
}

func TestRunUpdateHelperReplacesFileAndRestarts(t *testing.T) {
	runUpdateHelperRestartTest(t, false)
}

func TestRunUpdateHelperWithInvalidStandardStreams(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("проверка недействительных стандартных потоков относится к Windows")
	}
	// Воспроизводит Windows 7: отсоединённый помощник получил от старого
	// клиента недействительные консольные псевдодескрипторы, но всё равно
	// должен заменить файл и запустить новую версию.
	runUpdateHelperRestartTest(t, true)
}

func runUpdateHelperRestartTest(t *testing.T, invalidStd bool) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	selfBytes, err := os.ReadFile(self)
	if err != nil {
		t.Fatalf("чтение тестового бинарника: %v", err)
	}
	dir := t.TempDir()
	targetName := "remote-backup-client"
	if runtime.GOOS == "windows" {
		targetName += ".exe"
	}
	target := filepath.Join(dir, targetName)
	source := filepath.Join(dir, targetName+".update-test")
	if err := os.WriteFile(target, selfBytes, 0755); err != nil {
		t.Fatalf("запись старого бинарника: %v", err)
	}
	// «Новая версия» — тот же тестовый бинарник с добавленной меткой; ОС
	// игнорирует хвостовые данные PE/ELF, поэтому он остаётся исполняемым.
	newBytes := append(append([]byte{}, selfBytes...), []byte("NEW-VERSION-MARKER-9.9.9")...)
	if err := os.WriteFile(source, newBytes, 0755); err != nil {
		t.Fatalf("запись нового бинарника: %v", err)
	}
	sum := sha256.Sum256(newBytes)
	wantSHA := hex.EncodeToString(sum[:])

	// Процесс-«старый клиент», завершения которого ждёт помощник.
	signalFile := filepath.Join(dir, "exit-old.signal")
	oldCmd := exec.Command(self)
	oldCmd.Env = append(os.Environ(), "RB_TEST_SLEEP_FILE="+signalFile)
	if err := oldCmd.Start(); err != nil {
		t.Fatalf("запуск старого процесса: %v", err)
	}
	t.Cleanup(func() {
		_ = oldCmd.Process.Kill()
	})

	recordPath := filepath.Join(dir, "child-record.json")
	args := []string{"-server", "192.0.2.10:9443", "-workdir", `C:\ProgramData\RB Test`}
	argsJSON, _ := json.Marshal(args)
	cwd := t.TempDir()
	helper := exec.Command(self)
	helper.Dir = cwd
	helper.Env = replaceEnv(os.Environ(), map[string]string{
		updateEnvMarker:        "1",
		updateEnvTarget:        target,
		updateEnvSource:        source,
		updateEnvSHA256:        wantSHA,
		updateEnvSize:          fmt.Sprintf("%d", len(newBytes)),
		updateEnvPID:           fmt.Sprintf("%d", oldCmd.Process.Pid),
		updateEnvArgs:          string(argsJSON),
		updateEnvCWD:           cwd,
		"RB_TEST_CHILD_RECORD": recordPath,
	})
	if invalidStd {
		helper.Env = append(helper.Env, "RB_TEST_INVALID_STD=1")
	}
	var helperOut strings.Builder
	helper.Stdout = &helperOut
	helper.Stderr = &helperOut
	if err := helper.Start(); err != nil {
		t.Fatalf("запуск помощника: %v", err)
	}
	helperDone := make(chan error, 1)
	go func() { helperDone <- helper.Wait() }()
	t.Cleanup(func() {
		if helper.Process != nil {
			_ = helper.Process.Kill()
		}
	})

	// Пока старый процесс жив, помощник не должен заменять файл.
	select {
	case err := <-helperDone:
		t.Fatalf("помощник завершился до выхода старого процесса: %v\n%s", err, helperOut.String())
	case <-time.After(400 * time.Millisecond):
	}
	if got, _ := os.ReadFile(target); string(got) != string(selfBytes) {
		t.Fatal("исполняемый файл заменён, пока старый процесс ещё работает")
	}

	// Отпускаем старый процесс и ждём завершения помощника.
	if err := os.WriteFile(signalFile, []byte("exit"), 0644); err != nil {
		t.Fatalf("создание файла-сигнала: %v", err)
	}
	select {
	case err := <-helperDone:
		if err != nil {
			t.Fatalf("помощник завершился с ошибкой: %v\n%s", err, helperOut.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("помощник не завершился вовремя\n%s", helperOut.String())
	}

	// Файл заменён на новую версию.
	gotTarget, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("чтение заменённого файла: %v", err)
	}
	if string(gotTarget) != string(newBytes) {
		t.Fatalf("исполняемый файл не заменён новой версией (размер %d, ожидался %d)", len(gotTarget), len(newBytes))
	}

	// Новая версия запущена с исходными аргументами, каталогом и без служебных
	// переменных окружения.
	var rec childRecord
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, rerr := os.ReadFile(recordPath)
		if rerr == nil && json.Unmarshal(b, &rec) == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("новая версия клиента не запустилась; вывод помощника:\n%s", helperOut.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if strings.Join(rec.Args, "\x00") != strings.Join(args, "\x00") {
		t.Fatalf("аргументы перезапуска: получено %q, ожидалось %q", rec.Args, args)
	}
	if filepath.Clean(rec.Cwd) != filepath.Clean(cwd) {
		t.Fatalf("рабочий каталог перезапуска: получено %q, ожидалось %q", rec.Cwd, cwd)
	}
	if rec.HasUpdateEnv || rec.HasHelperVars {
		t.Fatalf("служебные переменные обновления не удалены из окружения: %+v", rec)
	}
}

func TestRunUpdateHelperRejectsBadHash(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	source := filepath.Join(dir, "source")
	original := []byte("old-binary")
	if err := os.WriteFile(target, original, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte("new-binary"), 0755); err != nil {
		t.Fatal(err)
	}
	helper := exec.Command(self)
	helper.Env = replaceEnv(os.Environ(), map[string]string{
		updateEnvMarker: "1",
		updateEnvTarget: target,
		updateEnvSource: source,
		updateEnvSHA256: strings.Repeat("0", 64),
		updateEnvSize:   fmt.Sprintf("%d", len("new-binary")),
		updateEnvPID:    "1",
		updateEnvArgs:   "[]",
		updateEnvCWD:    dir,
	})
	out, err := helper.CombinedOutput()
	if err == nil {
		t.Fatalf("помощник должен был завершиться ошибкой; вывод: %s", out)
	}
	// target не изменён, source удалён как испорченный.
	if got, _ := os.ReadFile(target); string(got) != string(original) {
		t.Fatalf("target изменён при неверном SHA-256: %q", got)
	}
	if _, serr := os.Stat(source); !os.IsNotExist(serr) {
		t.Fatalf("испорченный source не удалён: %v", serr)
	}
}
