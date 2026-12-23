package archive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"remotebackup/internal/manifest"
)

func testSource(t *testing.T, dir, rel string, data []byte) Source {
	t.Helper()
	fsPath := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(fsPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fsPath, data, 0644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return Source{
		FSPath: fsPath,
		Entry: manifest.Entry{
			Path:    "C:/data/" + rel,
			Entry:   "C_/data/" + rel,
			Size:    int64(len(data)),
			MtimeNs: 1700000000000000000,
			SHA256:  hex.EncodeToString(sum[:]),
			Mode:    0644,
		},
	}
}

func TestWriteReadExtractRoundTrip(t *testing.T) {
	dir := t.TempDir()
	large := bytes.Repeat([]byte("0123456789abcdef строка для проверки блочного сжатия\n"), 5000)
	sources := []Source{
		testSource(t, dir, "empty.txt", nil),
		testSource(t, dir, "small.txt", []byte("привет мир")),
		testSource(t, dir, "sub/большой.bin", large),
	}
	archivePath := filepath.Join(dir, "a.rbz")
	var last Progress
	res, err := WriteFile(context.Background(), archivePath, sources, WriteOptions{
		Preset: PresetFast, Workers: 2, BlockSize: 32 * 1024,
	}, func(p Progress) { last = p })
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if len(res.Entries) != len(sources) {
		t.Fatalf("записей %d, ожидалось %d", len(res.Entries), len(sources))
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("неожиданные предупреждения: %v", res.Warnings)
	}
	if last.Total <= 0 || last.Done != last.Total {
		t.Fatalf("прогресс не завершён: %+v", last)
	}
	fi, err := os.Stat(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	if res.Size != fi.Size() {
		t.Fatalf("размер из результата %d != размер файла %d", res.Size, fi.Size())
	}

	ar, err := Open(archivePath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer ar.Close()
	hdr := ar.Header()
	if hdr.EntryCount != uint64(len(sources)) {
		t.Fatalf("EntryCount=%d", hdr.EntryCount)
	}
	entries, err := ar.ReadIndex()
	if err != nil {
		t.Fatalf("ReadIndex: %v", err)
	}
	if len(entries) != len(res.Entries) {
		t.Fatalf("индекс: %d записей", len(entries))
	}
	for i, e := range entries {
		want := res.Entries[i]
		if e.Path != want.Path || e.Entry != want.Entry || e.Size != want.Size || e.Offset != want.Offset || e.Compressed != want.Compressed {
			t.Fatalf("запись %d: получено %+v, ожидалось %+v", i, e, want)
		}
		if e.Offset < HeaderSize || e.Compressed <= 0 {
			t.Fatalf("некорректный диапазон: %+v", e)
		}
		got, err := ar.ExtractEntryBytes(e)
		if err != nil {
			t.Fatalf("извлечение %s: %v", e.Entry, err)
		}
		wantData, err := os.ReadFile(sources[i].FSPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, wantData) {
			pos := -1
			for j := 0; j < len(got) && j < len(wantData); j++ {
				if got[j] != wantData[j] {
					pos = j
					break
				}
			}
			t.Fatalf("содержимое %s не совпало (получено %d байт, ожидалось %d, первое отличие %d; got=%x want=%x; entry=%+v)", e.Entry, len(got), len(wantData), pos, got[:min(32, len(got))], wantData[:min(32, len(wantData))], e)
		}
	}
	// Большой файл должен состоять из нескольких независимых кадров.
	if entries[2].Compressed >= entries[2].Size {
		t.Logf("примечание: большой файл не уменьшился (%d -> %d)", entries[2].Size, entries[2].Compressed)
	}
	if entries[2].Size <= 32*1024 {
		t.Fatal("тестовый файл должен превышать размер блока")
	}
}

func TestExtractIndependentEntry(t *testing.T) {
	dir := t.TempDir()
	a := testSource(t, dir, "a.txt", bytes.Repeat([]byte("AAAA"), 10000))
	b := testSource(t, dir, "b.txt", bytes.Repeat([]byte("BBBB"), 10000))
	archivePath := filepath.Join(dir, "a.rbz")
	res, err := WriteFile(context.Background(), archivePath, []Source{a, b}, WriteOptions{Preset: PresetFast, Workers: 2, BlockSize: 4096}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Повреждаем данные первого файла: второй должен извлекаться по своему диапазону.
	f, err := os.OpenFile(archivePath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{0, 0, 0, 0}, res.Entries[0].Offset+4); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	ar, err := Open(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer ar.Close()
	if _, err := ar.ExtractEntryBytes(res.Entries[0]); err == nil {
		t.Fatal("повреждённая запись неожиданно распаковалась")
	}
	got, err := ar.ExtractEntryBytes(res.Entries[1])
	if err != nil {
		t.Fatalf("независимая запись не извлеклась: %v", err)
	}
	if !bytes.Equal(got, bytes.Repeat([]byte("BBBB"), 10000)) {
		t.Fatal("содержимое независимой записи не совпало")
	}
}

func TestWriteSkipsUnreadable(t *testing.T) {
	dir := t.TempDir()
	good := testSource(t, dir, "good.txt", []byte("ok"))
	bad := testSource(t, dir, "bad.txt", []byte("будет удалён"))
	if err := os.Remove(bad.FSPath); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(dir, "a.rbz")
	res, err := WriteFile(context.Background(), archivePath, []Source{good, bad}, WriteOptions{Preset: PresetFast, Workers: 2}, nil)
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if len(res.Entries) != 1 || res.Entries[0].Path != good.Entry.Path {
		t.Fatalf("записи: %+v", res.Entries)
	}
	if len(res.Warnings) != 1 {
		t.Fatalf("предупреждения: %v", res.Warnings)
	}
	ar, err := Open(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer ar.Close()
	entries, err := ar.ReadIndex()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("индекс: %+v", entries)
	}
	got, err := ar.ExtractEntryBytes(entries[0])
	if err != nil || string(got) != "ok" {
		t.Fatalf("извлечение: %q, %v", got, err)
	}
}

func TestOpenRejectsInvalid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.rbz")
	if err := os.WriteFile(path, []byte("not an archive"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("Open принял произвольные байты")
	}

	src := testSource(t, dir, "a.txt", []byte("data"))
	good := filepath.Join(dir, "good.rbz")
	if _, err := WriteFile(context.Background(), good, []Source{src}, WriteOptions{Preset: PresetFast, Workers: 1}, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(good)
	if err != nil {
		t.Fatal(err)
	}
	// Неверная версия.
	badVer := append([]byte(nil), data...)
	badVer[8] = 2
	if err := os.WriteFile(path, badVer, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("Open принял неподдерживаемую версию")
	}
	// Обрезанный файл.
	if err := os.WriteFile(path, data[:len(data)-5], 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("Open принял обрезанный архив")
	}
	// Повреждённый индекс.
	badIdx := append([]byte(nil), data...)
	for i := len(badIdx) - 20; i < len(badIdx)-10; i++ {
		badIdx[i] ^= 0xff
	}
	if err := os.WriteFile(path, badIdx, 0644); err != nil {
		t.Fatal(err)
	}
	ar, err := Open(path)
	if err == nil {
		_, err = ar.ReadIndex()
		ar.Close()
	}
	if err == nil {
		t.Fatal("повреждённый индекс не обнаружен")
	}
}

func TestPresets(t *testing.T) {
	dir := t.TempDir()
	data := bytes.Repeat([]byte("строка 1234567890 для проверки пресетов сжатия\n"), 20000)
	src := testSource(t, dir, "sample.txt", data)
	var sizes = map[string]int64{}
	for _, preset := range []string{PresetFast, PresetBalanced, PresetMax} {
		path := filepath.Join(dir, preset+".rbz")
		res, err := WriteFile(context.Background(), path, []Source{src}, WriteOptions{Preset: preset, Workers: 1}, nil)
		if err != nil {
			t.Fatalf("пресет %s: %v", preset, err)
		}
		sizes[preset] = res.Entries[0].Compressed
		ar, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		entries, err := ar.ReadIndex()
		if err != nil {
			t.Fatal(err)
		}
		got, err := ar.ExtractEntryBytes(entries[0])
		ar.Close()
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("пресет %s: извлечение не совпало: %v", preset, err)
		}
	}
	if sizes[PresetMax] > sizes[PresetFast] {
		t.Fatalf("максимальный пресет сжал хуже быстрого: fast=%d max=%d", sizes[PresetFast], sizes[PresetMax])
	}
	if _, err := WriteFile(context.Background(), filepath.Join(dir, "x.rbz"), []Source{src}, WriteOptions{Preset: "unknown"}, nil); err == nil {
		t.Fatal("неизвестный пресет принят")
	}
}
