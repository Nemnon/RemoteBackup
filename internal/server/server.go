// Пакет server реализует сервер Remote Backup: постоянный опрос клиентов
// серверными запросами управления, планирование, возобновляемую загрузку
// архивов, публикацию и ротацию архивов, SQLite-индекс файлов и веб-API.
package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

type Config struct {
	WebAddr       string
	AgentAddr     string
	DataDir       string
	AdminPassword string
	PollInterval  time.Duration
	Log           *log.Logger
	// LogLevel — уровень подробности журнала: debug, info, warn, error, off.
	// Пустое значение соответствует info.
	LogLevel string
	// ClientsDir — каталог с актуальными сборками клиентов для
	// автоматического обновления (по умолчанию <DataDir>/clients).
	ClientsDir string
	// ClientUpdateRetry — пауза перед повторной попыткой обновления после
	// ошибки (по умолчанию 2 минуты).
	ClientUpdateRetry time.Duration
	// UploadConcurrency — максимальное число одновременных загрузок архивов
	// на сервер от всех клиентов; остальные ждут очереди (по умолчанию 5).
	UploadConcurrency int
	// RunHistoryLimit — сколько последних завершённых запусков хранить для
	// каждого задания (по умолчанию 100).
	RunHistoryLimit int
}

type Server struct {
	cfg  Config
	log  *Logger
	logf *os.File

	store *Store

	dataDir     string
	archivesDir string
	uploadsDir  string
	clientsDir  string

	// Кэш SHA-256 файлов сборок клиентов (по пути, размеру и времени изменения).
	releaseMu    sync.Mutex
	releaseCache map[string]cachedReleaseHash

	hub *Hub

	// pollMu сериализует планирование, согласование состояния клиентов и
	// публикацию архивов, чтобы выбор типа и ротация никогда не гонялись.
	pollMu sync.Mutex

	connMu sync.Mutex
	conns  map[string]*agentConn

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	webLn      net.Listener
	agentLn    net.Listener
	webSrv     *http.Server
	uploadSrv  *http.Server
	uploadCh   chan net.Conn
	uploadStop chan struct{}
	closeOnce  sync.Once
	started    bool

	// partOpener заменяется в тестах для имитации ошибок «диск заполнен».
	partOpener func(path string) (partFile, error)

	uploadLocks sync.Map // uploadID -> *sync.Mutex

	downloadMu sync.Mutex
	downloads  map[string]*downloadActivity
}

// New инициализирует каталог данных, базу данных и выполняет восстановление
// после сбоев. Слушатели запускаются через Start/Run. Транспорт — обычный
// TCP/HTTP для доверенных локальных сетей; TLS и сертификаты не используются.
func New(cfg Config) (*Server, error) {
	if cfg.DataDir == "" {
		cfg.DataDir = "server-data"
	}
	if cfg.WebAddr == "" {
		cfg.WebAddr = ":8080"
	}
	if cfg.AgentAddr == "" {
		cfg.AgentAddr = ":9443"
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = time.Second
	}
	if cfg.UploadConcurrency <= 0 {
		cfg.UploadConcurrency = defaultUploadConcurrency
	}
	if cfg.RunHistoryLimit <= 0 {
		cfg.RunHistoryLimit = defaultRunHistoryLimit
	}
	abs, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	cfg.DataDir = abs
	if cfg.Log == nil {
		cfg.Log = log.New(os.Stderr, "[server] ", log.LstdFlags)
	}
	logLevel, err := ParseLogLevel(cfg.LogLevel)
	if err != nil {
		return nil, err
	}
	clientsDir := cfg.ClientsDir
	if clientsDir == "" {
		clientsDir = filepath.Join(abs, "clients")
	} else if !filepath.IsAbs(clientsDir) {
		clientsDir = filepath.Join(abs, clientsDir)
	}
	clientsDir = filepath.Clean(clientsDir)
	s := &Server{
		cfg:          cfg,
		log:          NewLogger(cfg.Log, logLevel),
		dataDir:      abs,
		archivesDir:  filepath.Join(abs, "archives"),
		uploadsDir:   filepath.Join(abs, "uploads"),
		clientsDir:   clientsDir,
		hub:          newHub(),
		conns:        map[string]*agentConn{},
		downloads:    map[string]*downloadActivity{},
		releaseCache: map[string]cachedReleaseHash{},
		partOpener:   defaultPartOpener,
	}
	for _, d := range []string{s.archivesDir, s.uploadsDir, s.clientsDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			return nil, err
		}
	}
	st, err := OpenStore(abs)
	if err != nil {
		return nil, err
	}
	st.runHistoryLimit = cfg.RunHistoryLimit
	s.store = st
	if err := st.Optimize(); err != nil {
		s.log.Warnf("оптимизация базы данных при запуске: %v", err)
	}
	if err := s.initAdminPassword(); err != nil {
		st.Close()
		return nil, err
	}
	if err := s.recoverOnStartup(); err != nil {
		s.log.Warnf("предупреждение восстановления при запуске: %v", err)
	}
	return s, nil
}

