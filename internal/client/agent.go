package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"remotebackup/internal/pathutil"
	"remotebackup/internal/protocol"
	"remotebackup/internal/transfer"
)

const Version = "3.0.1"

// ErrRestarting возвращается из Agent.Run в Windows, когда клиент скачал и
// проверил новую версию, запустил вспомогательный процесс замены файла и
// должен завершиться, чтобы тот заменил исполняемый файл и перезапустил клиент.
// В Linux процесс заменяет файл и перезапускается через exec без выхода.
var ErrRestarting = errors.New("перезапуск для обновления")

type Config struct {
	Server string // host:port слушателя управления (агента) сервера
	// ClientID необязателен. Клиенты разворачиваются только с адресом сервера;
	// сервер при первом контакте сам регистрирует клиента и назначает ID в
	// hello_ack, а клиент сохраняет его в <WorkDir>/config.json.
	ClientID string
	WorkDir  string
	// TempDir — каталог для временного размещения создаваемых архивов,
	// заданный локально (параметр -tempdir / RB_CLIENT_TEMPDIR). Настройка из
	// веб-интерфейса, переданная сервером, имеет приоритет. Если итоговый путь
	// не задан или недоступен для создания/записи, клиент автоматически
	// выбирает несъёмный диск с наибольшим свободным местом (см. tempdir_*.go).
	TempDir string
	Roots   []string
	Log     *log.Logger
}

// clientConfig хранится в <workdir>/config.json. Содержит идентификатор
// клиента, назначенный сервером, чтобы он переживал перезапуски.
type clientConfig struct {
	ClientID string `json:"client_id"`
}

type Agent struct {
	cfg      Config
	roots    []protocol.Root
	version  string
	hostname string

	mu         sync.Mutex
	run        *runState
	uploadProg transfer.Progress
	uploadID   string
	uploadStop context.CancelFunc
	// runCtx/runCancel управляют только текущим запуском (сканирование,
	// архивация, загрузка), не трогая управляющее соединение. runCancelled
	// отмечает отмену администратором, чтобы итоговая ошибка запуска была
	// понятной независимо от того, в какой фазе его прервали.
	runCtx       context.Context
	runCancel    context.CancelFunc
	runCancelled bool

	// Настройка временной папки, переданная сервером (пустая — автопоиск).
	tempDirMu     sync.Mutex
	serverTempDir string

	// restoreMu упорядочивает восстановление файлов, чтобы проверка
	// уникальности имени и запись в целевую папку не пересекались.
	restoreMu sync.Mutex

	// Состояние автоматического обновления (см. update.go). Защищено mu.
	update       *updateState
	updateCancel context.CancelFunc
	restarting   bool

	client *httpUploadClient
	ctx    context.Context
	cancel context.CancelFunc

	// controlTimeout переопределяет срок ожидания очередного запроса сервера
	// (используется в тестах).
	controlTimeout time.Duration
}

