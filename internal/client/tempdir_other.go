//go:build !windows && !linux

package client

// autoArchiveTempBase для прочих платформ не выбирает диск автоматически:
// используется рабочий каталог клиента.
func autoArchiveTempBase() string { return "" }
