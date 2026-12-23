// Сервер Remote Backup.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"remotebackup/internal/server"
)

func envOr(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

func envIntOr(name string, def int) int {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ошибка: "+format+"\n", args...)
	os.Exit(1)
}

func main() {
	var (
		webAddr     = flag.String("listen", ":8080", "адрес прослушивания веб-интерфейса и REST API")
		agentAddr   = flag.String("agent-listen", ":9443", "адрес прослушивания подключений управления клиентов и загрузок архивов (обычный TCP/HTTP, только доверенная локальная сеть)")
		dataDir     = flag.String("data", "server-data", "каталог данных (база данных, архивы, загрузки)")
		adminPass   = flag.String("admin-password", os.Getenv("RB_ADMIN_PASSWORD"), "начальный пароль администратора (по умолчанию: сгенерировать и записать в data/ADMIN_PASSWORD.txt)")
		poll        = flag.Duration("poll-interval", time.Second, "интервал между опросами состояния подключённого клиента сервером")
		uploadConc  = flag.Int("upload-concurrency", 5, "максимальное число одновременных загрузок архивов на сервер (остальные ждут очереди)")
		clientsDir  = flag.String("clients-dir", os.Getenv("RB_CLIENTS_DIR"), "каталог с актуальными сборками клиентов для автообновления (по умолчанию: <data>/clients)")
		runHistory  = flag.Int("run-history-limit", envIntOr("RB_RUN_HISTORY_LIMIT", 100), "сколько последних завершённых запусков хранить для каждого задания")
		logLevel    = flag.String("log-level", envOr("RB_LOG_LEVEL", "info"), "уровень подробности журнала: debug, info, warn, error, off")
		setPassword = flag.String("set-password", "", "установить (сменить) пароль администратора в базе данных и завершить работу")
		compact     = flag.Bool("compact", false, "сжать базу данных (VACUUM) и завершить работу; сервер должен быть остановлен")
		showVersion = flag.Bool("version", false, "вывести версию и завершить работу")
	)
	flag.Parse()
	if *showVersion {
		fmt.Println("remote-backup-server 3.0.1")
		return
	}
	lvl, err := server.ParseLogLevel(*logLevel)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ошибка:", err)
		flag.Usage()
		os.Exit(2)
	}
	base := log.New(os.Stderr, "", log.LstdFlags)
	logger := server.NewLogger(base, lvl)
	if *setPassword != "" {
		if err := server.SetAdminPassword(*dataDir, *setPassword); err != nil {
			fatal("установка пароля: %v", err)
		}
		fmt.Println("пароль администратора установлен")
		return
	}
	if *compact {
		if err := server.CompactStore(*dataDir); err != nil {
			fatal("сжатие базы данных: %v", err)
		}
		fmt.Println("база данных сжата")
		return
	}
	srv, err := server.New(server.Config{
		WebAddr:           *webAddr,
		AgentAddr:         *agentAddr,
		DataDir:           *dataDir,
		AdminPassword:     *adminPass,
		PollInterval:      *poll,
		UploadConcurrency: *uploadConc,
		ClientsDir:        *clientsDir,
		RunHistoryLimit:   *runHistory,
		Log:               base,
		LogLevel:          lvl.String(),
	})
	if err != nil {
		fatal("инициализация: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := srv.Start(ctx); err != nil {
		fatal("запуск: %v", err)
	}
	logger.Infof("уровень журнала: %s", lvl.String())
	logger.Infof("веб-интерфейс: http://%s", srv.WebAddr())
	logger.Infof("шлюз агентов: %s (обычный TCP/HTTP, без шифрования)", srv.AgentAddr())
	logger.Infof("каталог данных: %s", *dataDir)
	logger.Infof("каталог сборок клиентов для автообновления: %s", srv.ClientsDir())
	<-ctx.Done()
	logger.Infof("остановка сервера")
	srv.Close()
}
