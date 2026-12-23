package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"remotebackup/internal/protocol"
)

// Автоматическое обновление клиента по команде сервера update_client.
//
// Клиент скачивает сборку обычным HTTP-запросом на порт агента (заголовок
// X-Client-ID), проверяет размер и SHA-256 и сохраняет её во временный файл
// рядом с исполняемым файлом. В Windows запускается собственная копия во
// внутреннем режиме помощника (RB_INTERNAL_UPDATE=1): она дожидается выхода
// родителя, заменяет исполняемый файл и запускает новую версию с исходными
// аргументами, окружением и рабочим каталогом; родитель завершается с
// ErrRestarting. В Linux файл заменяется атомарным rename поверх работающего,
// а процесс перезапускает себя через execve с тем же PID (см. update_apply_unix.go).

const (
	updateEnvMarker = "RB_INTERNAL_UPDATE"
	updateEnvTarget = "RB_UPDATE_TARGET"
	updateEnvSource = "RB_UPDATE_SOURCE"
	updateEnvSHA256 = "RB_UPDATE_SHA256"
	updateEnvSize   = "RB_UPDATE_SIZE"
	updateEnvPID    = "RB_UPDATE_PID"
	updateEnvArgs   = "RB_UPDATE_ARGS"
	updateEnvCWD    = "RB_UPDATE_CWD"
	// updateEnvSelf задаётся только для копии помощника (в Windows), чтобы
	// помощник мог удалить свой временный файл после запуска новой версии.
	updateEnvSelf = "RB_UPDATE_SELF"

	updateDownloadAttempts = 4
)

var updateRetryDelays = []time.Duration{
	time.Second, 2 * time.Second, 5 * time.Second,
}

var updateHTTPClient = &http.Client{
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		DisableCompression:    true,
	},
}

type updateState struct {
	TargetVersion string
	Phase         string
	Downloaded    int64
	Total         int64
	Error         string
}

// IsUpdateHelper сообщает, запущен ли процесс во внутреннем режиме помощника
// обновления (до проверки параметров и захвата блокировки экземпляра).
func IsUpdateHelper() bool {
	return os.Getenv(updateEnvMarker) == "1"
}

func validSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func (a *Agent) hasActiveRunLocked() bool {
	r := a.run
	if r == nil {
		return false
	}
	switch r.Phase {
	case protocol.PhaseScanning, protocol.PhaseArchiving, protocol.PhaseArchiveReady, protocol.PhaseUploading:
		return true
	}
	return false
}

// setUpdateProgress обновляет прогресс текущего обновления, не затирая его,
// если команда уже заменена другой.
func (a *Agent) setUpdateProgress(target, phase string, downloaded, total int64, errText string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.update == nil || a.update.TargetVersion != target {
		return
	}
	a.update.Phase = phase
	a.update.Downloaded = downloaded
	if total > 0 {
		a.update.Total = total
	}
	a.update.Error = errText
}

func (a *Agent) setUpdateError(target, msg string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.update == nil || a.update.TargetVersion != target {
		return
	}
	a.update.Phase = protocol.UpdatePhaseError
	a.update.Error = msg
}

// startUpdate обрабатывает команду сервера update_client. Команда лишь
// запускает фоновую загрузку; состояние сообщается в ответ на опросы status.
func (a *Agent) startUpdate(p protocol.UpdateClientParams) (protocol.UpdateClientResult, error) {
	p.Version = strings.TrimSpace(p.Version)
	p.URL = strings.TrimSpace(p.URL)
	p.SHA256 = strings.TrimSpace(p.SHA256)
	if p.Version == "" || p.URL == "" || p.Size <= 0 || !validSHA256Hex(p.SHA256) {
		return protocol.UpdateClientResult{}, errors.New("некорректные параметры update_client")
	}
	if !strings.HasPrefix(p.URL, "/") && !strings.HasPrefix(p.URL, "http://") && !strings.HasPrefix(p.URL, "https://") {
		return protocol.UpdateClientResult{}, errors.New("некорректный url обновления")
	}
	p.SHA256 = strings.ToLower(p.SHA256)

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.restarting || (a.update != nil && a.update.Phase == protocol.UpdatePhaseRestarting) {
		return protocol.UpdateClientResult{}, errors.New("клиент уже перезапускается для обновления")
	}
	if a.hasActiveRunLocked() {
		return protocol.UpdateClientResult{}, errors.New("клиент занят запуском задания")
	}
	if a.update != nil && a.update.TargetVersion == p.Version &&
		(a.update.Phase == protocol.UpdatePhaseDownloading || a.update.Phase == protocol.UpdatePhaseVerifying) {
		// Повтор той же команды идемпотентен.
		return protocol.UpdateClientResult{Accepted: true, Version: p.Version, Phase: a.update.Phase}, nil
	}
	if a.update != nil && (a.update.Phase == protocol.UpdatePhaseDownloading || a.update.Phase == protocol.UpdatePhaseVerifying) {
		return protocol.UpdateClientResult{}, fmt.Errorf("уже выполняется обновление до версии %s", a.update.TargetVersion)
	}
	if a.updateCancel != nil {
		a.updateCancel()
		a.updateCancel = nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.updateCancel = cancel
	a.update = &updateState{
		TargetVersion: p.Version,
		Phase:         protocol.UpdatePhaseDownloading,
		Total:         p.Size,
	}
	go a.performUpdate(ctx, p)
	return protocol.UpdateClientResult{Accepted: true, Version: p.Version, Phase: protocol.UpdatePhaseDownloading}, nil
}

// performUpdate скачивает и проверяет сборку, затем запускает помощника и
// инициирует завершение текущего процесса.
// CleanupUpdateArtifacts удаляет временные файлы, оставшиеся от прошлых
// самообновлений: недокачанные сборки и копии помощника. Вызывается после
// захвата блокировки экземпляра, чтобы не задеть файлы работающего клиента.
func CleanupUpdateArtifacts() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	cleanupUpdateArtifactsNear(exe)
}

