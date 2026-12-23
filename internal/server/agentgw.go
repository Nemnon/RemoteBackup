package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"remotebackup/internal/protocol"
	"remotebackup/internal/transfer"
)

type remoteError struct{ msg string }

func (e *remoteError) Error() string { return e.msg }

type agentConn struct {
	srv      *Server
	clientID string
	conn     net.Conn
	br       *bufio.Reader
	wmu      sync.Mutex
	mu       sync.Mutex
	nextID   uint64
	pending  map[uint64]chan protocol.Response
	closed   bool
	done     chan struct{}
	kick     chan struct{}
	once     sync.Once
}

func newAgentConn(s *Server, clientID string, conn net.Conn, br *bufio.Reader) *agentConn {
	ac := &agentConn{
		srv: s, clientID: clientID, conn: conn, br: br,
		pending: map[uint64]chan protocol.Response{},
		done:    make(chan struct{}),
		kick:    make(chan struct{}, 1),
	}
	go ac.readLoop()
	return ac
}

func (c *agentConn) readLoop() {
	for {
		line, err := protocol.ReadMessage(c.br)
		if err != nil {
			c.close(err)
			return
		}
		var resp protocol.Response
		if err := protocol.Decode(line, protocol.TypeResponse, &resp); err != nil {
			// Клиент не должен присылать незапрошенные сообщения; после
			// рукопожатия допустимы только ответы на запросы сервера.
			c.srv.log.Warnf("клиент %s нарушил протокол: %v", c.clientID, err)
			c.close(fmt.Errorf("нарушение протокола: %w", err))
			return
		}
		c.mu.Lock()
		ch, ok := c.pending[resp.ID]
		if ok {
			delete(c.pending, resp.ID)
		}
		c.mu.Unlock()
		if ok {
			ch <- resp
		}
	}
}

func (c *agentConn) close(err error) {
	c.once.Do(func() {
		close(c.done)
		_ = c.conn.Close()
		c.mu.Lock()
		c.closed = true
		for id, ch := range c.pending {
			delete(c.pending, id)
			ch <- protocol.Response{ID: id, Error: "соединение закрыто: " + err.Error()}
		}
		c.mu.Unlock()
	})
}

func (c *agentConn) isClosed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// Call отправляет один запрос сервера и ждёт соответствующий ответ.
func (c *agentConn) Call(ctx context.Context, method string, params any, result any) error {
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		raw = b
	}
	ch := make(chan protocol.Response, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errors.New("соединение закрыто")
	}
	c.nextID++
	id := c.nextID
	c.pending[id] = ch
	c.mu.Unlock()

	req := protocol.Request{Type: protocol.TypeRequest, ID: id, Method: method, Params: raw}
	if err := protocol.WriteMessage(c.conn, &c.wmu, req); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		c.close(err)
		return err
	}
	select {
	case resp := <-ch:
		if resp.Error != "" {
			return &remoteError{msg: resp.Error}
		}
		if result != nil && len(resp.Result) > 0 {
			if err := json.Unmarshal(resp.Result, result); err != nil {
				return fmt.Errorf("декодирование ответа %s: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	case <-c.done:
		// Ответ или ошибка закрытия могли быть уже поставлены в очередь.
		select {
		case resp := <-ch:
			if resp.Error != "" {
				return &remoteError{msg: resp.Error}
			}
			if result != nil && len(resp.Result) > 0 {
				_ = json.Unmarshal(resp.Result, result)
			}
			return nil
		default:
			return errors.New("соединение закрыто")
		}
	}
}

// ---------- слушатели ----------

var errListenerClosed = errors.New("слушатель закрыт")

type chanListener struct {
	ch   <-chan net.Conn
	stop <-chan struct{}
	addr net.Addr
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.stop:
		return nil, errListenerClosed
	}
}
func (l *chanListener) Close() error   { return nil }
func (l *chanListener) Addr() net.Addr { return l.addr }

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

func (s *Server) acceptAgentLoop(ln net.Listener) {
	for {
		raw, err := ln.Accept()
		if err != nil {
			if s.ctx.Err() == nil {
				s.log.Errorf("приём агента: %v", err)
			}
			return
		}
		go s.handleIncoming(raw)
	}
}

// handleIncoming различает JSON-канал управления и HTTP-запросы загрузки на
// одном обычном TCP-порту, заглядывая в первый непробельный байт. Транспорт
// намеренно не зашифрован — для доверенных локальных сетей.
func (s *Server) handleIncoming(conn net.Conn) {
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	br := bufio.NewReaderSize(conn, 64*1024)
	// Пропускаем ведущие пробелы (HTTP-клиенты их не шлют, управление шлёт '{').
	var first byte
	for {
		b, err := br.ReadByte()
		if err != nil {
			conn.Close()
			return
		}
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			continue
		}
		first = b
		break
	}
	_ = br.UnreadByte()
	_ = conn.SetDeadline(time.Time{})
	if first == '{' {
		s.handleControlConn(conn, br)
		return
	}
	// HTTP-запрос загрузки: передаём соединение HTTP-серверу загрузок.
	bc := &bufferedConn{Conn: conn, r: br}
	select {
	case s.uploadCh <- bc:
	case <-s.uploadStop:
		conn.Close()
	case <-s.ctx.Done():
		conn.Close()
	}
}

