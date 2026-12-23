// Клиентский агент Remote Backup.
//
// Клиент никогда не сканирует, не создаёт архивы и не отправляет состояние по
// своей инициативе. Он подключается исходящим соединением к серверу, отвечает
// на запросы сервера и выполняет полученные от него команды.
//
// Для развёртывания нужен только один параметр:
//
//	remote-backup-client -server <host:port>
//
// Сервер при первом подключении сам регистрирует клиента и назначает ему
// идентификатор, а клиент сохраняет его в <workdir>/config.json.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"

	"remotebackup/internal/client"
)

func main() {
	// Внутренний режим помощника самообновления проверяется до разбора
	// параметров и захвата блокировки экземпляра: помощник должен работать,
	// пока старый процесс ещё завершается.
	if client.IsUpdateHelper() {
		os.Exit(client.RunUpdateHelper())
	}
	var (
		server  = flag.String("server", os.Getenv("RB_SERVER"), "адрес сервера host:port (например 192.168.1.10:9443)")
		workDir = flag.String("workdir", defaultWorkDir(), "рабочий каталог для конфигурации клиента, состояния запусков и архивов")
		tempDir = flag.String("tempdir", os.Getenv("RB_CLIENT_TEMPDIR"), "каталог для временного размещения создаваемых архивов (по умолчанию: несъёмный диск с наибольшим свободным местом)")
		roots   = flag.String("roots", os.Getenv("RB_CLIENT_ROOTS"), "разделённый запятыми список корней, которые сервер может просматривать (по умолчанию: все диски в Windows, / в Linux)")
		version = flag.Bool("version", false, "вывести версию и завершить работу")
	)
	flag.Parse()
	if *version {
		fmt.Println("remote-backup-client", client.Version)
		return
	}
	if *server == "" {
		fmt.Fprintln(os.Stderr, "ошибка: требуется параметр -server")
		flag.Usage()
		os.Exit(2)
	}
	srv := *server
	if i := strings.Index(srv, "://"); i >= 0 {
		srv = srv[i+3:]
	}
	var rootList []string
	if strings.TrimSpace(*roots) != "" {
		for _, r := range strings.Split(*roots, ",") {
			if s := strings.TrimSpace(r); s != "" {
				rootList = append(rootList, s)
			}
		}
	}
	// 32-битный процесс ограничен ~2 ГБ адресного пространства: не даём Go
	// раздувать кучу при архивации больших объёмов (иначе OOM на Windows 7).
	if runtime.GOARCH == "386" {
		debug.SetMemoryLimit(900 << 20)
	}
	logger := log.New(os.Stderr, "[client] ", log.LstdFlags)
	// Только один экземпляр клиента на машине: повторный запуск (в том числе с
	// другим рабочим каталогом или из другого сеанса) сразу завершается.
	release, err := client.AcquireInstanceLock("remote-backup-client")
	if err != nil {
		logger.Fatalf("%v", err)
	}
	defer release()
	// Убираем временные файлы, оставшиеся от прошлых самообновлений; делаем
	// это после захвата блокировки, чтобы не задеть другой запущенный клиент.
	client.CleanupUpdateArtifacts()
	cfg := client.Config{
		Server: srv, WorkDir: *workDir, TempDir: *tempDir,
		Roots: rootList, Log: logger,
	}
	agent, err := client.New(cfg)
	if err != nil {
		logger.Fatalf("инициализация: %v", err)
	}
	logger.Printf("запуск remote-backup-client %s -> %s", client.Version, srv)
	if err := agent.Run(context.Background()); err != nil {
		if errors.Is(err, client.ErrRestarting) {
			logger.Printf("перезапуск для обновления версии")
			return
		}
		logger.Fatalf("критическая ошибка: %v", err)
	}
}

// defaultWorkDir возвращает общесистемный каталог, подходящий для
// необслуживаемого развёртывания (групповые политики / служба). Он не зависит от
// текущего рабочего каталога процесса, запускающего клиент.
func defaultWorkDir() string {
	if v := os.Getenv("RB_CLIENT_WORKDIR"); v != "" {
		return v
	}
	if runtime.GOOS == "windows" {
		if pd := os.Getenv("ProgramData"); pd != "" {
			return filepath.Join(pd, "RemoteBackup", "Client")
		}
		return `C:\ProgramData\RemoteBackup\Client`
	}
	return "/var/lib/remote-backup-client"
}