func cleanupUpdateArtifactsNear(exe string) {
	dir := filepath.Dir(exe)
	base := filepath.Base(exe)
	for _, pattern := range []string{base + ".update-*", base + ".helper-*"} {
		matches, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, p := range matches {
			_ = os.Remove(p)
		}
	}
}

func (a *Agent) performUpdate(ctx context.Context, p protocol.UpdateClientParams) {
	log := a.cfg.Log
	exe, err := os.Executable()
	if err != nil {
		a.setUpdateError(p.Version, "не удалось определить путь исполняемого файла: "+err.Error())
		return
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		a.setUpdateError(p.Version, "не удалось определить путь исполняемого файла: "+err.Error())
		return
	}
	cleanupUpdateArtifactsNear(exe)
	log.Printf("обновление: начинается загрузка версии %s (%d байт) из %s", p.Version, p.Size, p.URL)

	var tmpPath string
	attempts := updateDownloadAttempts
	if attempts < 1 {
		attempts = 1
	}
	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return
		}
		a.setUpdateProgress(p.Version, protocol.UpdatePhaseDownloading, 0, p.Size, "")
		path, derr, retryable := a.downloadUpdateOnce(ctx, exe, p)
		if derr == nil {
			tmpPath = path
			break
		}
		if ctx.Err() != nil {
			if path != "" {
				_ = os.Remove(path)
			}
			return
		}
		log.Printf("обновление: попытка %d из %d не удалась: %v", attempt+1, attempts, derr)
		if !retryable || attempt == attempts-1 {
			a.setUpdateError(p.Version, derr.Error())
			return
		}
		delay := updateRetryDelays[len(updateRetryDelays)-1]
		if attempt < len(updateRetryDelays) {
			delay = updateRetryDelays[attempt]
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
	if tmpPath == "" {
		a.setUpdateError(p.Version, "не удалось загрузить обновление")
		return
	}
	if ctx.Err() != nil {
		_ = os.Remove(tmpPath)
		return
	}

	if err := a.applyUpdate(exe, tmpPath, p); err != nil {
		_ = os.Remove(tmpPath)
		a.setUpdateError(p.Version, err.Error())
		log.Printf("обновление: %v", err)
	}
	return
}

type updateProgressWriter struct {
	a       *Agent
	target  string
	w       io.Writer
	written int64
	total   int64
	lastSet int64
}

func (w *updateProgressWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	if n > 0 {
		w.written += int64(n)
		// Обновляем состояние не на каждой мелкой записи, а примерно каждые
		// 64 КиБ, чтобы не брать мьютекс слишком часто.
		if w.written-w.lastSet >= 64*1024 || w.written >= w.total {
			w.lastSet = w.written
			w.a.setUpdateProgress(w.target, protocol.UpdatePhaseDownloading, w.written, w.total, "")
		}
	}
	return n, err
}