// New подготавливает агент. Проверяет рабочий каталог и разрешённые корни.
func New(cfg Config) (*Agent, error) {
	if cfg.Server == "" {
		return nil, errors.New("не указан адрес сервера")
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = "client-data"
	}
	abs, err := filepath.Abs(cfg.WorkDir)
	if err != nil {
		return nil, err
	}
	cfg.WorkDir = abs
	if cfg.TempDir != "" {
		tAbs, terr := filepath.Abs(cfg.TempDir)
		if terr != nil {
			return nil, terr
		}
		cfg.TempDir = tAbs
	}
	for _, d := range []string{cfg.WorkDir, filepath.Join(cfg.WorkDir, "state"), filepath.Join(cfg.WorkDir, "runs")} {
		if err := os.MkdirAll(d, 0755); err != nil {
			return nil, fmt.Errorf("создание рабочего каталога %s: %w", d, err)
		}
	}
	if cfg.Log == nil {
		cfg.Log = log.New(os.Stderr, "[client] ", log.LstdFlags)
	}
	rootsInput := cfg.Roots
	if len(rootsInput) == 0 {
		rootsInput = defaultRoots()
	}
	seen := map[string]bool{}
	var roots []protocol.Root
	for _, r := range rootsInput {
		c, err := canonicalAbs(r)
		if err != nil {
			return nil, fmt.Errorf("корень %q: %w", r, err)
		}
		key := pathutil.Key(c, isWindows())
		if seen[key] {
			continue
		}
		seen[key] = true
		roots = append(roots, protocol.Root{Path: c, Label: c})
	}
	if len(roots) == 0 {
		return nil, errors.New("не настроено ни одного разрешённого корня")
	}
	host, _ := os.Hostname()
	ctx, cancel := context.WithCancel(context.Background())
	if cfg.ClientID == "" {
		cfg.ClientID = loadSavedClientID(cfg.WorkDir)
	}
	a := &Agent{
		cfg:      cfg,
		roots:    roots,
		version:  Version,
		hostname: host,
		ctx:      ctx,
		cancel:   cancel,
	}
	a.client = newHTTPUploadClient(cfg, a.ClientID)
	a.loadPersistedRun()
	return a, nil
}

func clientConfigPath(workDir string) string {
	return filepath.Join(workDir, "config.json")
}

func loadSavedClientID(workDir string) string {
	b, err := os.ReadFile(clientConfigPath(workDir))
	if err != nil {
		return ""
	}
	var c clientConfig
	if err := json.Unmarshal(b, &c); err != nil {
		return ""
	}
	return strings.TrimSpace(c.ClientID)
}

// saveClientID атомарно сохраняет идентификатор клиента, назначенный сервером.
func saveClientID(workDir, id string) error {
	if id == "" {
		return nil
	}
	data, err := json.MarshalIndent(clientConfig{ClientID: id}, "", "  ")
	if err != nil {
		return err
	}
	p := clientConfigPath(workDir)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// ClientID возвращает текущий назначенный идентификатор клиента (пустой, пока
// сервер его не назначил).
func (a *Agent) ClientID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg.ClientID
}

func isWindows() bool { return runtime.GOOS == "windows" }

func canonicalAbs(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return pathutil.Clean(filepath.ToSlash(abs)), nil
}

func defaultRoots() []string {
	if isWindows() {
		var roots []string
		for ch := 'A'; ch <= 'Z'; ch++ {
			r := string(ch) + ":\\"
			if fi, err := os.Stat(r); err == nil && fi.IsDir() {
				roots = append(roots, r)
			}
		}
		return roots
	}
	return []string{"/"}
}

// Run подключается к серверу и обслуживает запросы, пока ctx не отменён, не
// вызван Stop или не получен SIGINT/SIGTERM.
func (a *Agent) Run(parent context.Context) error {
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	// New создаёт собственный контекст и cancel; Stop() должен останавливать
	// агента и до, и после входа в Run, поэтому связываем оба контекста.
	base := a.ctx
	a.mu.Lock()
	a.ctx = runCtx
	a.cancel = runCancel
	a.mu.Unlock()
	go func() {
		select {
		case <-base.Done():
			runCancel()
		case <-runCtx.Done():
		}
	}()
	ctx = runCtx
	var bo reconnectBackoff
	for {
		if a.isRestarting() {
			a.cancel()
			return ErrRestarting
		}
		if ctx.Err() != nil {
			a.cancel()
			return nil
		}
		connected, err := a.runOnce(ctx)
		if a.isRestarting() {
			a.cancel()
			return ErrRestarting
		}
		if ctx.Err() != nil {
			a.cancel()
			return nil
		}
		if connected {
			// После успешного подключения интервал переподключения снова
			// начинается с секунды, а не с максимальных 15 секунд.
			bo.Reset()
		}
		if err != nil {
			a.cfg.Log.Printf("соединение завершено: %v", err)
		}
		select {
		case <-ctx.Done():
			a.cancel()
			return nil
		case <-time.After(bo.Next()):
		}
	}
}

