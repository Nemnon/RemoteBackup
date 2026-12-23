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

func TestRestoreFolderCreatesDatedFolderAndSuffix(t *testing.T) {
	root := t.TempDir()
	contents := map[string]string{
		"/agent/restore/1": "one",
		"/agent/restore/2": "two-nested",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Client-ID") != "c-folder-test" {
			http.Error(w, "bad client", http.StatusUnauthorized)
			return
		}
		body, ok := contents[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	ag, err := New(Config{
		Server:   strings.TrimPrefix(srv.URL, "http://"),
		ClientID: "c-folder-test",
		WorkDir:  filepath.Join(t.TempDir(), "work"),
		Roots:    []string{root},
		Log:      log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srcDir := filepath.Join(root, "data", "Отчёты")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2024, 5, 17, 12, 0, 0, 0, time.Local).UnixNano()
	canon := pathutil.Clean(filepath.ToSlash(srcDir))
	params := protocol.RestoreFolderParams{
		Path: canon, MtimeNs: mtime,
		Files: []protocol.RestoreFolderFile{
			{VersionID: 1, Path: pathutil.Join(canon, "a.txt"), RelPath: "a.txt", MtimeNs: mtime, Size: 3, SHA256: sha256Hex([]byte("one")), URL: "/agent/restore/1"},
			{VersionID: 2, Path: pathutil.Join(canon, "sub/b.txt"), RelPath: "sub/b.txt", MtimeNs: mtime, Size: 10, SHA256: sha256Hex([]byte("two-nested")), URL: "/agent/restore/2"},
		},
	}
	res, err := ag.restoreFolder(context.Background(), params)
	if err != nil {
		t.Fatalf("restoreFolder: %v", err)
	}
	if !res.Restored || res.Name != "2024-05-17_Отчёты" || res.Files != 2 || res.Bytes != 13 {
		t.Fatalf("результат восстановления папки: %+v", res)
	}
	parentDir := filepath.Join(root, "data")
	if got, err := os.ReadFile(filepath.Join(parentDir, res.Name, "a.txt")); err != nil || string(got) != "one" {
		t.Fatalf("a.txt: %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(parentDir, res.Name, "sub", "b.txt")); err != nil || string(got) != "two-nested" {
		t.Fatalf("sub/b.txt: %q, %v", got, err)
	}
	// Повторное восстановление получает числовой суффикс.
	res2, err := ag.restoreFolder(context.Background(), params)
	if err != nil {
		t.Fatalf("повторное restoreFolder: %v", err)
	}
	if !res2.Restored || res2.Name != "2024-05-17_2_Отчёты" {
		t.Fatalf("имя при совпадении: %+v", res2)
	}
}

func TestRestoreFolderCreatesMissingParent(t *testing.T) {
	root := t.TempDir()
	content := "restored-folder"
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
		ClientID: "c-folder-create",
		WorkDir:  filepath.Join(t.TempDir(), "work"),
		Roots:    []string{root},
		Log:      log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2024, 5, 17, 12, 0, 0, 0, time.Local)
	parentCanon := pathutil.Join(pathutil.Clean(filepath.ToSlash(root)), "missing")
	canon := pathutil.Join(parentCanon, "Отчёты")
	res, err := ag.restoreFolder(context.Background(), protocol.RestoreFolderParams{
		Path: canon, MtimeNs: mtime.UnixNano(),
		Files: []protocol.RestoreFolderFile{{
			VersionID: 1, Path: pathutil.Join(canon, "a.txt"), RelPath: "a.txt",
			MtimeNs: mtime.UnixNano(), Size: int64(len(content)), SHA256: sha256Hex([]byte(content)), URL: "/agent/restore/1",
		}},
	})
	if err != nil {
		t.Fatalf("restoreFolder: %v", err)
	}
	if !res.Restored || res.Name != "2024-05-17_Отчёты" || res.Path != pathutil.Join(parentCanon, res.Name) {
		t.Fatalf("неожиданный результат: %+v", res)
	}
	folderNative := filepath.Join(root, "missing", res.Name)
	if got, err := os.ReadFile(filepath.Join(folderNative, "a.txt")); err != nil || string(got) != content {
		t.Fatalf("содержимое восстановленного файла: %q, %v", got, err)
	}
	fi, err := os.Stat(filepath.Join(folderNative, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.ModTime().Unix() != mtime.Unix() {
		t.Fatalf("mtime восстановленного файла = %v, ожидалось %v", fi.ModTime(), mtime)
	}
	di, err := os.Stat(folderNative)
	if err != nil {
		t.Fatal(err)
	}
	if di.ModTime().Unix() != mtime.Unix() {
		t.Fatalf("mtime восстановленной папки = %v, ожидалось %v", di.ModTime(), mtime)
	}
}

func TestRestoreFolderRejectsUnsafeRelativePath(t *testing.T) {
	root := t.TempDir()
	ag := &Agent{roots: []protocol.Root{{Path: pathutil.Clean(filepath.ToSlash(root))}}}
	canon := pathutil.Join(pathutil.Clean(filepath.ToSlash(root)), "Отчёты")
	_, err := ag.restoreFolder(context.Background(), protocol.RestoreFolderParams{
		Path: canon, MtimeNs: time.Now().UnixNano(),
		Files: []protocol.RestoreFolderFile{{VersionID: 1, Path: canon, RelPath: "../escape.txt", Size: 1, URL: "/agent/restore/1"}},
	})
	if err == nil || !strings.Contains(err.Error(), "некорректный путь файла") {
		t.Fatalf("ожидалась ошибка пути, получено %v", err)
	}
}
