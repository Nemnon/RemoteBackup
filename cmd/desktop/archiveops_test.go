package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"remotebackup/internal/pathutil"
)

func TestCreateOpenAndExtractArchive(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "src")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2024, 5, 17, 12, 30, 0, 0, time.Local)
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("alpha"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "b.txt"), []byte("beta-data"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(src, "a.txt"), mtime, mtime); err != nil {
		t.Fatal(err)
	}

	archivePath := filepath.Join(base, "out", "test")
	res, err := CreateArchive(CreateParams{SourceDir: src, DestPath: archivePath, Preset: "fast"}, nil)
	if err != nil {
		t.Fatalf("CreateArchive: %v", err)
	}
	if res.Files != 2 || res.ArchiveSize <= 0 {
		t.Fatalf("результат создания: %+v", res)
	}
	if filepath.Ext(res.Path) != ".rbz" {
		t.Fatalf("архив должен получить расширение .rbz: %q", res.Path)
	}

	view, err := OpenArchiveView(res.Path)
	if err != nil {
		t.Fatalf("OpenArchiveView: %v", err)
	}
	if view.EntryCount != 2 || view.TotalSize != int64(len("alpha")+len("beta-data")) {
		t.Fatalf("содержимое архива: %+v", view)
	}
	rootCanon := pathutil.Clean(filepath.ToSlash(src))
	wantEntries := make(map[string]bool)
	for _, rel := range []string{"a.txt", "sub/b.txt"} {
		wantEntries[pathutil.Clean(pathutil.EntryPrefix(rootCanon)+"/"+rel)] = true
	}
	for _, e := range view.Entries {
		if !wantEntries[e.Entry] {
			t.Fatalf("неожиданная запись архива: %q", e.Entry)
		}
		if e.Compressed <= 0 || e.SHA256 == "" {
			t.Fatalf("неполные сведения о записи: %+v", e)
		}
	}

	dest := filepath.Join(base, "restored")
	var lastProgress ExtractProgress
	ex, err := ExtractArchive(ExtractParams{ArchivePath: res.Path, DestDir: dest}, func(p ExtractProgress) {
		lastProgress = p
	})
	if err != nil {
		t.Fatalf("ExtractArchive: %v", err)
	}
	if ex.Files != 2 || ex.Bytes != 14 || lastProgress.Done != lastProgress.Total {
		t.Fatalf("результат извлечения: %+v, прогресс: %+v", ex, lastProgress)
	}
	prefix := pathutil.EntryPrefix(rootCanon)
	if got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(prefix), "a.txt")); err != nil || string(got) != "alpha" {
		t.Fatalf("a.txt: %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(prefix), "sub", "b.txt")); err != nil || string(got) != "beta-data" {
		t.Fatalf("sub/b.txt: %q, %v", got, err)
	}
	fi, err := os.Stat(filepath.Join(dest, filepath.FromSlash(prefix), "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.ModTime().Unix() != mtime.Unix() {
		t.Fatalf("mtime извлечённого файла = %v, ожидалось %v", fi.ModTime(), mtime)
	}

	// Извлечение только одной записи.
	single := filepath.Join(base, "single")
	entryName := pathutil.Clean(prefix + "/sub/b.txt")
	ex2, err := ExtractArchive(ExtractParams{ArchivePath: res.Path, DestDir: single, Entries: []string{entryName}}, nil)
	if err != nil {
		t.Fatalf("ExtractArchive (одна запись): %v", err)
	}
	if ex2.Files != 1 {
		t.Fatalf("ожидался один файл, получено: %+v", ex2)
	}
	if _, err := os.Stat(filepath.Join(single, filepath.FromSlash(prefix), "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("невыбранный файл не должен извлекаться: %v", err)
	}
}

func TestOpenArchiveRejectsInvalidFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bad.rbz")
	if err := os.WriteFile(p, []byte("not an archive"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenArchiveView(p); err == nil {
		t.Fatal("ожидалась ошибка открытия повреждённого архива")
	}
}

func TestCreateArchiveEmptyFolder(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "empty")
	if err := os.MkdirAll(src, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateArchive(CreateParams{SourceDir: src, DestPath: filepath.Join(base, "x.rbz")}, nil); err == nil {
		t.Fatal("ожидалась ошибка для пустой папки")
	}
}