func (s *Server) initAdminPassword() error {
	hash, err := s.store.GetSetting("admin_password_hash")
	if err != nil {
		return err
	}
	if hash != "" {
		return nil
	}
	pw := s.cfg.AdminPassword
	generated := false
	if pw == "" {
		pw = randomHex(8)
		generated = true
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	if err := s.store.SetSetting("admin_password_hash", string(h)); err != nil {
		return err
	}
	if generated {
		p := filepath.Join(s.dataDir, "ADMIN_PASSWORD.txt")
		_ = os.WriteFile(p, []byte(pw+"\n"), 0600)
		s.log.Infof("сгенерирован пароль администратора: %s (также записан в %s)", pw, p)
	}
	return nil
}

// SetAdminPassword устанавливает (или меняет) пароль администратора в базе
// данных без запуска сервера. Если базы ещё нет, она создаётся. Изменение
// действует сразу, в том числе для уже запущенного сервера: пароль читается
// из базы при каждой проверке входа.
func SetAdminPassword(dataDir, password string) error {
	if dataDir == "" {
		return errors.New("не указан каталог данных")
	}
	if password == "" {
		return errors.New("пустой пароль администратора")
	}
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(abs, 0755); err != nil {
		return err
	}
	st, err := OpenStore(abs)
	if err != nil {
		return err
	}
	defer st.Close()
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	if err := st.SetSetting("admin_password_hash", string(h)); err != nil {
		return err
	}
	// Сгенерированный ранее пароль из файла больше не актуален.
	_ = os.Remove(filepath.Join(abs, "ADMIN_PASSWORD.txt"))
	return nil
}

// Store предоставляет базу данных для тестов.
func (s *Server) Store() *Store { return s.store }

// ArchivesDir возвращает локальный каталог хранения архивов.
func (s *Server) ArchivesDir() string { return s.archivesDir }

// Start привязывает слушатели и запускает фоновые циклы. Возвращается сразу.
func (s *Server) Start(ctx context.Context) error {
	if s.started {
		return errors.New("сервер уже запущен")
	}
	s.started = true
	s.ctx, s.cancel = context.WithCancel(ctx)

	webLn, err := net.Listen("tcp", s.cfg.WebAddr)
	if err != nil {
		s.cancel()
		return fmt.Errorf("прослушивание веб-интерфейса %s: %w", s.cfg.WebAddr, err)
	}
	s.webLn = webLn
	agentLn, err := net.Listen("tcp", s.cfg.AgentAddr)
	if err != nil {
		webLn.Close()
		s.cancel()
		return fmt.Errorf("прослушивание шлюза агентов %s: %w", s.cfg.AgentAddr, err)
	}
	s.agentLn = agentLn
	s.uploadCh = make(chan net.Conn)
	s.uploadStop = make(chan struct{})

	// WriteTimeout не задаётся: синхронная проверка SHA-256 архива при
	// завершении загрузки сверхбольшого архива может занимать долго.
	s.webSrv = &http.Server{Handler: s.webHandler(), ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 120 * time.Second}
	s.uploadSrv = &http.Server{Handler: s.agentHTTPHandler(), ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 120 * time.Second}

	s.wg.Add(3)
	go func() {
		defer s.wg.Done()
		if err := s.webSrv.Serve(webLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Errorf("веб-сервер: %v", err)
		}
	}()
	go func() {
		defer s.wg.Done()
		if err := s.uploadSrv.Serve(&chanListener{ch: s.uploadCh, stop: s.uploadStop, addr: agentLn.Addr()}); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, errListenerClosed) {
			s.log.Errorf("сервер загрузки: %v", err)
		}
	}()
	go func() {
		defer s.wg.Done()
		s.acceptAgentLoop(agentLn)
	}()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.schedulerLoop(s.ctx)
	}()
	return nil
}