func (s *Server) handleControlConn(conn net.Conn, br *bufio.Reader) {
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	line, err := protocol.ReadMessage(br)
	if err != nil {
		conn.Close()
		return
	}
	var hello protocol.Hello
	if err := protocol.Decode(line, protocol.TypeHello, &hello); err != nil {
		writeHelloAck(conn, protocol.HelloAck{Type: protocol.TypeHelloAck, OK: false, Error: "некорректное сообщение hello"})
		conn.Close()
		return
	}
	client, reason := s.authenticateHello(&hello, conn)
	if client == nil {
		s.log.Warnf("рукопожатие агента отклонено от %s: %s", conn.RemoteAddr(), reason)
		writeHelloAck(conn, protocol.HelloAck{Type: protocol.TypeHelloAck, OK: false, Error: reason})
		conn.Close()
		return
	}
	if hello.ClientID != "" && hello.ClientID != client.ID {
		s.log.Infof("клиент с %s предъявил сохранённый идентификатор %q, но зарегистрирован как %s; назначен %s", conn.RemoteAddr(), hello.ClientID, client.ID, client.ID)
	}
	_ = conn.SetReadDeadline(time.Time{})
	roots := hello.Roots
	if roots == nil {
		roots = []protocol.Root{}
	}
	s.pollMu.Lock()
	err = s.store.UpdateClientHello(client.ID, hello.OS, hello.Arch, hello.Version, hello.Hostname, remoteIPv4(conn.RemoteAddr()), roots)
	if err != nil {
		s.log.Warnf("обновление данных hello клиента: %v", err)
	}
	// Смена версии (например, после автообновления) сбрасывает состояние
	// обновления; перезапуск со старой версией считается ошибкой.
	s.handleHelloUpdateLocked(client, client.Version, hello.Version)
	s.pollMu.Unlock()
	ack := protocol.HelloAck{
		Type: protocol.TypeHelloAck, OK: true,
		ClientID:       client.ID,
		TempDir:        client.TempDir,
		PollIntervalMs: int(s.cfg.PollInterval / time.Millisecond),
		ServerTime:     nowMs(),
	}
	if err := protocol.WriteMessage(conn, nil, ack); err != nil {
		conn.Close()
		return
	}
	ac := newAgentConn(s, client.ID, conn, br)
	s.connMu.Lock()
	old := s.conns[client.ID]
	s.conns[client.ID] = ac
	s.connMu.Unlock()
	if old != nil {
		old.close(errors.New("заменено новым соединением от того же клиента"))
	}
	_ = s.store.SetClientOnline(client.ID, true, "")
	s.broadcast()
	s.log.Debugf("клиент %s (%s, %s/%s) подключён с %s", client.ID, hello.Hostname, hello.OS, hello.Arch, conn.RemoteAddr())

	defer func() {
		ac.close(errors.New("цикл опроса завершён"))
		s.connMu.Lock()
		current := s.conns[client.ID]
		if current == ac {
			delete(s.conns, client.ID)
		}
		s.connMu.Unlock()
		if current == ac {
			_ = s.store.SetClientOnline(client.ID, false, "")
			s.broadcast()
			s.log.Debugf("клиент %s отключён", client.ID)
		}
	}()
	s.pollLoop(ac)
}

