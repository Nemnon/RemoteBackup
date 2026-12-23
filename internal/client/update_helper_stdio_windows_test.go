//go:build windows

package client

import "os"

// invalidateStandardStreams подменяет стандартные потоки процесса заведомо
// недействительным дескриптором. Так в Windows 7 выглядит отсоединённый
// помощник, получивший консольные псевдодескрипторы родителя: заменить файл
// он может, но запуск новой версии с такими потоками завершается ошибкой.
func invalidateStandardStreams() {
	bad := os.NewFile(^uintptr(2), "invalid-std")
	os.Stdin = bad
	os.Stdout = bad
	os.Stderr = bad
}
