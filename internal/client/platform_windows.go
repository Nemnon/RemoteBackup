//go:build windows

package client

import (
	"os"
	"syscall"
)

// fileSig возвращает метаданные платформы, которые проверяются дополнительно к
// размеру и времени изменения. В Windows в качестве слабого признака изменения
// используется время создания; ctime NTFS и идентификаторы файлов недоступны
// через стандартную библиотеку, поэтому существует параметр задания
// DeepVerifyEvery.
func fileSig(info os.FileInfo) (ctimeNs int64, fileID string, mode uint32) {
	if d, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
		ctimeNs = d.CreationTime.Nanoseconds()
	}
	return ctimeNs, "", uint32(info.Mode().Perm())
}