// authenticateHello определяет запись клиента для сообщения hello. Токенов
// нет, клиенты доверены в пределах локальной сети:
//
//   - hello с сохранённым ClientID: если клиент существует и включён, он
//     используется; если он отключён администратором — подключение
//     отклоняется; если идентификатор серверу неизвестен — клиент
//     регистрируется заново с новым идентификатором;
//   - hello без ClientID (первый запуск): сервер сам создаёт запись клиента по
//     имени хоста и возвращает новый идентификатор.
//
// Второе возвращаемое значение — причина отказа для hello_ack.
func (s *Server) authenticateHello(hello *protocol.Hello, conn net.Conn) (*Client, string) {
	if hello.ClientID != "" {
		c, err := s.store.GetClient(hello.ClientID)
		if err == nil {
			if !c.Enabled {
				return nil, "клиент отключён администратором"
			}
			return c, ""
		}
		if !errors.Is(err, ErrNotFound) {
			s.log.Warnf("поиск клиента %q: %v", hello.ClientID, err)
			return nil, "внутренняя ошибка сервера"
		}
		s.log.Infof("клиент с неизвестным идентификатором %q от %s будет зарегистрирован заново", hello.ClientID, conn.RemoteAddr())
	}
	c, err := s.store.CreateAutoClient(hello.Hostname)
	if err != nil {
		s.log.Errorf("регистрация клиента с %s: %v", conn.RemoteAddr(), err)
		return nil, "не удалось зарегистрировать клиента"
	}
	s.log.Infof("зарегистрирован новый клиент %s (%q) с %s", c.ID, c.Name, conn.RemoteAddr())
	return c, ""
}

// remoteIPv4 возвращает IPv4-адрес удалённой стороны TCP-соединения (для
// IPv4-mapped IPv6 вида ::ffff:10.0.0.5 — именно IPv4). Если адрес не IPv4,
// возвращается пустая строка.
func remoteIPv4(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	host := addr.String()
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return v4.String()
		}
	}
	return ""
}

func writeHelloAck(w io.Writer, ack protocol.HelloAck) {
	_ = protocol.WriteMessage(w, nil, ack)
}

func (s *Server) getConn(clientID string) *agentConn {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	return s.conns[clientID]
}

func (s *Server) kickClient(clientID string) {
	if ac := s.getConn(clientID); ac != nil {
		select {
		case ac.kick <- struct{}{}:
		default:
		}
	}
}

// idlePollInterval — интервал опроса подключённого клиента, когда у него нет
// активных или ожидающих запусков. Новые запуски будят клиента немедленно
// через kickClient, поэтому в покое частый опрос не нужен. Значение должно
// оставаться меньше минимального таймаута чтения канала управления у клиента
// (30 с), иначе клиент решит, что соединение потеряно.
const idlePollInterval = 10 * time.Second

func (s *Server) pollLoop(ac *agentConn) {
	poll := func() bool {
		ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
		defer cancel()
		var st protocol.StatusResult
		if err := ac.Call(ctx, protocol.MethodStatus, nil, &st); err != nil {
			ac.close(err)
			return false
		}
		if s.ctx.Err() != nil {
			return false
		}
		s.processStatus(ac, &st)
		return !ac.isClosed()
	}
	fast := s.cfg.PollInterval
	if fast <= 0 {
		fast = time.Second
	}
	idle := idlePollInterval
	if fast > idle {
		idle = fast
	}
	nextInterval := func() time.Duration {
		if s.clientHasActiveWork(ac.clientID) {
			return fast
		}
		return idle
	}
	if !poll() {
		return
	}
	timer := time.NewTimer(nextInterval())
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
			if ac.isClosed() {
				return
			}
			if !poll() {
				return
			}
			timer.Reset(nextInterval())
		case <-ac.kick:
			if ac.isClosed() {
				return
			}
			if !poll() {
				return
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(nextInterval())
		case <-ac.done:
			return
		case <-s.ctx.Done():
			return
		}
	}
}

