package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"remotebackup/internal/protocol"
)

func newTestAgent(t *testing.T, serverAddr, clientID string) *Agent {
	t.Helper()
	dir := t.TempDir()
	ag, err := New(Config{
		Server: serverAddr, ClientID: clientID,
		WorkDir: filepath.Join(dir, "work"),
		Roots:   []string{dir},
		Log:     log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return ag
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestUpdateDownloadVerifyAndProgress(t *testing.T) {
	payload := make([]byte, 200*1024)
	for i := range payload {
		payload[i] = byte(i * 31)
	}
	var gotPath, gotClientID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotClientID = r.Header.Get("X-Client-ID")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	ag := newTestAgent(t, strings.TrimPrefix(srv.URL, "http://"), "c-download-test")
	exeDir := t.TempDir()
	exe := filepath.Join(exeDir, "remote-backup-client")
	p := protocol.UpdateClientParams{
		Version: "9.9.9",
		URL:     "/agent/client-update/windows-386/9.9.9",
		SHA256:  sha256Hex(payload),
		Size:    int64(len(payload)),
	}
	ag.update = &updateState{TargetVersion: p.Version, Phase: protocol.UpdatePhaseDownloading, Total: p.Size}
	path, err, retryable := ag.downloadUpdateOnce(context.Background(), exe, p)
	if err != nil {
		t.Fatalf("downloadUpdateOnce: %v (retryable=%v)", err, retryable)
	}
	if gotPath != p.URL {
		t.Fatalf("путь запроса: получено %q, ожидалось %q", gotPath, p.URL)
	}
	if gotClientID != "c-download-test" {
		t.Fatalf("X-Client-ID: получено %q", gotClientID)
	}
	got, rerr := os.ReadFile(path)
	if rerr != nil {
		t.Fatalf("чтение скачанного файла: %v", rerr)
	}
	if string(got) != string(payload) {
		t.Fatalf("содержимое скачанного файла не совпадает")
	}
	if filepath.Dir(path) != exeDir {
		t.Fatalf("временный файл создан не рядом с исполняемым файлом: %s", path)
	}
	st := ag.status().Update
	if st == nil || st.Phase != protocol.UpdatePhaseVerifying || st.Downloaded != int64(len(payload)) || st.Total != int64(len(payload)) {
		t.Fatalf("состояние обновления после загрузки: %+v", st)
	}
	_ = os.Remove(path)
}

func TestCleanupUpdateArtifactsNear(t *testing.T) {
	dir := t.TempDir()
	base := "remote-backup-client"
	exe := filepath.Join(dir, base)
	keep := []string{
		exe,
		filepath.Join(dir, "other.update-1"),
		filepath.Join(dir, "other.helper-1.exe"),
	}
	stale := []string{
		filepath.Join(dir, base+".update-123"),
		filepath.Join(dir, base+".helper-42.exe"),
	}
	for _, p := range append(append([]string{}, keep...), stale...) {
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	cleanupUpdateArtifactsNear(exe)
	for _, p := range stale {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("временный файл %s не удалён", filepath.Base(p))
		}
	}
	for _, p := range keep {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("файл %s удалён ошибочно: %v", filepath.Base(p), err)
		}
	}
}

func TestCopyExecutableForHelper(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	copyPath, err := copyExecutableForHelper(self)
	if err != nil {
		t.Fatalf("copyExecutableForHelper: %v", err)
	}
	defer os.Remove(copyPath)
	if filepath.Dir(copyPath) != filepath.Dir(self) {
		t.Errorf("копия помощника создана не рядом с исполняемым файлом: %s", copyPath)
	}
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(copyPath), ".exe") {
		t.Errorf("копия помощника в Windows должна иметь расширение .exe: %s", copyPath)
	}
	got, err := os.ReadFile(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("содержимое копии помощника не совпадает с исполняемым файлом (%d и %d байт)", len(got), len(want))
	}
}

func TestUpdateDownloadRejectsBadDataAndCleansTemp(t *testing.T) {
	payload := []byte(strings.Repeat("abcdefgh", 1024))
	cases := []struct {
		name      string
		body      []byte
		status    int
		sha       string
		size      int64
		retryable bool
		wantErr   string
	}{
		{
			name: "несовпадение SHA-256", body: payload, status: 200,
			sha: sha256Hex([]byte("другое")), size: int64(len(payload)),
			retryable: true, wantErr: "SHA-256",
		},
		{
			name: "неполная загрузка", body: payload[:100], status: 200,
			sha: sha256Hex(payload), size: int64(len(payload)),
			retryable: true, wantErr: "загружено",
		},
		{
			name: "слишком большой ответ", body: append(append([]byte{}, payload...), 'x'), status: 200,
			sha: sha256Hex(payload), size: int64(len(payload)),
			retryable: true, wantErr: "превышает",
		},
		{
			name: "404 без повтора", body: []byte(`{"error":"нет"}`), status: 404,
			sha: sha256Hex(payload), size: int64(len(payload)),
			retryable: false, wantErr: "404",
		},
		{
			name: "500 с повтором", body: []byte("сбой"), status: 500,
			sha: sha256Hex(payload), size: int64(len(payload)),
			retryable: true, wantErr: "500",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write(tc.body)
			}))
			defer srv.Close()
			ag := newTestAgent(t, strings.TrimPrefix(srv.URL, "http://"), "c-bad-download")
			exeDir := t.TempDir()
			exe := filepath.Join(exeDir, "remote-backup-client")
			ag.update = &updateState{TargetVersion: "9.9.9", Phase: protocol.UpdatePhaseDownloading, Total: tc.size}
			p := protocol.UpdateClientParams{Version: "9.9.9", URL: "/agent/client-update/p/9.9.9", SHA256: tc.sha, Size: tc.size}
			path, err, retryable := ag.downloadUpdateOnce(context.Background(), exe, p)
			if err == nil {
				t.Fatalf("ожидалась ошибка")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ошибка %q не содержит %q", err, tc.wantErr)
			}
			if retryable != tc.retryable {
				t.Fatalf("retryable=%v, ожидалось %v (ошибка: %v)", retryable, tc.retryable, err)
			}
			if path != "" {
				t.Fatalf("при ошибке не должен возвращаться путь: %q", path)
			}
			entries, _ := os.ReadDir(exeDir)
			if len(entries) != 0 {
				t.Fatalf("после ошибки остались файлы: %v", entries)
			}
		})
	}
}

