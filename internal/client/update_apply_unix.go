//go:build !windows

package client

import (
	"fmt"
	"os"
	"syscall"

	"remotebackup/internal/protocol"
)

// applyUpdate заменяет исполняемый файл на месте и перезапускает текущий
// процесс через exec. PID не меняется, поэтому супервизор (например, systemd
// с Restart=always и KillMode=control-group) не убивает процесс обновления и
// не запускает старую версию, пока файл ещё не заменён. На Linux запущенный
// файл можно атомарно переименовать поверх работающего.
func (a *Agent) applyUpdate(exe, tmpPath string, p protocol.UpdateClientParams) error {
	a.setUpdateProgress(p.Version, protocol.UpdatePhaseRestarting, p.Size, p.Size, "")
	if err := os.Rename(tmpPath, exe); err != nil {
		return fmt.Errorf("не удалось заменить исполняемый файл: %w", err)
	}
	env := removeEnvVars(os.Environ(),
		updateEnvMarker, updateEnvTarget, updateEnvSource, updateEnvSHA256,
		updateEnvSize, updateEnvPID, updateEnvArgs, updateEnvSelf)
	a.cfg.Log.Printf("обновление: версия %s установлена, перезапуск процесса", p.Version)
	if err := syscall.Exec(exe, os.Args, env); err != nil {
		return fmt.Errorf("не удалось перезапустить процесс с новой версией: %w", err)
	}
	return nil
}