// clientHasActiveWork сообщает, есть ли у клиента активный или ожидающий
// запуск либо идущее обновление, требующие частого опроса статуса.
func (s *Server) clientHasActiveWork(clientID string) bool {
	if _, err := s.store.GetActiveRunForClient(clientID); err == nil {
		return true
	} else if !errors.Is(err, ErrNotFound) {
		return true
	}
	queued, err := s.store.ListQueuedRunsForClient(clientID)
	if err != nil || len(queued) > 0 {
		return true
	}
	if c, err := s.store.GetClient(clientID); err == nil && c.UpdateState == updateStateUpdating {
		return true
	}
	return false
}

// CallClient отправляет запрос управления подключённому клиенту (используется
// веб-API для просмотра файловой системы).
func (s *Server) CallClient(ctx context.Context, clientID, method string, params, result any) error {
	ac := s.getConn(clientID)
	if ac == nil || ac.isClosed() {
		return errors.New("клиент не в сети")
	}
	return ac.Call(ctx, method, params, result)
}

func isTerminalPhase(p string) bool {
	switch p {
	case protocol.PhaseUploaded, protocol.PhaseEmpty, protocol.PhaseError:
		return true
	}
	return false
}

// processStatus согласует состояние запусков на сервере с результатом опроса и
// отправляет последующие команды. Это единственное место, где происходят
// переходы запусков по состоянию клиента.
//
// SSE-уведомление отправляется только при видимом изменении состояния: обычный
// опрос без изменений (клиент простаивает, прогресс не поменялся) не должен
// заставлять веб-интерфейс постоянно перерисовываться.
func (s *Server) processStatus(ac *agentConn, st *protocol.StatusResult) {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	cid := ac.clientID
	client, err := s.store.GetClient(cid)
	if err != nil || !client.Enabled {
		ac.close(errors.New("клиент отключён или удалён"))
		return
	}
	rs := st.Run
	errText := ""
	if rs != nil && rs.Phase == protocol.PhaseError {
		errText = rs.Error
	}
	changed := client.LastError != errText
	_ = s.store.UpdateClientPoll(cid, errText)
	if s.syncClientUpdateLocked(client, st) {
		changed = true
	}

	active, err := s.store.GetActiveRunForClient(cid)
	if err != nil {
		active = nil
	}
	if active == nil {
		if rs != nil {
			reason := "failed"
			if a, err := s.store.GetArchiveByRun(rs.RunID); err == nil && a.DeletedAt == 0 {
				reason = "already_published"
			}
			s.sendAck(ac, rs.RunID, reason)
			changed = true
		} else if client.UpdateState == updateStateUpdating {
			// Пока клиент обновляется, новые запуски не выдаём: они остаются в
			// очереди и будут отправлены после перезапуска с новой версией.
		} else if s.dispatchNextLocked(ac, client) {
			changed = true
		} else if s.maybeStartClientUpdateLocked(ac, client) {
			changed = true
		}
		if changed {
			s.broadcast()
		}
		return
	}
	if rs == nil {
		if s.handleMissingRunLocked(ac, active) {
			changed = true
		}
		if changed {
			s.broadcast()
		}
		return
	}
	if rs.RunID != active.ID {
		if isTerminalPhase(rs.Phase) {
			reason := "failed"
			if a, err := s.store.GetArchiveByRun(rs.RunID); err == nil && a.DeletedAt == 0 {
				reason = "already_published"
			}
			s.sendAck(ac, rs.RunID, reason)
		} else {
			s.log.Warnf("клиент %s сообщает о запуске %s, но активный запуск сервера — %s", cid, rs.RunID, active.ID)
		}
		if changed {
			s.broadcast()
		}
		return
	}
	switch rs.Phase {
	case protocol.PhaseScanning, protocol.PhaseArchiving:
		if s.updateRunStateIfChanged(active, "running", rs.Phase, rs.Progress, rs.Warnings) {
			changed = true
		}
	case protocol.PhaseArchiveReady:
		if active.UploadID == "" {
			if !s.uploadSlotAvailableLocked() {
				// Лимит одновременных загрузок исчерпан: запуск ждёт в очереди и
				// получит команду upload на следующем опросе.
				if s.updateRunStateIfChanged(active, "upload_pending", rs.Phase, rs.Progress, rs.Warnings) {
					changed = true
				}
				break
			}
			up, err := s.createUploadSessionLocked(active, rs)
			if err != nil {
				s.failRunLocked(ac, active, "не удалось создать сеанс загрузки: "+err.Error(), rs)
				changed = true
				break
			}
			active.UploadID = up.ID
			active.Status = "upload_pending"
			_ = s.store.UpdateRunState(active.ID, "upload_pending", rs.Phase, rs.Progress, "", rs.Warnings, true)
			s.sendUploadCmd(ac, active, up, 0)
			changed = true
		} else {
			up, err := s.store.GetUpload(active.UploadID)
			if err != nil {
				s.failRunLocked(ac, active, "сеанс загрузки отсутствует: "+err.Error(), rs)
				changed = true
				break
			}
			switch up.State {
			case "published":
				s.sendAck(ac, active.ID, "published")
			case "verified":
				// Публикация выполняется или будет повторена восстановлением.
				if s.updateRunStateIfChanged(active, "verifying", rs.Phase, rs.Progress, rs.Warnings) {
					changed = true
				}
			case "failed":
				_ = s.store.FinishRun(active.ID, "failed", protocol.PhaseError, up.Error, rs.Warnings, rs.Progress)
				s.sendAck(ac, active.ID, "failed")
				changed = true
			default:
				if s.updateRunStateIfChanged(active, "upload_pending", rs.Phase, rs.Progress, rs.Warnings) {
					changed = true
				}
				s.sendUploadCmd(ac, active, up, up.CommittedOffset)
			}
		}
	case protocol.PhaseUploading:
		if active.UploadID == "" {
			s.failRunLocked(ac, active, "клиент начал загрузку без команды upload", rs)
			changed = true
			break
		}
		if s.updateRunStateIfChanged(active, "running", rs.Phase, rs.Progress, rs.Warnings) {
			changed = true
		}
	case protocol.PhaseUploaded:
		up, err := s.store.GetUpload(active.UploadID)
		if err == nil && up.State == "published" {
			s.sendAck(ac, active.ID, "published")
		} else if err == nil && up.State == "failed" {
			_ = s.store.FinishRun(active.ID, "failed", protocol.PhaseError, up.Error, rs.Warnings, rs.Progress)
			s.sendAck(ac, active.ID, "failed")
			changed = true
		} else if s.updateRunStateIfChanged(active, "verifying", rs.Phase, rs.Progress, rs.Warnings) {
			changed = true
		}
	case protocol.PhaseEmpty:
		_ = s.store.FinishRun(active.ID, "empty", protocol.PhaseEmpty, "", rs.Warnings, rs.Progress)
		s.sendAck(ac, active.ID, "empty")
		changed = true
	case protocol.PhaseError:
		msg := rs.Error
		if msg == "" {
			msg = "клиент сообщил об ошибке"
		}
		if active.UploadID != "" {
			if up, err := s.store.GetUpload(active.UploadID); err == nil && (up.State == "receiving" || up.State == "uploaded" || up.State == "verified") {
				// Запуск с ошибкой никогда не должен быть опубликован позже
				// восстановлением.
				_ = s.store.SetUploadState(up.ID, "failed", "", "", "запуск завершился ошибкой: "+msg)
				_ = os.Remove(up.PartPath)
				_ = os.Remove(up.ManifestPath)
			}
		}
		_ = s.store.FinishRun(active.ID, "failed", protocol.PhaseError, msg, rs.Warnings, rs.Progress)
		if strings.HasPrefix(msg, "baseline_missing") {
			_ = s.store.SetJobForceFull(active.JobID, true)
		}
		s.sendAck(ac, active.ID, "failed")
		changed = true
	default:
		s.log.Warnf("клиент %s сообщил о неизвестной фазе %q для запуска %s", cid, rs.Phase, active.ID)
	}
	if changed {
		s.broadcast()
	}
}

