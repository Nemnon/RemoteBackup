package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"remotebackup/internal/archive"
	"remotebackup/internal/manifest"
	"remotebackup/internal/pathutil"
)

// ArchiveEntry — файл внутри архива для отображения в списке.
type ArchiveEntry struct {
	Entry      string `json:"entry"`
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	Compressed int64  `json:"compressed"`
	MtimeNs    int64  `json:"mtime_ns"`
	SHA256     string `json:"sha256"`
}

// ArchiveView — содержимое открытого архива.
type ArchiveView struct {
	Path            string         `json:"path"`
	ArchiveSize     int64          `json:"archive_size"`
	EntryCount      int            `json:"entry_count"`
	TotalSize       int64          `json:"total_size"`
	TotalCompressed int64          `json:"total_compressed"`
	Entries         []ArchiveEntry `json:"entries"`
}

// OpenArchiveView читает заголовок и индекс архива v3.
func OpenArchiveView(path string) (*ArchiveView, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("не указан путь к архиву")
	}
	r, err := archive.Open(path)
	if err != nil {
		return nil, fmt.Errorf("открытие архива: %w", err)
	}
	defer r.Close()
	entries, err := r.ReadIndex()
	if err != nil {
		return nil, fmt.Errorf("чтение индекса архива: %w", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("сведения о файле архива: %w", err)
	}
	view := &ArchiveView{
		Path: path, ArchiveSize: fi.Size(), EntryCount: len(entries),
		Entries: make([]ArchiveEntry, 0, len(entries)),
	}
	for _, e := range entries {
		if !pathutil.SafeRelative(e.Entry) {
			return nil, fmt.Errorf("некорректный путь записи в архиве: %q", e.Entry)
		}
		view.Entries = append(view.Entries, ArchiveEntry{
			Entry: e.Entry, Path: e.Path, Size: e.Size, Compressed: e.Compressed,
			MtimeNs: e.MtimeNs, SHA256: e.SHA256,
		})
		view.TotalSize += e.Size
		view.TotalCompressed += e.Compressed
	}
	return view, nil
}

// ExtractParams — параметры извлечения. Пустой список Entries означает
// извлечь все файлы архива.
type ExtractParams struct {
	ArchivePath string   `json:"archive_path"`
	DestDir     string   `json:"dest_dir"`
	Entries     []string `json:"entries"`
}

// ExtractProgress — текущее состояние извлечения.
type ExtractProgress struct {
	File  string `json:"file"`
	Done  int64  `json:"done"`
	Total int64  `json:"total"`
	Files int    `json:"files"`
}

// ExtractResult — итог извлечения.
type ExtractResult struct {
	Dir   string `json:"dir"`
	Files int    `json:"files"`
	Bytes int64  `json:"bytes"`
}

type extractWriter struct {
	w      io.Writer
	h      hashWriter
	cur    int64
	total  int64
	files  int
	name   string
	last   time.Time
	report func(ExtractProgress)
}

type hashWriter interface {
	io.Writer
	Sum(b []byte) []byte
}

func (w *extractWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	if n > 0 {
		_, _ = w.h.Write(p[:n])
		w.cur += int64(n)
		if w.report != nil {
			if now := time.Now(); now.Sub(w.last) >= 100*time.Millisecond {
				w.last = now
				w.report(ExtractProgress{File: w.name, Done: w.cur, Total: w.total, Files: w.files})
			}
		}
	}
	return n, err
}

