//go:build !windows

package client

import (
	"fmt"
	"os"
	"syscall"
)

// fileSig возвращает inode, устройство, время изменения метаданных (ctime) и
// права доступа в Unix-подобных системах. Перезапись содержимого обновляет
// ctime, даже если mtime восстановлен, поэтому изменение обнаруживается при
// обходе метаданных без повторного чтения каждого файла.
func fileSig(info os.FileInfo) (ctimeNs int64, fileID string, mode uint32) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		ctimeNs = st.Ctim.Nano()
		fileID = fmt.Sprintf("%d:%d", uint64(st.Dev), uint64(st.Ino))
		return ctimeNs, fileID, uint32(st.Mode)
	}
	return 0, "", uint32(info.Mode().Perm())
}