// defaultUploadConcurrency — число одновременных загрузок архивов на сервер по
// умолчанию.
const defaultUploadConcurrency = 5

// uploadSlotAvailableLocked сообщает, можно ли начать ещё одну загрузку архива:
// число активных загрузок должно быть меньше лимита. Вызывающий должен держать
// pollMu.
func (s *Server) uploadSlotAvailableLocked() bool {
	n, err := s.store.CountActiveUploads(nowMs(), offlineSkipAfter.Milliseconds())
	if err != nil {
		s.log.Warnf("подсчёт активных загрузок: %v", err)
		return false
	}
	return n < s.cfg.UploadConcurrency
}

// updateRunStateIfChanged обновляет состояние запуска и сообщает, изменилось
// ли что-либо по сравнению с сохранённым состоянием.
func (s *Server) updateRunStateIfChanged(r *Run, status, phase string, progress protocol.RunProgress, warnings []string) bool {
	if r.Status == status && r.Phase == phase && r.Progress == progress && r.Error == "" && sameStringSlices(r.Warnings, warnings) {
		return false
	}
	_ = s.store.UpdateRunState(r.ID, status, phase, progress, "", warnings, true)
	return true
}

func sameStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// handleMissingRunLocked возвращает true, если состояние запуска изменилось
// так, что это нужно отразить в интерфейсе.
func (s *Server) handleMissingRunLocked(ac *agentConn, active *Run) bool {
	switch active.Status {
	case "dispatched":
		if active.PollMisses >= 3 {
			_ = s.store.FinishRun(active.ID, "failed", protocol.PhaseError, "клиент не начал запуск после повторных команд", nil, protocol.RunProgress{})
			return true
		}
		_ = s.store.SetRunPollMisses(active.ID, active.PollMisses+1)
		var p protocol.StartRunParams
		if err := json.Unmarshal([]byte(active.ParamsJSON), &p); err != nil {
			_ = s.store.FinishRun(active.ID, "failed", protocol.PhaseError, "сохранённые параметры запуска повреждены", nil, protocol.RunProgress{})
			return true
		}
		ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
		err := ac.Call(ctx, protocol.MethodStartRun, p, nil)
		cancel()
		if err != nil {
			var re *remoteError
			if errors.As(err, &re) {
				_ = s.store.FinishRun(active.ID, "failed", protocol.PhaseError, "клиент отклонил повторную команду запуска: "+re.msg, nil, protocol.RunProgress{})
				return true
			}
		}
	case "running", "upload_pending":
		if active.PollMisses >= 3 {
			_ = s.store.FinishRun(active.ID, "failed", protocol.PhaseError, "клиент потерял состояние запуска (перезапущен с очищенным рабочим каталогом или запуск был прерван)", nil, protocol.RunProgress{})
			s.sendAck(ac, active.ID, "failed")
			return true
		}
		_ = s.store.SetRunPollMisses(active.ID, active.PollMisses+1)
	case "verifying":
		// HTTP-финализация ещё выполняется или будет повторена восстановлением.
	}
	return false
}

