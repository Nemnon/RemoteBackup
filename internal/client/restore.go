package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"remotebackup/internal/pathutil"
	"remotebackup/internal/protocol"
)

// restoreName формирует имя восстанавливаемого файла или папки: дата версии
// добавляется в начало имени; при совпадении имени в папке назначения после
// даты добавляется порядковый номер (2, 3, ...).
func restoreName(mtimeNs int64, base string, n int) string {
	date := time.Unix(0, mtimeNs).Local().Format("2006-01-02")
	if n <= 1 {
		return date + "_" + base
	}
	return date + "_" + strconv.Itoa(n) + "_" + base
}

// downloadRestoreEntry скачивает содержимое версии с сервера, проверяя размер
// и SHA-256.
func (a *Agent) downloadRestoreEntry(ctx context.Context, url string, size int64, sha string, w io.Writer) error {
	req, err := a.client.newRequest(ctx, http.MethodGet, a.client.baseURL+url, nil, -1)
	if err != nil {
		return err
	}
	resp, err := a.client.httpComplete.Do(req)
	if err != nil {
		return fmt.Errorf("загрузка файла с сервера: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		ue := readUploadError(resp)
		return fmt.Errorf("сервер не выдал файл для восстановления: %s", ue.Error)
	}
	h := sha256.New()
	written, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(resp.Body, size+1))
	if err != nil {
		return fmt.Errorf("загрузка файла с сервера: %w", err)
	}
	if written != size {
		return fmt.Errorf("размер загруженного файла %d не совпадает с ожидаемым %d", written, size)
	}
	if sha != "" {
		got := hex.EncodeToString(h.Sum(nil))
		if !strings.EqualFold(got, sha) {
			return fmt.Errorf("SHA-256 загруженного файла не совпадает (получено %s, ожидалось %s)", got, sha)
		}
	}
	return nil
}

// setRestoreMtime выставляет восстановленному файлу или папке исходные дату и
// время изменения. Нулевое значение означает, что дата неизвестна.
func setRestoreMtime(native string, mtimeNs int64) error {
	if mtimeNs == 0 {
		return nil
	}
	t := time.Unix(0, mtimeNs)
	return os.Chtimes(native, t, t)
}

