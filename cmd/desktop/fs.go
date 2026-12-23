package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"remotebackup/internal/archive"
)

// FSEntry — элемент файловой системы компьютера для обозревателя.
type FSEntry struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	IsDir     bool   `json:"is_dir"`
	Size      int64  `json:"size"`
	MtimeNs   int64  `json:"mtime_ns"`
	IsArchive bool   `json:"is_archive"`
}

// FSListing — содержимое папки файловой системы.
type FSListing struct {
	Path    string    `json:"path"`
	Parent  string    `json:"parent"`
	Entries []FSEntry `json:"entries"`
}

// HomeDir возвращает папку, где лежит исполняемый файл программы; если её
// определить не удалось — домашнюю папку пользователя, затем корень диска.
func HomeDir() (string, error) {
	if exe, err := os.Executable(); err == nil && exe != "" {
		dir := filepath.Dir(exe)
		if fi, serr := os.Stat(dir); serr == nil && fi.IsDir() {
			return filepath.Clean(dir), nil
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if fi, serr := os.Stat(home); serr == nil && fi.IsDir() {
			return filepath.Clean(home), nil
		}
	}
	if isWindows() {
		if drive := os.Getenv("SystemDrive"); drive != "" {
			return drive + `\`, nil
		}
		return `C:\`, nil
	}
	return "/", nil
}

// ListDir читает папку файловой системы. Пустой path возвращает список
// дисков (в Windows) или корень "/".
func ListDir(path string) (*FSListing, error) {
	if strings.TrimSpace(path) == "" {
		return listRoots()
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("путь %s: %w", path, err)
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("открытие папки %s: %w", abs, err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%s не является папкой", abs)
	}
	dirEntries, err := os.ReadDir(abs)
	if err != nil {
		return nil, fmt.Errorf("чтение папки %s: %w", abs, err)
	}
	listing := &FSListing{Path: abs, Entries: make([]FSEntry, 0, len(dirEntries))}
	parent := filepath.Dir(abs)
	if parent != abs {
		listing.Parent = parent
	}
	for _, de := range dirEntries {
		info, ierr := de.Info()
		if ierr != nil {
			continue
		}
		name := de.Name()
		full := filepath.Join(abs, name)
		entry := FSEntry{Name: name, Path: full, IsDir: info.IsDir(), Size: info.Size(), MtimeNs: info.ModTime().UnixNano()}
		if !entry.IsDir && info.Mode().IsRegular() {
			entry.IsArchive = looksLikeArchive(full, name)
		}
		listing.Entries = append(listing.Entries, entry)
	}
	sort.Slice(listing.Entries, func(i, j int) bool {
		a, b := listing.Entries[i], listing.Entries[j]
		if a.IsDir != b.IsDir {
			return a.IsDir
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
	return listing, nil
}

func listRoots() (*FSListing, error) {
	listing := &FSListing{Entries: []FSEntry{}}
	if isWindows() {
		for c := byte('A'); c <= byte('Z'); c++ {
			root := string(c) + `:\`
			fi, err := os.Stat(root)
			if err != nil || !fi.IsDir() {
				continue
			}
			listing.Entries = append(listing.Entries, FSEntry{
				Name: root, Path: root, IsDir: true, MtimeNs: fi.ModTime().UnixNano(),
			})
		}
		if len(listing.Entries) == 0 {
			return nil, errors.New("диски не найдены")
		}
		return listing, nil
	}
	fi, err := os.Stat("/")
	if err != nil {
		return nil, err
	}
	listing.Path = "/"
	listing.Entries = append(listing.Entries, FSEntry{Name: "/", Path: "/", IsDir: true, MtimeNs: fi.ModTime().UnixNano()})
	return listing, nil
}

// looksLikeArchive определяет архив Remote Backup: сначала по расширению
// .rbz, затем по сигнатуре заголовка файла (RBACKUP3).
func looksLikeArchive(path, name string) bool {
	if strings.EqualFold(filepath.Ext(name), ".rbz") {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var b [len(archive.Magic)]byte
	if _, err := io.ReadFull(f, b[:]); err != nil {
		return false
	}
	return string(b[:]) == archive.Magic
}