// downloadUpdateOnce выполняет одну попытку загрузки во временный файл рядом с
// исполняемым файлом. Возвращает путь к проверенному файлу, ошибку и признак
// целесообразности повтора.
func (a *Agent) downloadUpdateOnce(ctx context.Context, exe string, p protocol.UpdateClientParams) (string, error, bool) {
	rawURL := p.URL
	if strings.HasPrefix(rawURL, "/") {
		rawURL = a.client.baseURL + rawURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", fmt.Errorf("некорректный адрес обновления: %w", err), false
	}
	req.Header.Set("X-Client-ID", a.ClientID())
	resp, err := updateHTTPClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err(), false
		}
		return "", fmt.Errorf("загрузка обновления: %w", err), true
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		msg := strings.TrimSpace(string(body))
		if msg != "" {
			msg = ": " + msg
		}
		derr := fmt.Errorf("сервер вернул статус %d при выдаче обновления%s", resp.StatusCode, msg)
		retryable := resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests
		return "", derr, retryable
	}

	dir := filepath.Dir(exe)
	base := filepath.Base(exe)
	f, err := os.CreateTemp(dir, base+".update-*")
	if err != nil {
		return "", fmt.Errorf("не удалось создать временный файл рядом с %s: %w", exe, err), false
	}
	tmpPath := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}

	hasher := sha256.New()
	pw := &updateProgressWriter{a: a, target: p.Version, w: f, total: p.Size}
	// Ограничиваем чтение размером+1 байт, чтобы обнаружить несоответствие размера.
	written, cerr := io.Copy(io.MultiWriter(hasher, pw), io.LimitReader(resp.Body, p.Size+1))
	if cerr != nil {
		cleanup()
		if ctx.Err() != nil {
			return "", ctx.Err(), false
		}
		return "", fmt.Errorf("ошибка загрузки обновления: %w", cerr), true
	}
	if written > p.Size {
		cleanup()
		return "", fmt.Errorf("размер загруженного обновления превышает ожидаемый (%d байт)", p.Size), true
	}
	if written != p.Size {
		cleanup()
		return "", fmt.Errorf("загружено %d из %d байт обновления", written, p.Size), true
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return "", fmt.Errorf("не удалось сохранить обновление на диск: %w", err), false
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("не удалось закрыть файл обновления: %w", err), false
	}
	a.setUpdateProgress(p.Version, protocol.UpdatePhaseVerifying, written, p.Size, "")
	gotSHA := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(gotSHA, p.SHA256) {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("SHA-256 загруженного обновления не совпадает (получено %s, ожидалось %s)", gotSHA, p.SHA256), true
	}
	// Права на исполнение для Linux/macOS; в Windows вызов игнорируется.
	_ = os.Chmod(tmpPath, 0755)
	return tmpPath, nil, false
}

// launchUpdateHelper запускает режим помощника обновления, передавая ему
// параметры через переменные окружения. В Windows помощник запускается из
// временной копии исполняемого файла: работающий файл нельзя заменить, пока
// он является образом процесса.
func (a *Agent) launchUpdateHelper(exe, tmpPath string, p protocol.UpdateClientParams) error {
	argsJSON, err := json.Marshal(os.Args[1:])
	if err != nil {
		return err
	}
	cwd, _ := os.Getwd()
	vars := map[string]string{
		updateEnvMarker: "1",
		updateEnvTarget: exe,
		updateEnvSource: tmpPath,
		updateEnvSHA256: p.SHA256,
		updateEnvSize:   fmt.Sprintf("%d", p.Size),
		updateEnvPID:    fmt.Sprintf("%d", os.Getpid()),
		updateEnvArgs:   string(argsJSON),
		updateEnvCWD:    cwd,
	}
	helperExe := exe
	var helperCopy string
	if runtime.GOOS == "windows" {
		path, err := copyExecutableForHelper(exe)
		if err != nil {
			return fmt.Errorf("не удалось подготовить копию помощника: %w", err)
		}
		helperCopy = path
		helperExe = path
		vars[updateEnvSelf] = path
	}
	cmd := exec.Command(helperExe)
	cmd.Env = replaceEnv(os.Environ(), vars)
	// Отсоединённому помощнику не передаём консольные потоки родителя: в
	// Windows 7 они недействительны в новом процессе. nil означает NUL.
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	configureUpdateHelperCmd(cmd)
	if err := cmd.Start(); err != nil {
		if helperCopy != "" {
			_ = os.Remove(helperCopy)
		}
		return err
	}
	// Помощник должен пережить завершение текущего процесса; отпускаем его.
	_ = cmd.Process.Release()
	return nil
}

// copyExecutableForHelper копирует текущий исполняемый файл в временный файл
// с расширением .exe в том же каталоге (нужен в Windows, где работающий
// исполняемый файл нельзя переименовать или заменить).
func copyExecutableForHelper(exe string) (string, error) {
	src, err := os.Open(exe)
	if err != nil {
		return "", err
	}
	defer src.Close()
	dir, base := filepath.Dir(exe), filepath.Base(exe)
	dst, err := os.CreateTemp(dir, base+".helper-*.exe")
	if err != nil {
		return "", err
	}
	name := dst.Name()
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := dst.Sync(); err != nil {
		_ = dst.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

// replaceEnv возвращает копию base с добавленными/заменёнными переменными.
func replaceEnv(base []string, set map[string]string) []string {
	out := make([]string, 0, len(base)+len(set))
	for _, kv := range base {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		if _, ok := set[name]; ok {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range set {
		out = append(out, k+"="+v)
	}
	return out
}

// removeEnvVars удаляет из окружения перечисленные переменные.
func removeEnvVars(base []string, names ...string) []string {
	drop := make(map[string]bool, len(names))
	for _, n := range names {
		drop[n] = true
	}
	out := make([]string, 0, len(base))
	for _, kv := range base {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		if drop[name] {
			continue
		}
		out = append(out, kv)
	}
	return out
}