// reconnectBackoff вычисляет паузу перед переподключением: 1, 2, 4, 8, 15 с.
type reconnectBackoff struct{ current time.Duration }

func (b *reconnectBackoff) Reset() { b.current = time.Second }

func (b *reconnectBackoff) Next() time.Duration {
	if b.current <= 0 {
		b.current = time.Second
	}
	d := b.current
	if b.current < 15*time.Second {
		b.current *= 2
		if b.current > 15*time.Second {
			b.current = 15 * time.Second
		}
	}
	return d
}

// controlReadTimeout задаёт срок ожидания очередного запроса сервера по
// каналу управления. Сервер опрашивает клиента постоянно, поэтому долгое
// молчание означает потерю соединения (например, без TCP FIN/RST), и клиенту
// нужно переподключиться.
func controlReadTimeout(pollIntervalMs int) time.Duration {
	poll := time.Duration(pollIntervalMs) * time.Millisecond
	if poll <= 0 {
		poll = time.Second
	}
	t := 3 * poll
	if t < 30*time.Second {
		t = 30 * time.Second
	}
	if t > 10*time.Minute {
		t = 10 * time.Minute
	}
	return t
}

// Stop отменяет фоновую работу (используется тестами).
func (a *Agent) Stop() {
	a.mu.Lock()
	cancel := a.cancel
	updateCancel := a.updateCancel
	a.mu.Unlock()
	if updateCancel != nil {
		updateCancel()
	}
	if cancel != nil {
		cancel()
	}
}

func (a *Agent) isRestarting() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.restarting
}

func (a *Agent) runOnce(ctx context.Context) (connected bool, err error) {
	// Обычный TCP: система рассчитана на доверенную локальную сеть и не
	// использует TLS или сертификаты.
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", a.cfg.Server)
	if err != nil {
		return false, err
	}
	defer conn.Close()

	// Закрытие соединения при отмене ctx разблокирует читателя.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			conn.Close()
		case <-done:
		}
	}()

	br := bufio.NewReaderSize(conn, 64*1024)
	var wmu sync.Mutex

	hello := protocol.Hello{
		Type: protocol.TypeHello, ClientID: a.cfg.ClientID,
		Version: a.version, OS: runtime.GOOS, Arch: runtime.GOARCH,
		Hostname: a.hostname, Roots: a.roots,
	}
	_ = conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
	if err := protocol.WriteMessage(conn, &wmu, hello); err != nil {
		return false, err
	}
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	rawAck, err := protocol.ReadMessage(br)
	if err != nil {
		return false, fmt.Errorf("чтение hello_ack: %w", err)
	}
	var ack protocol.HelloAck
	if err := protocol.Decode(rawAck, protocol.TypeHelloAck, &ack); err != nil {
		return false, err
	}
	if !ack.OK {
		return false, fmt.Errorf("сервер отклонил клиента: %s", ack.Error)
	}
	if ack.ClientID == "" {
		return false, errors.New("сервер не назначил идентификатор клиента")
	}
	a.mu.Lock()
	changed := ack.ClientID != a.cfg.ClientID
	if changed {
		a.cfg.ClientID = ack.ClientID
	}
	a.mu.Unlock()
	if changed {
		a.cfg.Log.Printf("сервер назначил идентификатор клиента %s", ack.ClientID)
		if err := saveClientID(a.cfg.WorkDir, ack.ClientID); err != nil {
			a.cfg.Log.Printf("предупреждение: не удалось сохранить идентификатор клиента в %s: %v", clientConfigPath(a.cfg.WorkDir), err)
		}
	}
	a.setServerTempDir(ack.TempDir)
	a.cfg.Log.Printf("подключено к %s как %s", a.cfg.Server, ack.ClientID)
	connected = true
	_ = conn.SetWriteDeadline(time.Time{})

	// Сервер присылает запросы постоянно (опрос не реже интервала из
	// hello_ack), поэтому молчание дольше разумного срока означает потерю
	// соединения без FIN/RST — переподключаемся.
	readTimeout := a.controlTimeout
	if readTimeout <= 0 {
		readTimeout = controlReadTimeout(ack.PollIntervalMs)
	}
	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()
	writeResponse := func(resp protocol.Response) error {
		wmu.Lock()
		defer wmu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
		return protocol.WriteMessage(conn, nil, resp)
	}
	for {
		if readTimeout > 0 {
			_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
		}
		line, err := protocol.ReadMessage(br)
		if err != nil {
			return connected, err
		}
		if ctx.Err() != nil {
			return connected, nil
		}
		var req protocol.Request
		if err := protocol.Decode(line, protocol.TypeRequest, &req); err != nil {
			return connected, fmt.Errorf("нарушение протокола: %w", err)
		}
		// Восстановление файла или папки может долго скачивать содержимое,
		// поэтому выполняется отдельно от цикла чтения: клиент продолжает
		// своевременно отвечать на status и другие команды сервера, а ответ
		// отправляется после завершения операции.
		if req.Method == protocol.MethodRestoreFile || req.Method == protocol.MethodRestoreFolder {
			go func(req protocol.Request) {
				resp := protocol.Response{Type: protocol.TypeResponse, ID: req.ID}
				result, herr := a.handleRequest(connCtx, req)
				if herr != nil {
					resp.Error = herr.Error()
				} else {
					resp.Result = result
				}
				if err := writeResponse(resp); err != nil {
					a.cfg.Log.Printf("ответ restore_file: %v", err)
				}
			}(req)
			continue
		}
		resp := protocol.Response{Type: protocol.TypeResponse, ID: req.ID}
		result, herr := a.handleRequest(connCtx, req)
		if herr != nil {
			resp.Error = herr.Error()
		} else {
			resp.Result = result
		}
		if err := writeResponse(resp); err != nil {
			return connected, err
		}
	}
}