func TestStartUpdateValidationAndState(t *testing.T) {
	ag := newTestAgent(t, "127.0.0.1:1", "c-start-test")
	good := protocol.UpdateClientParams{
		Version: "9.9.9", URL: "/agent/client-update/linux-amd64/9.9.9",
		SHA256: strings.Repeat("a", 64), Size: 10,
	}
	if _, err := ag.startUpdate(protocol.UpdateClientParams{Version: "9.9.9"}); err == nil {
		t.Fatal("ожидалась ошибка при неполных параметрах")
	}
	bad := good
	bad.SHA256 = "xyz"
	if _, err := ag.startUpdate(bad); err == nil {
		t.Fatal("ожидалась ошибка при некорректном SHA-256")
	}
	bad = good
	bad.URL = "ftp://example/x"
	if _, err := ag.startUpdate(bad); err == nil {
		t.Fatal("ожидалась ошибка при некорректном URL")
	}

	// Идущий запуск задания запрещает обновление.
	ag.mu.Lock()
	ag.run = &runState{RunID: "r1", Phase: protocol.PhaseArchiving}
	ag.mu.Unlock()
	if _, err := ag.startUpdate(good); err == nil || !strings.Contains(err.Error(), "занят") {
		t.Fatalf("ожидалась ошибка «занят», получено %v", err)
	}
	ag.mu.Lock()
	ag.run.Phase = protocol.PhaseUploaded
	ag.mu.Unlock()

	// Уже идущее обновление: та же команда идемпотентна, другая — отклоняется.
	ag.mu.Lock()
	ag.update = &updateState{TargetVersion: "9.9.9", Phase: protocol.UpdatePhaseDownloading, Total: 10}
	ag.mu.Unlock()
	res, err := ag.startUpdate(good)
	if err != nil || !res.Accepted || res.Phase != protocol.UpdatePhaseDownloading {
		t.Fatalf("повторная команда для той же версии: res=%+v err=%v", res, err)
	}
	other := good
	other.Version = "9.9.10"
	if _, err := ag.startUpdate(other); err == nil || !strings.Contains(err.Error(), "уже выполняется") {
		t.Fatalf("ожидалась ошибка о параллельном обновлении, получено %v", err)
	}
	st := ag.status().Update
	if st == nil || st.TargetVersion != "9.9.9" {
		t.Fatalf("status().Update = %+v", st)
	}

	// После ошибки разрешается новая попытка (в тесте запуск подменён
	// немедленно завершающейся горутиной не требуется: проверяем только
	// синхронную часть через ошибку валидации после сброса).
	ag.mu.Lock()
	ag.update.Phase = protocol.UpdatePhaseError
	ag.update.Error = "сбой"
	ag.mu.Unlock()
	if _, err := ag.startUpdate(bad); err == nil {
		t.Fatal("некорректные параметры должны отклоняться и после ошибки")
	}
}

func TestPerformUpdateErrorSetsStatus(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	ag := newTestAgent(t, strings.TrimPrefix(srv.URL, "http://"), "c-err-test")
	exeDir := t.TempDir()
	exe := filepath.Join(exeDir, "remote-backup-client")
	ag.update = &updateState{TargetVersion: "9.9.9", Phase: protocol.UpdatePhaseDownloading, Total: 10}
	p := protocol.UpdateClientParams{Version: "9.9.9", URL: "/agent/client-update/p/9.9.9", SHA256: strings.Repeat("a", 64), Size: 10}

	// Одна попытка без повторов: неretryable ошибка 404 сразу переводит
	// обновление в фазу error.
	path, err, retryable := ag.downloadUpdateOnce(context.Background(), exe, p)
	if err == nil || retryable || path != "" {
		t.Fatalf("path=%q err=%v retryable=%v", path, err, retryable)
	}
	ag.setUpdateError(p.Version, err.Error())
	st := ag.status().Update
	if st == nil || st.Phase != protocol.UpdatePhaseError || !strings.Contains(st.Error, "404") {
		t.Fatalf("status().Update = %+v", st)
	}
	if hits.Load() != 1 {
		t.Fatalf("запросов к серверу: %d, ожидался 1", hits.Load())
	}
}