// restoreFile восстанавливает версию файла на клиент в исходную папку под
// новым именем. Отсутствующая папка назначения создаётся.
func (a *Agent) restoreFile(ctx context.Context, p protocol.RestoreFileParams) (protocol.RestoreFileResult, error) {
	var res protocol.RestoreFileResult
	if p.VersionID <= 0 {
		return res, errors.New("restore_file: не указан идентификатор версии")
	}
	if p.Path == "" {
		return res, errors.New("restore_file: не указан путь файла")
	}
	if p.Size < 0 {
		return res, fmt.Errorf("restore_file: некорректный размер файла %d", p.Size)
	}
	if !strings.HasPrefix(p.URL, "/") || strings.HasPrefix(p.URL, "//") {
		return res, fmt.Errorf("restore_file: некорректный адрес файла %q", p.URL)
	}
	canon := pathutil.Clean(p.Path)
	if !a.withinRoots(canon) {
		return res, fmt.Errorf("restore_file: путь %q вне разрешённых корней", p.Path)
	}
	parent := pathutil.Parent(canon)
	base := pathutil.Base(canon)
	if parent == "" || base == "" || base == canon {
		return res, fmt.Errorf("restore_file: некорректный путь файла %q", p.Path)
	}
	nativeDir := filepath.FromSlash(parent)

	a.restoreMu.Lock()
	defer a.restoreMu.Unlock()

	fi, err := os.Stat(nativeDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return res, fmt.Errorf("проверка папки назначения %s: %w", parent, err)
	}
	if err == nil && !fi.IsDir() {
		return protocol.RestoreFileResult{
			Restored: false,
			Warning:  "папка назначения не является каталогом: " + parent,
		}, nil
	}
	if err := os.MkdirAll(nativeDir, 0755); err != nil {
		return res, fmt.Errorf("создание папки назначения %s: %w", parent, err)
	}

	tmp, err := os.CreateTemp(nativeDir, ".remote-backup-restore-*")
	if err != nil {
		return res, fmt.Errorf("создание временного файла в %s: %w", parent, err)
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	if err := a.downloadRestoreEntry(ctx, p.URL, p.Size, p.SHA256, tmp); err != nil {
		return res, err
	}
	if err := tmp.Sync(); err != nil {
		return res, fmt.Errorf("сохранение файла в %s: %w", parent, err)
	}
	if err := tmp.Chmod(0644); err != nil && !isWindows() {
		return res, fmt.Errorf("установка прав файла в %s: %w", parent, err)
	}
	if err := tmp.Close(); err != nil {
		return res, fmt.Errorf("закрытие файла в %s: %w", parent, err)
	}
	if err := setRestoreMtime(tmpPath, p.MtimeNs); err != nil {
		return res, fmt.Errorf("установка даты файла в %s: %w", parent, err)
	}

	for n := 1; n <= 100000; n++ {
		name := restoreName(p.MtimeNs, base, n)
		finalCanon := pathutil.Join(parent, name)
		finalNative := filepath.Join(nativeDir, name)
		// Занимаем имя эксклюзивно, чтобы не перезаписать появившийся файл.
		f, err := os.OpenFile(finalNative, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return res, fmt.Errorf("создание файла %s: %w", finalCanon, err)
		}
		_ = f.Close()
		if err := os.Rename(tmpPath, finalNative); err != nil {
			_ = os.Remove(finalNative)
			return res, fmt.Errorf("сохранение файла %s: %w", finalCanon, err)
		}
		committed = true
		return protocol.RestoreFileResult{Restored: true, Path: finalCanon, Name: name}, nil
	}
	return res, errors.New("restore_file: не удалось подобрать уникальное имя файла")
}

// writeRestoreFile скачивает один файл папки во временный файл рядом с
// целевым и переименовывает его, чтобы не оставить частично записанный файл.
func (a *Agent) writeRestoreFile(ctx context.Context, destNative, destCanon string, f protocol.RestoreFolderFile) error {
	dir := filepath.Dir(destNative)
	tmp, err := os.CreateTemp(dir, ".remote-backup-restore-*")
	if err != nil {
		return fmt.Errorf("создание временного файла для %s: %w", destCanon, err)
	}
	tmpPath := tmp.Name()
	done := false
	defer func() {
		if !done {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if err := a.downloadRestoreEntry(ctx, f.URL, f.Size, f.SHA256, tmp); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("сохранение файла %s: %w", destCanon, err)
	}
	if err := tmp.Chmod(0644); err != nil && !isWindows() {
		return fmt.Errorf("установка прав файла %s: %w", destCanon, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("закрытие файла %s: %w", destCanon, err)
	}
	if err := setRestoreMtime(tmpPath, f.MtimeNs); err != nil {
		return fmt.Errorf("установка даты файла %s: %w", destCanon, err)
	}
	if err := os.Rename(tmpPath, destNative); err != nil {
		return fmt.Errorf("сохранение файла %s: %w", destCanon, err)
	}
	done = true
	return nil
}

// restoreFolder восстанавливает папку на клиент рядом с исходной: создаёт
// новую папку с датой в начале имени (при совпадении — с числовым суффиксом)
// и скачивает в неё файлы с сохранением вложенности. Отсутствующая исходная
// родительская папка создаётся.
func (a *Agent) restoreFolder(ctx context.Context, p protocol.RestoreFolderParams) (protocol.RestoreFolderResult, error) {
	var res protocol.RestoreFolderResult
	if p.Path == "" {
		return res, errors.New("restore_folder: не указан путь папки")
	}
	if len(p.Files) == 0 {
		return res, errors.New("restore_folder: нет файлов для восстановления")
	}
	canon := pathutil.Clean(p.Path)
	if !a.withinRoots(canon) {
		return res, fmt.Errorf("restore_folder: путь %q вне разрешённых корней", p.Path)
	}
	parent := pathutil.Parent(canon)
	base := pathutil.Base(canon)
	if parent == "" || base == "" || base == canon {
		return res, fmt.Errorf("restore_folder: некорректный путь папки %q", p.Path)
	}
	type folderItem struct {
		file protocol.RestoreFolderFile
		rel  string
	}
	items := make([]folderItem, 0, len(p.Files))
	seen := make(map[string]bool, len(p.Files))
	for _, f := range p.Files {
		if f.Size < 0 {
			return res, fmt.Errorf("restore_folder: некорректный размер файла %d", f.Size)
		}
		if !strings.HasPrefix(f.URL, "/") || strings.HasPrefix(f.URL, "//") {
			return res, fmt.Errorf("restore_folder: некорректный адрес файла %q", f.URL)
		}
		rel := strings.ReplaceAll(f.RelPath, "\\", "/")
		if !pathutil.SafeRelative(rel) {
			return res, fmt.Errorf("restore_folder: некорректный путь файла %q", f.RelPath)
		}
		key := rel
		if isWindows() {
			key = strings.ToLower(key)
		}
		if seen[key] {
			return res, fmt.Errorf("restore_folder: повторяющийся путь файла %q", rel)
		}
		seen[key] = true
		items = append(items, folderItem{file: f, rel: rel})
	}
	nativeDir := filepath.FromSlash(parent)

	a.restoreMu.Lock()
	defer a.restoreMu.Unlock()

	fi, err := os.Stat(nativeDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return res, fmt.Errorf("проверка папки назначения %s: %w", parent, err)
	}
	if err == nil && !fi.IsDir() {
		return protocol.RestoreFolderResult{
			Restored: false,
			Warning:  "папка назначения не является каталогом: " + parent,
		}, nil
	}
	if err := os.MkdirAll(nativeDir, 0755); err != nil {
		return res, fmt.Errorf("создание папки назначения %s: %w", parent, err)
	}

	var folderName, folderCanon, folderNative string
	for n := 1; n <= 100000; n++ {
		name := restoreName(p.MtimeNs, base, n)
		candidateCanon := pathutil.Join(parent, name)
		candidateNative := filepath.Join(nativeDir, name)
		err := os.Mkdir(candidateNative, 0755)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return res, fmt.Errorf("создание папки %s: %w", candidateCanon, err)
		}
		folderName, folderCanon, folderNative = name, candidateCanon, candidateNative
		break
	}
	if folderNative == "" {
		return res, errors.New("restore_folder: не удалось подобрать уникальное имя папки")
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(folderNative)
		}
	}()

	var total int64
	for _, it := range items {
		destCanon := pathutil.Join(folderCanon, it.rel)
		destNative := filepath.Join(folderNative, filepath.FromSlash(it.rel))
		relCheck, rerr := filepath.Rel(folderNative, destNative)
		if rerr != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
			return res, fmt.Errorf("restore_folder: путь %q вне восстанавливаемой папки", it.rel)
		}
		if err := os.MkdirAll(filepath.Dir(destNative), 0755); err != nil {
			return res, fmt.Errorf("создание папки для %s: %w", destCanon, err)
		}
		if err := a.writeRestoreFile(ctx, destNative, destCanon, it.file); err != nil {
			return res, err
		}
		total += it.file.Size
	}
	if err := setRestoreMtime(folderNative, p.MtimeNs); err != nil {
		return res, fmt.Errorf("установка даты папки %s: %w", folderCanon, err)
	}
	committed = true
	return protocol.RestoreFolderResult{
		Restored: true,
		Path:     folderCanon,
		Name:     folderName,
		Files:    len(items),
		Bytes:    total,
	}, nil
}