func (a *Agent) handleRequest(ctx context.Context, req protocol.Request) (json.RawMessage, error) {
	var (
		out any
		err error
	)
	switch req.Method {
	case protocol.MethodStatus:
		out = a.status()
	case protocol.MethodStartRun:
		var p protocol.StartRunParams
		if err = json.Unmarshal(req.Params, &p); err != nil {
			return nil, fmt.Errorf("некорректные параметры start_run: %w", err)
		}
		out, err = a.startRun(p)
	case protocol.MethodUpload:
		var p protocol.UploadParams
		if err = json.Unmarshal(req.Params, &p); err != nil {
			return nil, fmt.Errorf("некорректные параметры upload: %w", err)
		}
		out, err = a.startUpload(p)
	case protocol.MethodAckRun:
		var p protocol.AckRunParams
		if err = json.Unmarshal(req.Params, &p); err != nil {
			return nil, fmt.Errorf("некорректные параметры ack_run: %w", err)
		}
		out, err = a.ackRun(p)
	case protocol.MethodCancelRun:
		var p protocol.CancelRunParams
		if err = json.Unmarshal(req.Params, &p); err != nil {
			return nil, fmt.Errorf("некорректные параметры cancel_run: %w", err)
		}
		out, err = a.cancelRun(p)
	case protocol.MethodUpdateClient:
		var p protocol.UpdateClientParams
		if err = json.Unmarshal(req.Params, &p); err != nil {
			return nil, fmt.Errorf("некорректные параметры update_client: %w", err)
		}
		out, err = a.startUpdate(p)
	case protocol.MethodFSList:
		var p protocol.FSListParams
		if err = json.Unmarshal(req.Params, &p); err != nil {
			return nil, fmt.Errorf("некорректные параметры fs_list: %w", err)
		}
		out, err = a.fsList(p)
	case protocol.MethodSetConfig:
		var p protocol.SetConfigParams
		if err = json.Unmarshal(req.Params, &p); err != nil {
			return nil, fmt.Errorf("некорректные параметры set_config: %w", err)
		}
		a.setServerTempDir(p.TempDir)
		out = protocol.SetConfigResult{TempDir: a.configuredTempDir()}
	case protocol.MethodRestoreFile:
		var p protocol.RestoreFileParams
		if err = json.Unmarshal(req.Params, &p); err != nil {
			return nil, fmt.Errorf("некорректные параметры restore_file: %w", err)
		}
		out, err = a.restoreFile(ctx, p)
	case protocol.MethodRestoreFolder:
		var p protocol.RestoreFolderParams
		if err = json.Unmarshal(req.Params, &p); err != nil {
			return nil, fmt.Errorf("некорректные параметры restore_folder: %w", err)
		}
		out, err = a.restoreFolder(ctx, p)
	default:
		err = fmt.Errorf("неизвестный метод %q", req.Method)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

func (a *Agent) status() protocol.StatusResult {
	a.mu.Lock()
	defer a.mu.Unlock()
	res := protocol.StatusResult{Now: time.Now().UnixMilli()}
	if a.update != nil {
		res.Update = &protocol.UpdateStatus{
			TargetVersion: a.update.TargetVersion,
			Phase:         a.update.Phase,
			Downloaded:    a.update.Downloaded,
			Total:         a.update.Total,
			Error:         a.update.Error,
		}
	}
	if a.run == nil {
		return res
	}
	r := a.run
	rs := &protocol.RunStatus{
		RunID: r.RunID, JobID: r.JobID, Type: r.Type, ArchiveID: r.ArchiveID,
		BaseArchiveID: r.BaseArchiveID, Phase: r.Phase, Detail: r.Detail,
		Progress: r.Progress, Error: r.Error, Warnings: append([]string(nil), r.Warnings...),
		ArchiveSize: r.ArchiveSize, ArchiveSHA256: r.ArchiveSHA256, ManifestSHA256: r.ManifestSHA256,
		UploadID: r.UploadID, UpdatedAt: r.UpdatedAt,
	}
	if r.Phase == protocol.PhaseUploading {
		rs.Progress.UploadBytes = a.uploadProg.Value()
		rs.Progress.UploadTotal = r.ArchiveSize
	}
	res.Run = rs
	return res
}

func (a *Agent) fsList(p protocol.FSListParams) (protocol.FSListResult, error) {
	canon := pathutil.Clean(p.Path)
	if !a.withinRoots(canon) {
		return protocol.FSListResult{}, fmt.Errorf("путь %q вне разрешённых корней", p.Path)
	}
	native := filepath.FromSlash(canon)
	entries, err := os.ReadDir(native)
	if err != nil {
		return protocol.FSListResult{}, fmt.Errorf("чтение каталога %s: %w", canon, err)
	}
	const maxEntries = 20000
	out := protocol.FSListResult{Path: canon, Entries: make([]protocol.FSEntry, 0, len(entries))}
	for _, e := range entries {
		if len(out.Entries) >= maxEntries {
			break
		}
		name := e.Name()
		child := pathutil.Join(canon, name)
		fe := protocol.FSEntry{Name: name, Path: child, IsDir: e.IsDir()}
		if !fe.IsDir {
			if info, err := e.Info(); err == nil {
				fe.Size = info.Size()
			}
		}
		out.Entries = append(out.Entries, fe)
	}
	sort.SliceStable(out.Entries, func(i, j int) bool {
		if out.Entries[i].IsDir != out.Entries[j].IsDir {
			return out.Entries[i].IsDir
		}
		return strings.ToLower(out.Entries[i].Name) < strings.ToLower(out.Entries[j].Name)
	})
	return out, nil
}

func (a *Agent) withinRoots(canon string) bool {
	if canon == "" || !strings.HasPrefix(canon, "/") && !(len(canon) >= 2 && canon[1] == ':') && !strings.HasPrefix(canon, "//") {
		return false
	}
	key := pathutil.Key(canon, isWindows())
	for _, r := range a.roots {
		rk := pathutil.Key(r.Path, isWindows())
		if key == rk {
			return true
		}
		prefix := strings.TrimSuffix(rk, "/") + "/"
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}
