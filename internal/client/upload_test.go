package client

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"remotebackup/internal/transfer"
)

func discardLogger() *log.Logger { return log.New(io.Discard, "", 0) }

func testTimeouts() uploadTimeouts {
	return uploadTimeouts{
		dial:           2 * time.Second,
		writeIdle:      2 * time.Second,
		responseHeader: 2 * time.Second,
	}
}

func fastBackoff(int) time.Duration { return time.Millisecond }

func writeTempFile(t *testing.T, dir, name string, data []byte) (string, string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return p, hex.EncodeToString(sum[:])
}

func TestUploadManifestServerErrorsBounded(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"error":"storage_error"}`)
	}))
	defer srv.Close()

	cfg := Config{Server: srv.URL, Log: discardLogger()}
	c := newHTTPUploadClientWith(cfg, func() string { return "c-test" }, testTimeouts(), fastBackoff, time.Millisecond)
	manifestPath, sha := writeTempFile(t, t.TempDir(), "manifest.json.gz", []byte("manifest-data"))

	err := c.uploadManifest(context.Background(), "u-test", manifestPath, sha)
	if err == nil {
		t.Fatal("ожидалась ошибка после повторных 500-х ответов сервера")
	}
	if !isFatal(err) {
		t.Fatalf("ошибка должна быть фатальной для запуска, получено: %v", err)
	}
	if got := attempts.Load(); got != 5 {
		t.Fatalf("ожидалось 5 попыток загрузки манифеста, выполнено %d", got)
	}
	if !strings.Contains(err.Error(), "500") {
		t.Fatalf("в ошибке нет кода ответа сервера: %v", err)
	}
}

func TestUploadManifestNetworkErrorsRetryUntilCanceled(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		// Обрываем соединение без ответа: это сетевая, а не серверная ошибка.
		panic(http.ErrAbortHandler)
	}))
	defer srv.Close()

	cfg := Config{Server: srv.URL, Log: discardLogger()}
	c := newHTTPUploadClientWith(cfg, func() string { return "c-test" }, testTimeouts(), fastBackoff, time.Millisecond)
	manifestPath, sha := writeTempFile(t, t.TempDir(), "manifest.json.gz", []byte("manifest-data"))

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	err := c.uploadManifest(ctx, "u-test", manifestPath, sha)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ожидалось завершение по контексту, получено: %v", err)
	}
	if got := attempts.Load(); got <= 5 {
		t.Fatalf("сетевые ошибки должны повторяться без ограничения в 5 попыток, попыток: %d", got)
	}
}

// startSilentHTTPServer принимает соединения, читает только заголовки запроса
// и больше ничего не делает: имитирует сервер, который принял TCP-соединение,
// но перестал читать тело или отвечать.
func startSilentHTTPServer(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	done := make(chan struct{})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
			go func(c net.Conn) {
				br := bufio.NewReader(c)
				for {
					line, err := br.ReadString('\n')
					if err != nil || line == "\r\n" {
						break
					}
				}
				<-done
			}(conn)
		}
	}()
	cleanup := func() {
		close(done)
		ln.Close()
		mu.Lock()
		for _, c := range conns {
			c.Close()
		}
		mu.Unlock()
	}
	return ln.Addr().String(), cleanup
}

func TestUploadStalledServerTimesOut(t *testing.T) {
	addr, cleanup := startSilentHTTPServer(t)
	defer cleanup()

	cfg := Config{Server: addr, Log: discardLogger()}
	timeouts := uploadTimeouts{dial: time.Second, writeIdle: 200 * time.Millisecond, responseHeader: 250 * time.Millisecond}
	c := newHTTPUploadClientWith(cfg, func() string { return "c-test" }, timeouts, fastBackoff, time.Millisecond)

	t.Run("ожидание ответа на манифест", func(t *testing.T) {
		manifestPath, sha := writeTempFile(t, t.TempDir(), "manifest.json.gz", []byte("small-manifest"))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		start := time.Now()
		err := c.uploadManifestOnce(ctx, "u-test", manifestPath, sha)
		if err == nil {
			t.Fatal("ожидалась ошибка таймаута")
		}
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Fatalf("ожидалась сетевая ошибка таймаута, получено: %v", err)
		}
		if d := time.Since(start); d > 4*time.Second {
			t.Fatalf("таймаут сработал слишком поздно: %v", d)
		}
	})

	t.Run("простой при записи большого тела", func(t *testing.T) {
		dir := t.TempDir()
		manifestPath := filepath.Join(dir, "big.json.gz")
		f, err := os.Create(manifestPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(64 << 20); err != nil {
			f.Close()
			t.Fatal(err)
		}
		f.Close()
		timeouts := uploadTimeouts{dial: time.Second, writeIdle: 200 * time.Millisecond, responseHeader: 30 * time.Second}
		c := newHTTPUploadClientWith(cfg, func() string { return "c-test" }, timeouts, fastBackoff, time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		start := time.Now()
		err = c.uploadManifestOnce(ctx, "u-test", manifestPath, strings.Repeat("a", 64))
		if err == nil {
			t.Fatal("ожидалась ошибка таймаута записи")
		}
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Fatalf("ожидалась сетевая ошибка таймаута записи, получено: %v", err)
		}
		if d := time.Since(start); d > 8*time.Second {
			t.Fatalf("таймаут записи сработал слишком поздно: %v", d)
		}
	})
}

func TestUploadArchiveServerErrorsBounded(t *testing.T) {
	var manifestCalls, appendCalls, statusCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/manifest"):
			manifestCalls.Add(1)
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"ok":true}`)
		case strings.HasSuffix(r.URL.Path, "/status"):
			statusCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"upload_id":"u-test","offset":0,"expected_size":4,"state":"receiving"}`)
		default:
			appendCalls.Add(1)
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"error":"transfer_error"}`)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	manifestPath, msha := writeTempFile(t, dir, "manifest.json.gz", []byte("manifest"))
	archivePath, asha := writeTempFile(t, dir, "archive.rbz", []byte("data"))

	cfg := Config{Server: srv.URL, Log: discardLogger()}
	c := newHTTPUploadClientWith(cfg, func() string { return "c-test" }, testTimeouts(), fastBackoff, time.Millisecond)
	prog := &transfer.Progress{}
	err := c.uploadAll(context.Background(), "u-test", archivePath, manifestPath, asha, msha, 4, 0, prog)
	if err == nil {
		t.Fatal("ожидалась ошибка после повторных 500-х ответов сервера на дозапись")
	}
	if !isFatal(err) {
		t.Fatalf("ошибка должна быть фатальной, получено: %v", err)
	}
	if got := appendCalls.Load(); got != 5 {
		t.Fatalf("ожидалось 5 попыток дозаписи, выполнено %d", got)
	}
	if manifestCalls.Load() != 1 {
		t.Fatalf("манифест должен загружаться один раз, вызовов: %d", manifestCalls.Load())
	}
	if statusCalls.Load() == 0 {
		t.Fatal("после обрыва/ошибки клиент должен запрашивать подтверждённое смещение")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Fatalf("в ошибке нет кода ответа сервера: %v", err)
	}
}