// ExtractArchive извлекает выбранные записи в папку DestDir, сохраняя
// вложенность и дату изменения. Содержимое каждого файла проверяется по
// размеру и SHA-256 до переименования во временный файл.
func ExtractArchive(p ExtractParams, onProgress func(ExtractProgress)) (ExtractResult, error) {
	var res ExtractResult
	if strings.TrimSpace(p.ArchivePath) == "" {
		return res, errors.New("не указан путь к архиву")
	}
	if strings.TrimSpace(p.DestDir) == "" {
		return res, errors.New("не указана папка для извлечения")
	}
	destDir, err := filepath.Abs(p.DestDir)
	if err != nil {
		return res, fmt.Errorf("папка для извлечения: %w", err)
	}
	r, err := archive.Open(p.ArchivePath)
	if err != nil {
		return res, fmt.Errorf("открытие архива: %w", err)
	}
	defer r.Close()
	entries, err := r.ReadIndex()
	if err != nil {
		return res, fmt.Errorf("чтение индекса архива: %w", err)
	}
	var wanted map[string]bool
	if len(p.Entries) > 0 {
		wanted = make(map[string]bool, len(p.Entries))
		for _, name := range p.Entries {
			wanted[name] = true
		}
	}
	var selected []manifest.Entry
	var total int64
	for _, e := range entries {
		if wanted != nil && !wanted[e.Entry] {
			continue
		}
		if !pathutil.SafeRelative(e.Entry) {
			return res, fmt.Errorf("некорректный путь записи в архиве: %q", e.Entry)
		}
		selected = append(selected, e)
		total += e.Size
	}
	if len(selected) == 0 {
		return res, errors.New("в архиве нет выбранных файлов")
	}
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return res, fmt.Errorf("создание папки %s: %w", destDir, err)
	}
	res.Dir = destDir
	for _, e := range selected {
		dest := filepath.Join(destDir, filepath.FromSlash(e.Entry))
		rel, rerr := filepath.Rel(destDir, dest)
		if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return res, fmt.Errorf("путь записи %q выходит за пределы папки извлечения", e.Entry)
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			return res, fmt.Errorf("создание папки для %s: %w", e.Entry, err)
		}
		if err := extractEntry(r, e, dest, total, &res, onProgress); err != nil {
			return res, err
		}
	}
	if onProgress != nil {
		onProgress(ExtractProgress{Done: total, Total: total, Files: res.Files})
	}
	res.Bytes = total
	return res, nil
}

