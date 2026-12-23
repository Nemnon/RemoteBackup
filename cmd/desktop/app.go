package main

import (
	"path/filepath"
	"strings"
)

// App — сервис настольного приложения. Методы вызываются из интерфейса.
type App struct{}

// ChooseArchive открывает диалог выбора архива.
func (a *App) ChooseArchive() (string, error) {
	path, err := wailsApp.Dialog.OpenFile().
		SetTitle("Открыть архив").
		CanChooseFiles(true).
		CanChooseDirectories(false).
		AddFilter("Архивы Remote Backup (*.rbz)", "*.rbz").
		AddFilter("Все файлы (*.*)", "*.*").
		PromptForSingleSelection()
	if err != nil {
		return "", err
	}
	return path, nil
}

// ChooseExtractDir открывает диалог выбора папки для извлечения.
func (a *App) ChooseExtractDir() (string, error) {
	dir, err := wailsApp.Dialog.OpenFile().
		SetTitle("Извлечь в папку").
		CanChooseFiles(false).
		CanChooseDirectories(true).
		CanCreateDirectories(true).
		PromptForSingleSelection()
	if err != nil {
		return "", err
	}
	return dir, nil
}

// ChooseSourceDir открывает диалог выбора папки для создания архива.
func (a *App) ChooseSourceDir() (string, error) {
	dir, err := wailsApp.Dialog.OpenFile().
		SetTitle("Выберите папку для архивации").
		CanChooseFiles(false).
		CanChooseDirectories(true).
		PromptForSingleSelection()
	if err != nil {
		return "", err
	}
	return dir, nil
}

// ChooseSavePath открывает диалог сохранения архива. defaultName — имя файла
// без пути, которое предлагается по умолчанию.
func (a *App) ChooseSavePath(defaultName string) (string, error) {
	name := strings.TrimSpace(defaultName)
	if name == "" {
		name = "archive.rbz"
	}
	if !strings.HasSuffix(strings.ToLower(name), ".rbz") {
		name += ".rbz"
	}
	path, err := wailsApp.Dialog.SaveFile().
		SetFilename(name).
		AddFilter("Архивы Remote Backup (*.rbz)", "*.rbz").
		PromptForSingleSelection()
	if err != nil {
		return "", err
	}
	return path, nil
}

// OpenArchive читает содержимое архива.
func (a *App) OpenArchive(path string) (*ArchiveView, error) {
	return OpenArchiveView(path)
}

// ListDir читает папку файловой системы для обозревателя.
func (a *App) ListDir(path string) (*FSListing, error) {
	return ListDir(path)
}

// HomeDir возвращает начальную папку обозревателя.
func (a *App) HomeDir() (string, error) {
	return HomeDir()
}

// Extract извлекает файлы архива в выбранную папку.
func (a *App) Extract(p ExtractParams) (*ExtractResult, error) {
	res, err := ExtractArchive(p, func(pr ExtractProgress) {
		wailsApp.Event.Emit("extract-progress", pr)
	})
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// Create создаёт архив из выбранной папки.
func (a *App) Create(p CreateParams) (*CreateResult, error) {
	if p.DestPath != "" && !strings.HasSuffix(strings.ToLower(p.DestPath), ".rbz") {
		p.DestPath += ".rbz"
	}
	res, err := CreateArchive(p, func(pr CreateProgress) {
		wailsApp.Event.Emit("create-progress", pr)
	})
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// DefaultArchiveName предлагает имя архива по выбранной папке.
func (a *App) DefaultArchiveName(sourceDir string) string {
	base := filepath.Base(filepath.Clean(sourceDir))
	if base == "" || base == "." || base == string(filepath.Separator) {
		base = "archive"
	}
	return base + ".rbz"
}