func (s *Server) sendAck(ac *agentConn, runID, reason string) {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if err := ac.Call(ctx, protocol.MethodAckRun, protocol.AckRunParams{RunID: runID, Reason: reason}, nil); err != nil {
		s.log.Warnf("ack_run %s (%s): %v", runID, reason, err)
	}
}

func (s *Server) sendUploadCmd(ac *agentConn, run *Run, up *Upload, offset int64) {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	p := protocol.UploadParams{RunID: run.ID, UploadID: up.ID, Offset: offset, ChunkBytes: transfer.DefaultChunk}
	var ack protocol.UploadAck
	if err := ac.Call(ctx, protocol.MethodUpload, p, &ack); err != nil {
		var re *remoteError
		if errors.As(err, &re) {
			// Клиент отклонил команду загрузки: повтор той же команды не поможет,
			// пока запуск находится в текущей фазе.
			s.log.Warnf("команда загрузки для запуска %s отклонена: %s", run.ID, re.msg)
			_ = s.store.FinishRun(run.ID, "failed", protocol.PhaseError, "клиент отклонил команду загрузки: "+re.msg, nil, protocol.RunProgress{})
			s.sendAck(ac, run.ID, "failed")
		} else {
			s.log.Warnf("команда загрузки для запуска %s: %v", run.ID, err)
		}
	}
}

func (s *Server) failRunLocked(ac *agentConn, run *Run, msg string, rs *protocol.RunStatus) {
	var prog protocol.RunProgress
	var warnings []string
	if rs != nil {
		prog = rs.Progress
		warnings = rs.Warnings
	}
	_ = s.store.FinishRun(run.ID, "failed", protocol.PhaseError, msg, warnings, prog)
	s.sendAck(ac, run.ID, "failed")
}

