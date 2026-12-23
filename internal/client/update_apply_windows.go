//go:build windows

package client

import (
	"fmt"

	"remotebackup/internal/protocol"
)

// applyUpdate запускает помощника обновления и инициирует завершение
// текущего процесса: работающий exe в Windows заменить на месте нельзя.
func (a *Agent) applyUpdate(exe, tmpPath string, p protocol.UpdateClientParams) error {
	if err := a.launchUpdateHelper(exe, tmpPath, p); err != nil {
		return fmt.Errorf("не удалось запустить программу обновления: %w", err)
	}
	a.mu.Lock()
	if a.update != nil && a.update.TargetVersion == p.Version {
		a.update.Phase = protocol.UpdatePhaseRestarting
		a.update.Downloaded = p.Size
		a.update.Total = p.Size
		a.update.Error = ""
	}
	a.restarting = true
	cancelAgent := a.cancel
	a.mu.Unlock()
	a.cfg.Log.Printf("обновление: версия %s загружена и проверена, клиент перезапускается", p.Version)
	if cancelAgent != nil {
		// Закрывает соединение с сервером и выводит Run из цикла; Run вернёт
		// ErrRestarting, после чего процесс завершится и помощник заменит файл.
		cancelAgent()
	}
	return nil
}
