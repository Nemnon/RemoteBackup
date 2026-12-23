package client

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"remotebackup/internal/pathutil"
	"remotebackup/internal/protocol"
)

func TestRestoreName(t *testing.T) {
	ts := time.Date(2024, 5, 17, 12, 0, 0, 0, time.Local).UnixNano()
	if got := restoreName(ts, "report.docx", 1); got != "2024-05-17_report.docx" {
		t.Fatalf("n=1: %q", got)
	}
	if got := restoreName(ts, "report.docx", 2); got != "2024-05-17_2_report.docx" {
		t.Fatalf("n=2: %q", got)
	}
	if got := restoreName(ts, "report.docx", 10); got != "2024-05-17_10_report.docx" {
		t.Fatalf("n=10: %q", got)
	}
}

func TestRestoreFileCreatesMissingFolder(t *testing.T) {
	root := t.TempDir()
	content := "restored-data"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/restore/1" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, content)
	}))
	defer srv.Close()
	ag, err := New(Config{
		Server:   strings.TrimPrefix(srv.URL, "http://"),
		ClientID: "c-file-test",
		WorkDir:  filepath.Join(t.TempDir(), "work"),
		Roots:    []string{root},
		Log:      log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mtime := time.Date(2024, 5, 17, 12, 0, 0, 0, time.Local)
	dir := pathutil.Join(pathutil.Clean(filepath.ToSlash(root)), "missing")
	res, err := ag.restoreFile(context.Background(), protocol.RestoreFileParams{
		VersionID: 1,
		Path:      pathutil.Join(dir, "report.txt"),
		MtimeNs:   mtime.UnixNano(),
		Size:      int64(len(content)),
		SHA256:    sha256Hex([]byte(content)),
		URL:       "/agent/restore/1",
	})
	if err != nil {
		t.Fatalf("restoreFile: %v", err)
	}
	if !res.Restored || res.Name != "2024-05-17_report.txt" || res.Path != pathutil.Join(dir, res.Name) {
		t.Fatalf("неожиданный результат: %+v", res)
	}
	restored := filepath.Join(root, "missing", res.Name)
	if got, err := os.ReadFile(restored); err != nil || string(got) != content {
		t.Fatalf("содержимое восстановленного файла: %q, %v", got, err)
	}
	fi, err := os.Stat(restored)
	if err != nil {
		t.Fatal(err)
	}
	if fi.ModTime().Unix() != mtime.Unix() {
		t.Fatalf("mtime восстановленного файла = %v, ожидалось %v", fi.ModTime(), mtime)
	}
}

func TestRestoreFileOutsideRoots(t *testing.T) {
	root := t.TempDir()
	a := &Agent{roots: []protocol.Root{{Path: pathutil.Clean(root)}}}
	_, err := a.restoreFile(context.Background(), protocol.RestoreFileParams{
		VersionID: 1,
		Path:      "/outside/report.txt",
		Size:      3,
		URL:       "/agent/restore/1",
	})
	if err == nil || !strings.Contains(err.Error(), "вне разрешённых корней") {
		t.Fatalf("ожидалась ошибка о разрешённых корнях, получено %v", err)
	}
}
