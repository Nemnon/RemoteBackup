package client

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const updateHelperTimeout = 60 * time.Second

// RunUpdateHelper — внутренний режим процесса клиента, запущенный через
// RB_INTERNAL_UPDATE=1 при самообновлении. Он проверяет скачанный файл, ждёт
// завершения родительского процесса, заменяет исполняемый файл и запускает
// новую версию с исходными аргументами, окружением и рабочим каталогом.
// Возвращает код завершения процесса-помощника.
func RunUpdateHelper() int {
	logf := func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "[client-update] "+format+"\n", args...)
	}
	target := strings.TrimSpace(os.Getenv(updateEnvTarget))
	source := strings.TrimSpace(os.Getenv(updateEnvSource))
	wantSHA := strings.ToLower(strings.TrimSpace(os.Getenv(updateEnvSHA256)))
	sizeRaw := strings.TrimSpace(os.Getenv(updateEnvSize))
	pidRaw := strings.TrimSpace(os.Getenv(updateEnvPID))
	argsRaw := os.Getenv(updateEnvArgs)
	cwd := os.Getenv(updateEnvCWD)
	if target == "" || source == "" || wantSHA == "" || sizeRaw == "" || pidRaw == "" {
		logf("ошибка: не заданы параметры обновления")
		return 2
	}
	pid, err := strconv.Atoi(pidRaw)
	if err != nil || pid <= 0 {
		logf("ошибка: некорректный идентификатор родительского процесса %q", pidRaw)
		return 2
	}
	wantSize, err := strconv.ParseInt(sizeRaw, 10, 64)
	if err != nil || wantSize <= 0 {
		logf("ошибка: некорректный размер обновления %q", sizeRaw)
		return 2
	}
	var args []string
	if strings.TrimSpace(argsRaw) != "" {
		if err := json.Unmarshal([]byte(argsRaw), &args); err != nil {
			logf("ошибка: некорректные аргументы перезапуска: %v", err)
			return 2
		}
	}

	// Повторно проверяем скачанный файл до ожидания завершения родителя.
	fi, err := os.Stat(source)
	if err != nil || !fi.Mode().IsRegular() {
		logf("ошибка: скачанный файл обновления %s недоступен: %v", source, err)
		return 1
	}
	if fi.Size() != wantSize {
		logf("ошибка: размер скачанного файла %d не совпадает с ожидаемым %d", fi.Size(), wantSize)
		_ = os.Remove(source)
		return 1
	}
	f, err := os.Open(source)
	if err != nil {
		logf("ошибка: не удалось открыть %s: %v", source, err)
		return 1
	}
	h := sha256.New()
	_, cerr := io.Copy(h, f)
	_ = f.Close()
	if cerr != nil {
		logf("ошибка: чтение %s: %v", source, cerr)
		return 1
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(gotSHA, wantSHA) {
		logf("ошибка: SHA-256 скачанного файла не совпадает (получено %s, ожидалось %s)", gotSHA, wantSHA)
		_ = os.Remove(source)
		return 1
	}

	// Ждём завершения родителя: он держит блокировку экземпляра, а в Windows —
	// и сам исполняемый файл, который нельзя заменить, пока процесс жив.
	if err := waitForProcessExit(pid, updateHelperTimeout); err != nil {
		// По истечении срока всё равно пробуем заменить файл: возможно,
		// родитель уже завершился, но проверка не смогла это увидеть.
		logf("предупреждение: %v", err)
	}

	var lastErr error
	deadline := time.Now().Add(30 * time.Second)
	replaced := false
	for {
		if err := os.Rename(source, target); err == nil {
			replaced = true
			break
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !replaced {
		logf("ошибка: не удалось заменить исполняемый файл %s: %v", target, lastErr)
		_ = os.Remove(source)
		return 1
	}
	_ = os.Chmod(target, 0755)

	// Запускаем новую версию с исходными аргументами, окружением и каталогом.
	child := exec.Command(target, args...)
	child.Env = removeEnvVars(os.Environ(),
		updateEnvMarker, updateEnvTarget, updateEnvSource, updateEnvSHA256,
		updateEnvSize, updateEnvPID, updateEnvArgs, updateEnvSelf)
	if cwd != "" {
		child.Dir = cwd
	}
	// Не наследуем стандартные потоки помощника: в Windows 7 у отсоединённого
	// процесса консольные псевдодескрипторы недействительны, и передача их в
	// CreateProcess завершается ошибкой. nil означает NUL-устройство.
	child.Stdin = nil
	child.Stdout = nil
	child.Stderr = nil
	if err := child.Start(); err != nil {
		logf("ошибка: не удалось запустить обновлённый клиент %s: %v", target, err)
		return 1
	}
	pidNew := child.Process.Pid
	_ = child.Process.Release()
	// Копия помощника больше не нужна. В Windows работающий файл удалить
	// нельзя — её уберёт новый клиент при следующем запуске или обновлении.
	if self := os.Getenv(updateEnvSelf); self != "" {
		_ = os.Remove(self)
	}
	logf("клиент обновлён: %s, запущена новая версия (pid %d)", filepath.Base(target), pidNew)
	return 0
}