// Run запускает сервер и блокируется до отмены ctx.
func (s *Server) Run(ctx context.Context) error {
	if err := s.Start(ctx); err != nil {
		return err
	}
	<-s.ctx.Done()
	s.Close()
	return nil
}

// WebAddr возвращает адрес привязанного веб-слушателя (полезно при :0 в тестах).
func (s *Server) WebAddr() string {
	if s.webLn == nil {
		return ""
	}
	return s.webLn.Addr().String()
}

// AgentAddr возвращает адрес привязанного слушателя агентов (управление и загрузки).
func (s *Server) AgentAddr() string {
	if s.agentLn == nil {
		return ""
	}
	return s.agentLn.Addr().String()
}

// AgentPort возвращает TCP-порт слушателя агентов строкой (используется для
// показа команды развёртывания в веб-интерфейсе).
func (s *Server) AgentPort() string {
	if s.agentLn != nil {
		if _, p, err := net.SplitHostPort(s.agentLn.Addr().String()); err == nil {
			return p
		}
	}
	if _, p, err := net.SplitHostPort(s.cfg.AgentAddr); err == nil {
		return p
	}
	return "9443"
}

// Close останавливает слушатели и фоновую работу и закрывает базу данных.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		// Останавливаем слушатель загрузок.
		if s.uploadStop != nil {
			close(s.uploadStop)
		}
		// Закрываем соединения управления.
		s.connMu.Lock()
		conns := make([]*agentConn, 0, len(s.conns))
		for _, c := range s.conns {
			conns = append(conns, c)
		}
		s.conns = map[string]*agentConn{}
		s.connMu.Unlock()
		for _, c := range conns {
			c.close(errors.New("сервер завершает работу"))
		}
		if s.webLn != nil {
			s.webLn.Close()
		}
		if s.agentLn != nil {
			s.agentLn.Close()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if s.webSrv != nil {
			_ = s.webSrv.Shutdown(ctx)
		}
		if s.uploadSrv != nil {
			_ = s.uploadSrv.Shutdown(ctx)
		}
		cancel()
		s.wg.Wait()
		if s.store != nil {
			_ = s.store.Optimize()
			_ = s.store.Close()
		}
	})
}

// ---------- SSE-хаб ----------

type Hub struct {
	mu   sync.Mutex
	subs map[chan struct{}]struct{}
}

func newHub() *Hub { return &Hub{subs: map[chan struct{}]struct{}{}} }

func (h *Hub) Subscribe() chan struct{} {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *Hub) Unsubscribe(ch chan struct{}) {
	h.mu.Lock()
	delete(h.subs, ch)
	h.mu.Unlock()
}

// Broadcast будит всех SSE-подписчиков. Подписчики получают объединённый сигнал
// и запрашивают свежее состояние через REST API.
func (h *Hub) Broadcast() {
	h.mu.Lock()
	for ch := range h.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	h.mu.Unlock()
}

func (s *Server) broadcast() { s.hub.Broadcast() }

// ---------- восстановление ----------

