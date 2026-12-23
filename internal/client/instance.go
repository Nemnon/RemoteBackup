package client

import (
	"errors"
	"fmt"
)

// ErrInstanceAlreadyRunning возвращается, когда на машине уже работает
// другой экземпляр клиента.
var ErrInstanceAlreadyRunning = errors.New("другой экземпляр клиента уже запущен")

// AcquireInstanceLock захватывает общесистемную блокировку, гарантирующую запуск
// только одного экземпляра клиента на машине (независимо от рабочего каталога,
// пользователя и сеанса). Возвращённая функция освобождает блокировку; при
// аварийном завершении процесса ОС снимает её автоматически.
func AcquireInstanceLock(name string) (func(), error) {
	if name == "" {
		name = "remote-backup-client"
	}
	release, err := acquireInstanceLock(name)
	if err != nil {
		if errors.Is(err, ErrInstanceAlreadyRunning) {
			return nil, fmt.Errorf("%w (блокировка «%s»)", ErrInstanceAlreadyRunning, name)
		}
		return nil, fmt.Errorf("проверка единственности экземпляра клиента: %w", err)
	}
	return release, nil
}