func (s *Server) createUploadSessionLocked(run *Run, rs *protocol.RunStatus) (*Upload, error) {
	if rs.ArchiveSize <= 0 {
		return nil, fmt.Errorf("некорректный размер архива %d", rs.ArchiveSize)
	}
	if err := transfer.ValidateArchiveSize(rs.ArchiveSize); err != nil {
		return nil, err
	}
	id := newID("u")
	rel := archiveRelPath(run.ClientID, run.JobID, run.ArchiveID, run.Type, time.Now())
	up := &Upload{
		ID: id, ClientID: run.ClientID, RunID: run.ID, ArchiveID: run.ArchiveID, JobID: run.JobID,
		State:        "receiving",
		PartPath:     filepath.Join(s.uploadsDir, id+".part"),
		ManifestPath: filepath.Join(s.uploadsDir, id+".manifest.json.gz"),
		FinalPath:    filepath.Join(s.archivesDir, filepath.FromSlash(rel)),
		ExpectedSize: rs.ArchiveSize,
		SHA256:       rs.ArchiveSHA256,
	}
	if err := s.store.CreateUpload(up); err != nil {
		return nil, err
	}
	if err := s.store.UpdateRunUploadID(run.ID, id, "upload_pending"); err != nil {
		return nil, err
	}
	run.UploadID = id
	s.log.Infof("создан сеанс загрузки %s для запуска %s (%d байт)", id, run.ID, rs.ArchiveSize)
	return up, nil
}

// dispatchNextLocked отправляет агенту самый старый запуск клиента из очереди
// и возвращает true, если состояние какого-либо запуска изменилось.
func (s *Server) dispatchNextLocked(ac *agentConn, client *Client) bool {
	queued, err := s.store.ListQueuedRunsForClient(client.ID)
	if err != nil {
		s.log.Errorf("список запусков в очереди: %v", err)
		return false
	}
	changed := false
	for _, r := range queued {
		job, err := s.store.GetJob(r.JobID)
		if err != nil || !job.Enabled {
			_ = s.store.FinishRun(r.ID, "failed", protocol.PhaseError, "задание отключено или удалено", nil, protocol.RunProgress{})
			changed = true
			continue
		}
		params, err := s.planRunLocked(client, job)
		if err != nil {
			s.log.Errorf("планирование запуска %s: %v", r.ID, err)
			_ = s.store.FinishRun(r.ID, "failed", protocol.PhaseError, "не удалось спланировать запуск: "+err.Error(), nil, protocol.RunProgress{})
			changed = true
			continue
		}
		params.RunID = r.ID
		r.Type = params.Type
		r.ArchiveID = params.ArchiveID
		r.BaseArchiveID = params.BaseArchiveID
		r.ParamsJSON = jsonStr(params)
		r.DispatchedAt = nowMs()
		if err := s.store.UpdateRunDispatch(r); err != nil {
			s.log.Errorf("отправка запуска %s: %v", r.ID, err)
			return changed
		}
		changed = true
		ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
		var res protocol.StartRunResult
		err = ac.Call(ctx, protocol.MethodStartRun, params, &res)
		cancel()
		if err != nil {
			var re *remoteError
			if errors.As(err, &re) {
				s.log.Warnf("клиент %s отклонил запуск %s: %s", client.ID, r.ID, re.msg)
				_ = s.store.FinishRun(r.ID, "failed", protocol.PhaseError, "клиент отклонил запуск: "+re.msg, nil, protocol.RunProgress{})
				continue
			}
			// Сбой соединения: запуск остаётся отправленным, а команда будет
			// повторена после переподключения (идемпотентность по ID запуска).
			s.log.Warnf("отправка start_run %s: %v", r.ID, err)
			return changed
		}
		s.log.Infof("запуск %s отправлен клиенту %s: задание %s, тип %s, архив %s", r.ID, client.ID, job.ID, params.Type, params.ArchiveID)
		return changed
	}
	return changed
}

// weekendFullWindowStartHour — час начала окна создания полных архивов в
// пятницу по локальному времени сервера. Окно длится до конца воскресенья.
const weekendFullWindowStartHour = 18