func (s *Server) recoverOnStartup() error {
	// 0. Удаляем лишние завершённые запуски сверх предела истории.
	if err := s.store.PruneRuns(s.cfg.RunHistoryLimit); err != nil {
		return err
	}
	// 1. Восстанавливаем незавершённые загрузки и завершаем публикации,
	// проверенные до сбоя.
	uploads, err := s.store.ListUnfinishedUploads()
	if err != nil {
		return err
	}
	for _, u := range uploads {
		fi, statErr := os.Stat(u.PartPath)
		var partSize int64
		if statErr == nil {
			partSize = fi.Size()
		}
		if u.State == "verified" {
			// Запуск, завершившийся ошибкой (ошибка клиента, отклонённая
			// команда), не должен быть опубликован восстановлением.
			if run, rerr := s.store.GetRun(u.RunID); rerr == nil && run.Status == "failed" {
				_ = s.store.SetUploadState(u.ID, "failed", "", "", "запуск завершился ошибкой")
				_ = os.Remove(u.PartPath)
				_ = os.Remove(u.ManifestPath)
				continue
			}
			// Публикация была зафиксирована в начале. publishArchive
			// обрабатывает и случай «part ещё существует», и «уже переименован
			// в final».
			if err := s.publishArchive(u.ID); err != nil {
				s.log.Warnf("восстановление: публикация загрузки %s: %v", u.ID, err)
			}
			continue
		}
		// receiving: источник истины — подтверждённое смещение в БД.
		offset := resumeOffset64(u.CommittedOffset, partSize)
		if statErr == nil && partSize != offset {
			if err := os.Truncate(u.PartPath, offset); err != nil {
				s.log.Warnf("восстановление: обрезка %s: %v", u.PartPath, err)
			}
		}
		if offset != u.CommittedOffset {
			if err := s.store.UpdateUploadOffset(u.ID, offset); err != nil {
				s.log.Warnf("восстановление: обновление смещения %s: %v", u.ID, err)
			}
		}
	}
	// 2. Удаляем осиротевшие файлы в archives/ и uploads/, на которые нет
	// ссылок в активных записях БД.
	return s.sweepOrphans()
}

func (s *Server) sweepOrphans() error {
	activeArchives := map[string]bool{}
	rows, err := s.store.Query(`SELECT rel_path FROM archives`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var rel string
		if err := rows.Scan(&rel); err == nil {
			activeArchives[filepath.ToSlash(rel)] = true
		}
	}
	rows.Close()
	// Удаляем файлы архивов, на которые не ссылается активная строка archives.
	err = filepath.WalkDir(s.archivesDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(s.archivesDir, p)
		if rerr != nil {
			return nil
		}
		if !activeArchives[filepath.ToSlash(rel)] {
			s.log.Warnf("восстановление: удаление осиротевшего файла архива %s", p)
			_ = os.Remove(p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Удаляем временные файлы загрузок, на которые не ссылается незавершённая
	// загрузка.
	known := map[string]bool{}
	unfinished, _ := s.store.ListUnfinishedUploads()
	for _, u := range unfinished {
		known[filepath.Clean(u.PartPath)] = true
		known[filepath.Clean(u.ManifestPath)] = true
	}
	entries, _ := os.ReadDir(s.uploadsDir)
	for _, e := range entries {
		p := filepath.Join(s.uploadsDir, e.Name())
		if !known[filepath.Clean(p)] {
			s.log.Warnf("восстановление: удаление осиротевшего файла загрузки %s", p)
			_ = os.Remove(p)
		}
	}
	// Удаляем пустые каталоги в archives/, которые больше не нужны.
	_ = filepath.WalkDir(s.archivesDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() || p == s.archivesDir {
			return nil
		}
		ents, _ := os.ReadDir(p)
		if len(ents) == 0 {
			_ = os.Remove(p)
		}
		return nil
	})
	return nil
}

func resumeOffset64(committed, partSize int64) int64 {
	if committed < 0 {
		committed = 0
	}
	if partSize < committed {
		return partSize
	}
	return committed
}

// containsPath сообщает, находится ли child внутри parent (оба — очищенные
// абсолютные нативные пути).
func containsPath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
