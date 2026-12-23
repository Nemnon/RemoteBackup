package client

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"

	"remotebackup/internal/archive"
	"remotebackup/internal/pathutil"
	"remotebackup/internal/protocol"
)

func TestCreateArchiveCyrillicNames(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "work")
	if err := os.MkdirAll(filepath.Join(work, "runs", "r-test"), 0755); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "Исходники")
	sub := filepath.Join(root, "Документы")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	content := []byte("test-content")
	if err := os.WriteFile(filepath.Join(sub, "Отчёт.txt"), content, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ascii.txt"), content, 0644); err != nil {
		t.Fatal(err)
	}

	rootCanon := pathutil.Clean(filepath.ToSlash(root))
	relCyr := "Документы/Отчёт.txt"
	relAscii := "ascii.txt"
	candidates := []*scannedFile{
		{RootIndex: 0, Root: rootCanon, Rel: relCyr, Path: pathutil.Join(rootCanon, relCyr), Size: int64(len(content)), Hash: "hash1"},
		{RootIndex: 0, Root: rootCanon, Rel: relAscii, Path: pathutil.Join(rootCanon, relAscii), Size: int64(len(content)), Hash: "hash2"},
	}
	p := protocol.StartRunParams{
		RunID: "r-test", JobID: "j-test", ArchiveID: "a-test", Type: protocol.ArchiveFull,
		Folders: []string{rootCanon}, Preset: archive.PresetFast,
	}
	a := &Agent{
		cfg: Config{WorkDir: work, Log: log.New(io.Discard, "", 0)},
		ctx: context.Background(),
	}
	a.run = &runState{
		RunID: "r-test", JobID: "j-test", ArchiveID: "a-test",
		Type: protocol.ArchiveFull, Phase: protocol.PhaseArchiving,
	}
	archivePath := filepath.Join(work, "runs", "r-test", "a-test.rbz")
	entries, warnings, size, err := a.createArchive(context.Background(), "r-test", p, archivePath, candidates, isWindows())
	if err != nil {
		t.Fatalf("createArchive: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("неожиданные предупреждения: %v", warnings)
	}
	if size <= 0 {
		t.Fatalf("размер архива %d", size)
	}
	if len(entries) != len(candidates) {
		t.Fatalf("записей в манифесте %d, ожидалось %d: %+v", len(entries), len(candidates), entries)
	}
	got := map[string]string{}
	for _, e := range entries {
		got[e.Path] = e.SHA256
		if e.Entry == "" || e.Offset < archive.HeaderSize || e.Compressed <= 0 {
			t.Fatalf("некорректная запись манифеста: %+v", e)
		}
	}
	if got[pathutil.Join(rootCanon, relCyr)] != "hash1" || got[pathutil.Join(rootCanon, relAscii)] != "hash2" {
		t.Fatalf("неверные записи манифеста: %+v", entries)
	}
	ar, err := archive.Open(archivePath)
	if err != nil {
		t.Fatalf("архив не открывается: %v", err)
	}
	defer ar.Close()
	index, err := ar.ReadIndex()
	if err != nil {
		t.Fatalf("индекс архива: %v", err)
	}
	if len(index) != len(entries) {
		t.Fatalf("индекс: %d записей, манифест: %d", len(index), len(entries))
	}
	for _, e := range index {
		data, err := ar.ExtractEntryBytes(e)
		if err != nil || string(data) != string(content) {
			t.Fatalf("извлечение %s: %q, %v", e.Entry, data, err)
		}
	}
	a.mu.Lock()
	prog := a.run.Progress
	a.mu.Unlock()
	if prog.BytesArchived != size {
		t.Fatalf("bytes_archived=%d, ожидалось %d", prog.BytesArchived, size)
	}
	if prog.ArchivePercent != 100 {
		t.Fatalf("archive_percent=%d, ожидалось 100", prog.ArchivePercent)
	}
}