// minWeekendFullMaxDiff — минимальное число diff-архивов в группе, при котором
// заданию доступна опция создания полных архивов в выходные.
const minWeekendFullMaxDiff = 5

// inWeekendFullWindow сообщает, попадает ли момент t в окно создания полных
// архивов: пятница с 18:00, суббота и воскресенье целиком.
func inWeekendFullWindow(t time.Time) bool {
	switch t.Weekday() {
	case time.Saturday, time.Sunday:
		return true
	case time.Friday:
		return t.Hour() >= weekendFullWindowStartHour
	}
	return false
}

// chooseArchiveType выбирает full или diff для запуска задания. Если задание
// разрешает полные архивы только в выходные, исчерпанный MaxDiff в будни не
// приводит к полному архиву: diff продолжается до ближайших выходных.
func chooseArchiveType(job *Job, latestFull *Archive, diffsInGroup int, now time.Time) (typ, baseID string) {
	weekendOnly := job.FullOnWeekend && job.MaxDiff >= minWeekendFullMaxDiff
	allowDiff := job.MaxDiff > 0 && !job.ForceFull && latestFull != nil &&
		(diffsInGroup < job.MaxDiff || (weekendOnly && !inWeekendFullWindow(now)))
	if allowDiff {
		return protocol.ArchiveDiff, latestFull.ID
	}
	return protocol.ArchiveFull, ""
}

// planRunLocked определяет тип архива на сервере в момент отправки команды.
func (s *Server) planRunLocked(client *Client, job *Job) (protocol.StartRunParams, error) {
	archives, err := s.store.ListActiveArchivesByJob(job.ID)
	if err != nil {
		return protocol.StartRunParams{}, err
	}
	var latestFull *Archive
	var fullIDs []string
	diffsInGroup := 0
	for _, a := range archives {
		if a.Type == protocol.ArchiveFull {
			latestFull = a
			fullIDs = append(fullIDs, a.ID)
			diffsInGroup = 0
		} else if latestFull != nil && a.BaseArchiveID == latestFull.ID && a.PublishedSeq > latestFull.PublishedSeq {
			diffsInGroup++
		}
	}
	typ, baseID := chooseArchiveType(job, latestFull, diffsInGroup, time.Now())
	deepVerify := false
	if typ == protocol.ArchiveDiff && job.DeepVerifyEvery > 0 && (diffsInGroup+1)%job.DeepVerifyEvery == 0 {
		deepVerify = true
	}
	archiveID := newID("a")
	// KeepBaseIDs сообщает клиенту, какие базовые снимки сохранить после
	// публикации этого запуска. После публикации нового полного архива
	// ротация оставляет не более MaxFull групп, поэтому сохраняются только
	// новейшие MaxFull-1 существующих полных архивов плюс новый полный.
	keep := []string{}
	if typ == protocol.ArchiveFull {
		start := len(fullIDs) - (job.MaxFull - 1)
		if start < 0 {
			start = 0
		}
		keep = append(keep, fullIDs[start:]...)
		keep = append(keep, archiveID)
	}
	windows := client.OS == "windows"
	if client.OS == "" {
		for _, f := range job.Folders {
			if len(f) >= 2 && f[1] == ':' {
				windows = true
			}
		}
	}
	p := protocol.StartRunParams{
		RunID: "", JobID: job.ID, JobName: job.Name, Type: typ, ArchiveID: archiveID,
		BaseArchiveID: baseID,
		Folders:       append([]string(nil), job.Folders...),
		ExcludeMasks:  append([]string(nil), job.ExcludeMasks...),
		ExcludePaths:  append([]string(nil), job.ExcludePaths...),
		Preset:        job.Preset, DeepVerify: deepVerify,
		KeepBaseIDs: keep, Windows: windows,
	}
	return p, nil
}

// archiveFileName формирует имя архива на диске.
func archiveFileName(archiveID, typ string, t time.Time) string {
	return fmt.Sprintf("%s_%s_%s.rbz", t.UTC().Format("20060102-150405"), archiveID, typ)
}

// archiveRelPath возвращает путь хранения со слэшами относительно каталога
// архивов.
func archiveRelPath(clientID, jobID, archiveID, typ string, t time.Time) string {
	return path.Join(clientID, jobID, archiveFileName(archiveID, typ, t))
}