func extractEntry(r *archive.Reader, e manifest.Entry, dest string, total int64, res *ExtractResult, onProgress func(ExtractProgress)) error {
	dir := filepath.Dir(dest)
	tmp, err := os.CreateTemp(dir, ".rbz-extract-*")
	if err != nil {
		return fmt.Errorf("создание временного файла для %s: %w", e.Entry, err)
	}
	tmpPath := tmp.Name()
	done := false
	defer func() {
		if !done {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	rc, err := r.OpenEntry(e.Offset, e.Compressed)
	if err != nil {
		return fmt.Errorf("открытие записи %s: %w", e.Entry, err)
	}
	h := sha256.New()
	w := &extractWriter{w: tmp, h: h, cur: res.Bytes, total: total, files: res.Files + 1, name: e.Entry, report: onProgress}
	n, cerr := io.Copy(w, rc)
	rc.Close()
	if cerr != nil {
		return fmt.Errorf("извлечение %s: %w", e.Entry, cerr)
	}
	if n != e.Size {
		return fmt.Errorf("размер извлечённого файла %s (%d) не совпадает с индексом (%d)", e.Entry, n, e.Size)
	}
	if e.SHA256 != "" {
		got := hex.EncodeToString(h.Sum(nil))
		if !strings.EqualFold(got, e.SHA256) {
			return fmt.Errorf("SHA-256 файла %s не совпадает с индексом", e.Entry)
		}
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("сохранение %s: %w", e.Entry, err)
	}
	if err := tmp.Chmod(0644); err != nil && !isWindows() {
		return fmt.Errorf("установка прав %s: %w", e.Entry, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("закрытие %s: %w", e.Entry, err)
	}
	if e.MtimeNs != 0 {
		t := time.Unix(0, e.MtimeNs)
		if err := os.Chtimes(tmpPath, t, t); err != nil {
			return fmt.Errorf("установка даты %s: %w", e.Entry, err)
		}
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		return fmt.Errorf("сохранение %s: %w", e.Entry, err)
	}
	done = true
	res.Files++
	res.Bytes += n
	return nil
}

// CreateParams — параметры создания архива из папки.
type CreateParams struct {
	SourceDir string `json:"source_dir"`
	DestPath  string `json:"dest_path"`
	Preset    string `json:"preset"`
}

// CreateProgress — текущее состояние создания архива.
type CreateProgress struct {
	Done    int64 `json:"done"`
	Total   int64 `json:"total"`
	Written int64 `json:"written"`
}

// CreateResult — итог создания архива.
type CreateResult struct {
	Path        string   `json:"path"`
	Files       int      `json:"files"`
	TotalSize   int64    `json:"total_size"`
	ArchiveSize int64    `json:"archive_size"`
	Warnings    []string `json:"warnings,omitempty"`
}

// CreateArchive создаёт архив v3 из всех файлов папки SourceDir. Путь к
// каждому файлу внутри архива строится так же, как в клиенте Remote Backup.
func CreateArchive(p CreateParams, onProgress func(CreateProgress)) (CreateResult, error) {
	var res CreateResult
	src := strings.TrimSpace(p.SourceDir)
	dst := strings.TrimSpace(p.DestPath)
	if src == "" {
		return res, errors.New("не указана папка для архивации")
	}
	if dst == "" {
		return res, errors.New("не указан путь для сохранения архива")
	}
	preset := p.Preset
	if preset == "" {
		preset = archive.DefaultPreset
	}
	if !archive.ValidPreset(preset) {
		return res, fmt.Errorf("некорректный пресет сжатия %q", preset)
	}
	absSrc, err := filepath.Abs(src)
	if err != nil {
		return res, fmt.Errorf("папка для архивации: %w", err)
	}
	fi, err := os.Stat(absSrc)
	if err != nil {
		return res, fmt.Errorf("папка для архивации: %w", err)
	}
	if !fi.IsDir() {
		return res, fmt.Errorf("%s не является папкой", absSrc)
	}
	if !strings.HasSuffix(strings.ToLower(dst), ".rbz") {
		dst += ".rbz"
	}
	absDst, err := filepath.Abs(dst)
	if err != nil {
		return res, fmt.Errorf("путь архива: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absDst), 0755); err != nil {
		return res, fmt.Errorf("создание папки для архива: %w", err)
	}
	rootCanon := pathutil.Clean(filepath.ToSlash(absSrc))
	prefix := pathutil.EntryPrefix(rootCanon)
	var sources []archive.Source
	var warnings []string
	walkErr := filepath.WalkDir(absSrc, func(native string, d fs.DirEntry, werr error) error {
		if werr != nil {
			warnings = append(warnings, fmt.Sprintf("нет доступа к %s: %v", filepath.ToSlash(native), werr))
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			warnings = append(warnings, "пропуск символической ссылки: "+filepath.ToSlash(native))
			return nil
		}
		if !d.Type().IsRegular() {
			warnings = append(warnings, "пропуск нерегулярного файла: "+filepath.ToSlash(native))
			return nil
		}
		if sameNativePath(native, absDst) {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			warnings = append(warnings, fmt.Sprintf("не удалось получить сведения о %s: %v", filepath.ToSlash(native), ierr))
			return nil
		}
		rel, rerr := filepath.Rel(absSrc, native)
		if rerr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		sum, herr := sha256File(native)
		if herr != nil {
			warnings = append(warnings, fmt.Sprintf("не удалось прочитать %s: %v", filepath.ToSlash(native), herr))
			return nil
		}
		sources = append(sources, archive.Source{
			FSPath: native,
			Entry: manifest.Entry{
				Path:    pathutil.Join(rootCanon, relSlash),
				Entry:   pathutil.Clean(prefix + "/" + relSlash),
				Size:    info.Size(),
				MtimeNs: info.ModTime().UnixNano(),
				SHA256:  sum,
				Mode:    uint32(info.Mode().Perm()),
			},
		})
		return nil
	})
	if walkErr != nil {
		return res, fmt.Errorf("обход папки: %w", walkErr)
	}
	if len(sources) == 0 {
		return res, errors.New("в выбранной папке нет файлов")
	}
	sort.Slice(sources, func(i, j int) bool {
		return sources[i].Entry.Path < sources[j].Entry.Path
	})
	var totalSize int64
	for i := range sources {
		totalSize += sources[i].Entry.Size
	}
	wres, werr := archive.WriteFile(context.Background(), absDst, sources, archive.WriteOptions{
		Preset:  preset,
		Workers: archive.DefaultWorkers,
	}, func(pr archive.Progress) {
		if onProgress != nil {
			onProgress(CreateProgress{Done: pr.Done, Total: pr.Total, Written: pr.Written})
		}
	})
	warnings = append(warnings, wres.Warnings...)
	if werr != nil {
		_ = os.Remove(absDst)
		return res, fmt.Errorf("создание архива: %w", werr)
	}
	return CreateResult{
		Path:        absDst,
		Files:       len(wres.Entries),
		TotalSize:   totalSize,
		ArchiveSize: wres.Size,
		Warnings:    warnings,
	}, nil
}

func sameNativePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if isWindows() {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
