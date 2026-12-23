package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"remotebackup/internal/protocol"
	"remotebackup/internal/transfer"
)

type fatalError struct{ msg string }

func (e *fatalError) Error() string { return e.msg }

func fatalf(format string, args ...any) error { return &fatalError{msg: fmt.Sprintf(format, args...)} }

func isFatal(err error) bool {
	var fe *fatalError
	return errors.As(err, &fe)
}

const (
	// uploadWriteIdleTimeout ограничивает простой при записи в сокет: если
	// сервер перестал принимать данные, запрос прерывается и возобновляется с
	// подтверждённого смещения вместо бесконечного ожидания.
	uploadWriteIdleTimeout = 60 * time.Second
	// uploadResponseTimeout ограничивает ожидание заголовков ответа после того,
	// как тело запроса полностью отправлено (манифест, дозапись, статус).
	uploadResponseTimeout = 90 * time.Second
	// uploadResumeDelay — пауза перед запросом подтверждённого смещения после
	// обрыва передачи архива.
	uploadResumeDelay = 2 * time.Second
)

type uploadTimeouts struct {
	dial           time.Duration
	writeIdle      time.Duration
	responseHeader time.Duration
}

type httpUploadClient struct {
	baseURL  string
	clientID func() string
	// http обслуживает манифест, статус и дозапись архива: здесь важен
	// ограниченный ответ сервера.
	http *http.Client
	// httpComplete обслуживает запрос завершения: сервер синхронно проверяет
	// SHA-256 всего архива, что для сверхбольших архивов может занимать долго,
	// поэтому ожидание ответа здесь не ограничивается коротким таймаутом.
	httpComplete *http.Client
	log          *log.Logger
	backoff      func(int) time.Duration
	resumeDelay  time.Duration
}

// writeDeadlineConn обновляет срок записи перед каждой операцией Write.
// Долгая передача архива при этом не ограничивается: пока данные уходят в
// сокет, срок продлевается; срабатывает только простой при записи.
type writeDeadlineConn struct {
	net.Conn
	timeout time.Duration
}

func (c *writeDeadlineConn) Write(p []byte) (int, error) {
	if c.timeout > 0 {
		_ = c.Conn.SetWriteDeadline(time.Now().Add(c.timeout))
	}
	return c.Conn.Write(p)
}

func newUploadTransport(t uploadTimeouts, responseHeader time.Duration) *http.Transport {
	dialer := &net.Dialer{Timeout: t.dial, KeepAlive: 30 * time.Second}
	// Обычный HTTP на порту агента; без TLS и сертификатов.
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &writeDeadlineConn{Conn: conn, timeout: t.writeIdle}, nil
		},
		ResponseHeaderTimeout: responseHeader,
		ExpectContinueTimeout: 2 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		DisableCompression:    true,
	}
}

func newHTTPUploadClient(cfg Config, clientID func() string) *httpUploadClient {
	return newHTTPUploadClientWith(cfg, clientID, uploadTimeouts{
		dial:           15 * time.Second,
		writeIdle:      uploadWriteIdleTimeout,
		responseHeader: uploadResponseTimeout,
	}, backoff, uploadResumeDelay)
}

func newHTTPUploadClientWith(cfg Config, clientID func() string, t uploadTimeouts, backoffFn func(int) time.Duration, resumeDelay time.Duration) *httpUploadClient {
	host := cfg.Server
	if i := strings.Index(host, "://"); i >= 0 {
		host = host[i+3:]
	}
	host = strings.TrimRight(host, "/")
	logger := cfg.Log
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	if backoffFn == nil {
		backoffFn = backoff
	}
	if resumeDelay <= 0 {
		resumeDelay = uploadResumeDelay
	}
	return &httpUploadClient{
		baseURL:      "http://" + host,
		clientID:     clientID,
		http:         &http.Client{Transport: newUploadTransport(t, t.responseHeader)},
		httpComplete: &http.Client{Transport: newUploadTransport(t, 0)},
		log:          logger,
		backoff:      backoffFn,
		resumeDelay:  resumeDelay,
	}
}

func (c *httpUploadClient) newRequest(ctx context.Context, method, url string, body io.Reader, contentLen int64) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	// Личность клиента подтверждается назначенным сервером идентификатором в
	// заголовке X-Client-ID (токенов нет).
	id := ""
	if c.clientID != nil {
		id = c.clientID()
	}
	if id == "" {
		return nil, fatalf("идентификатор клиента ещё не назначен сервером")
	}
	req.Header.Set("X-Client-ID", id)
	if contentLen >= 0 {
		req.ContentLength = contentLen
	}
	return req, nil
}

func readUploadError(resp *http.Response) protocol.UploadError {
	var ue protocol.UploadError
	limited, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	_ = json.Unmarshal(limited, &ue)
	if ue.Error == "" {
		ue.Error = strings.TrimSpace(string(limited))
		if ue.Error == "" {
			ue.Error = resp.Status
		}
	}
	if ue.Code == "" {
		ue.Code = resp.Status
	}
	return ue
}

func transientStatus(code int) bool {
	return code >= 500 && code != http.StatusInsufficientStorage
}

// uploadManifest загружает gzip-манифест. Операция идемпотентна на сервере.
func (c *httpUploadClient) uploadManifest(ctx context.Context, uploadID, manifestPath, manifestSHA string) error {
	serverErrors := 0
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := c.uploadManifestOnce(ctx, uploadID, manifestPath, manifestSHA)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if isFatal(err) {
			return err
		}
		if isServerError(err) {
			// Устойчивая 500-я ошибка сервера (например, нет доступа к каталогу
			// загрузок) не должна навсегда оставлять запуск в фазе загрузки.
			serverErrors++
			if serverErrors >= 5 {
				return fatalf("манифест не принят сервером после %d попыток: %v", serverErrors, err)
			}
		}
		c.log.Printf("загрузка манифеста %s: временная ошибка: %v; повтор", uploadID, err)
		if !sleepCtx(ctx, c.backoff(attempt)) {
			return ctx.Err()
		}
	}
}

func (c *httpUploadClient) uploadManifestOnce(ctx context.Context, uploadID, manifestPath, manifestSHA string) error {
	f, err := os.Open(manifestPath)
	if err != nil {
		return fatalf("открытие манифеста: %v", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return fatalf("получение размера манифеста: %v", err)
	}
	url := c.baseURL + "/agent/upload/" + uploadID + "/manifest"
	req, err := c.newRequest(ctx, http.MethodPut, url, f, fi.Size())
	if err != nil {
		return err
	}
	req.Header.Set("X-Manifest-SHA256", manifestSHA)
	req.Header.Set("Content-Type", "application/gzip")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	switch {
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent:
		return nil
	case resp.StatusCode == http.StatusInsufficientStorage:
		ue := readUploadError(resp)
		return fatalf("на сервере недостаточно места на диске: %s", ue.Error)
	case transientStatus(resp.StatusCode):
		ue := readUploadError(resp)
		return &serverError{msg: fmt.Sprintf("сервер вернул %s: %s", resp.Status, ue.Error)}
	default:
		ue := readUploadError(resp)
		return fatalf("манифест отклонён (%s): %s", ue.Code, ue.Error)
	}
}

// getOffset запрашивает у сервера подтверждённое смещение сеанса загрузки.
func (c *httpUploadClient) getOffset(ctx context.Context, uploadID string) (int64, error) {
	url := c.baseURL + "/agent/upload/" + uploadID + "/status"
	req, err := c.newRequest(ctx, http.MethodGet, url, nil, -1)
	if err != nil {
		return 0, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		var st protocol.UploadStatusResponse
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&st); err != nil {
			return 0, fmt.Errorf("разбор статуса загрузки: %w", err)
		}
		return st.Offset, nil
	}
	ue := readUploadError(resp)
	if transientStatus(resp.StatusCode) {
		return 0, fmt.Errorf("сервер вернул %s", resp.Status)
	}
	return 0, fatalf("статус загрузки отклонён (%s): %s", ue.Code, ue.Error)
}

type countingReader struct {
	r    io.Reader
	base int64
	read int64
	prog *transfer.Progress
}

func (cr *countingReader) Read(p []byte) (int, error) {
	n, err := cr.r.Read(p)
	if n > 0 {
		cr.read += int64(n)
		cr.prog.Set(cr.base + cr.read)
	}
	return n, err
}

// uploadArchiveOnce отправляет остаток архива одним потоковым запросом.
// Возвращает новое подтверждённое смещение. Ответ 409 возвращает серверное
// смещение с ошибкой nil, чтобы вызывающий продолжил с него.
func (c *httpUploadClient) uploadArchiveOnce(ctx context.Context, uploadID, archivePath string, size, offset int64, prog *transfer.Progress) (int64, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return offset, fatalf("открытие архива: %v", err)
	}
	defer f.Close()
	if offset < 0 || offset > size {
		return offset, fatalf("некорректное смещение возобновления %d для размера архива %d", offset, size)
	}
	if offset == size {
		return size, nil
	}
	section := io.NewSectionReader(f, offset, size-offset)
	body := &countingReader{r: section, base: offset, prog: prog}
	url := fmt.Sprintf("%s/agent/upload/%s?offset=%d", c.baseURL, uploadID, offset)
	req, err := c.newRequest(ctx, http.MethodPut, url, body, size-offset)
	if err != nil {
		return offset, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		return offset, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
		var out struct {
			Offset int64 `json:"offset"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&out); err != nil {
			return offset, fmt.Errorf("разбор ответа загрузки: %w", err)
		}
		if out.Offset < offset || out.Offset > size {
			return offset, fatalf("сервер вернул некорректное подтверждённое смещение %d (отправлено с %d, размер %d)", out.Offset, offset, size)
		}
		return out.Offset, nil
	case resp.StatusCode == http.StatusConflict:
		ue := readUploadError(resp)
		if ue.Offset < 0 || ue.Offset > size {
			return offset, fatalf("сервер запросил некорректное смещение возобновления %d", ue.Offset)
		}
		return ue.Offset, nil
	case resp.StatusCode == http.StatusInsufficientStorage:
		ue := readUploadError(resp)
		return offset, fatalf("на сервере недостаточно места на диске: %s", ue.Error)
	case transientStatus(resp.StatusCode):
		ue := readUploadError(resp)
		return offset, &serverError{msg: fmt.Sprintf("сервер вернул %s: %s", resp.Status, ue.Error)}
	default:
		ue := readUploadError(resp)
		return offset, fatalf("загрузка отклонена (%s): %s", ue.Code, ue.Error)
	}
}

func (c *httpUploadClient) complete(ctx context.Context, uploadID, sha string, size int64) error {
	body, _ := json.Marshal(protocol.CompleteRequest{SHA256: sha, Size: size})
	serverErrors := 0
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := c.completeOnce(ctx, uploadID, body)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if isFatal(err) {
			return err
		}
		if isServerError(err) {
			serverErrors++
			if serverErrors >= 5 {
				return fatalf("сервер не подтвердил завершение загрузки после %d попыток: %v", serverErrors, err)
			}
		}
		c.log.Printf("завершение загрузки %s: временная ошибка: %v; повтор", uploadID, err)
		if !sleepCtx(ctx, c.backoff(attempt)) {
			return ctx.Err()
		}
	}
}

type serverError struct{ msg string }

func (e *serverError) Error() string { return e.msg }
func isServerError(err error) bool {
	var se *serverError
	return errors.As(err, &se)
}

func (c *httpUploadClient) completeOnce(ctx context.Context, uploadID string, body []byte) error {
	url := c.baseURL + "/agent/upload/" + uploadID + "/complete"
	req, err := c.newRequest(ctx, http.MethodPost, url, bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpComplete.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		var cr protocol.CompleteResponse
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&cr); err != nil {
			return &serverError{msg: fmt.Sprintf("разбор ответа complete: %v", err)}
		}
		if cr.Status == "published" {
			return nil
		}
		return fatalf("неожиданное состояние загрузки %q", cr.Status)
	}
	ue := readUploadError(resp)
	if transientStatus(resp.StatusCode) {
		return &serverError{msg: fmt.Sprintf("сервер вернул %s: %s", resp.Status, ue.Error)}
	}
	return fatalf("архив отклонён (%s): %s", ue.Code, ue.Error)
}

// uploadAll выполняет всю загрузку после команды upload: манифест,
// возобновляемую передачу архива и запрос завершения.
func (c *httpUploadClient) uploadAll(ctx context.Context, uploadID, archivePath, manifestPath, sha, manifestSHA string, size, startOffset int64, prog *transfer.Progress) error {
	c.log.Printf("загрузка %s: отправка манифеста", uploadID)
	if err := c.uploadManifest(ctx, uploadID, manifestPath, manifestSHA); err != nil {
		return err
	}
	c.log.Printf("загрузка %s: манифест принят", uploadID)
	offset := startOffset
	prog.Set(offset)
	if offset > 0 {
		c.log.Printf("загрузка %s: возобновление архива со смещения %d из %d", uploadID, offset, size)
	}
	serverErrors := 0
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		newOffset, err := c.uploadArchiveOnce(ctx, uploadID, archivePath, size, offset, prog)
		if err == nil {
			if newOffset != offset {
				serverErrors = 0
				offset = newOffset
			} else if offset < size {
				// Успешный ответ без продвижения смещения повторил бы один и
				// тот же запрос бесконечно.
				return fatalf("сервер не принял данные архива на смещении %d", offset)
			}
			if offset >= size {
				break
			}
			continue
		}
		if isFatal(err) {
			return err
		}
		if isServerError(err) {
			serverErrors++
			if serverErrors >= 5 {
				return fatalf("сервер не принял архив на смещении %d после %d попыток: %v", offset, serverErrors, err)
			}
		} else {
			serverErrors = 0
		}
		c.log.Printf("загрузка %s прервана на смещении %d: %v; возобновление", uploadID, offset, err)
		if !sleepCtx(ctx, c.resumeDelay) {
			return ctx.Err()
		}
		// Запрашиваем у сервера надёжно подтверждённое смещение.
		off, serr := c.getOffset(ctx, uploadID)
		if serr != nil {
			if isFatal(serr) {
				return serr
			}
			c.log.Printf("загрузка %s: не удалось запросить подтверждённое смещение: %v", uploadID, serr)
			// Сервер мог подтвердить больше нашего последнего известного
			// смещения до обрыва связи. Повторяем запрос, пока он не ответит;
			// угадывать смещение нельзя.
			continue
		}
		if off != offset {
			serverErrors = 0
		}
		offset = off
	}
	c.log.Printf("загрузка %s: архив передан (%d байт), запрос завершения", uploadID, size)
	return c.complete(ctx, uploadID, sha, size)
}

func backoff(attempt int) time.Duration {
	d := time.Second << uint(min(attempt, 4))
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// startUpload обрабатывает команду upload от сервера. Команда лишь запускает
// передачу; состояние по-прежнему сообщается только в ответ на опросы сервера.
func (a *Agent) startUpload(p protocol.UploadParams) (protocol.UploadAck, error) {
	if p.RunID == "" || p.UploadID == "" {
		return protocol.UploadAck{}, errors.New("upload: требуются run_id и upload_id")
	}
	a.mu.Lock()
	r := a.run
	if r == nil || r.RunID != p.RunID {
		a.mu.Unlock()
		return protocol.UploadAck{}, fmt.Errorf("upload: неизвестный запуск %s", p.RunID)
	}
	switch r.Phase {
	case protocol.PhaseUploaded:
		a.mu.Unlock()
		return protocol.UploadAck{Accepted: true, Phase: r.Phase}, nil
	case protocol.PhaseUploading:
		if r.UploadID == p.UploadID {
			a.mu.Unlock()
			return protocol.UploadAck{Accepted: true, Phase: r.Phase}, nil
		}
		a.mu.Unlock()
		return protocol.UploadAck{}, fmt.Errorf("upload: запуск %s уже загружает сеанс %s", p.RunID, r.UploadID)
	case protocol.PhaseArchiveReady:
	default:
		a.mu.Unlock()
		return protocol.UploadAck{}, fmt.Errorf("upload: запуск %s находится в фазе %s", p.RunID, r.Phase)
	}
	if p.Offset < 0 || p.Offset > r.ArchiveSize {
		off := p.Offset
		a.mu.Unlock()
		return protocol.UploadAck{}, fmt.Errorf("upload: некорректное смещение %d для размера архива %d", off, r.ArchiveSize)
	}
	r.UploadID = p.UploadID
	r.Phase = protocol.PhaseUploading
	r.Detail = "загрузка архива"
	r.Error = ""
	r.UpdatedAt = nowMs()
	a.uploadProg.Reset(p.Offset)
	if a.uploadStop != nil {
		a.uploadStop()
	}
	baseCtx := a.runCtx
	if baseCtx == nil {
		baseCtx = a.ctx
	}
	ctx, cancel := context.WithCancel(baseCtx)
	a.uploadStop = cancel
	a.uploadID = p.UploadID
	if err := a.persistRunLocked(r); err != nil {
		a.cfg.Log.Printf("сохранение состояния запуска: %v", err)
	}
	runID := r.RunID
	archivePath := a.archivePath(r)
	manifestPath := a.manifestPath(runID)
	sha := r.ArchiveSHA256
	msha := r.ManifestSHA256
	size := r.ArchiveSize
	a.mu.Unlock()

	go a.uploadRun(ctx, runID, p.UploadID, archivePath, manifestPath, sha, msha, size, p.Offset)
	a.cfg.Log.Printf("загрузка %s: команда принята для запуска %s, смещение %d из %d байт", p.UploadID, runID, p.Offset, size)
	return protocol.UploadAck{Accepted: true, Phase: protocol.PhaseUploading}, nil
}

// cancelRun обрабатывает команду администратора прервать текущий запуск.
// Сканирование/архивация и загрузка используют контекст запуска и завершаются
// сами; запуск в ожидании команды загрузки переводится в ошибку сразу.
func (a *Agent) cancelRun(p protocol.CancelRunParams) (protocol.CancelRunResult, error) {
	a.mu.Lock()
	r := a.run
	if r == nil || (p.RunID != "" && r.RunID != p.RunID) {
		a.mu.Unlock()
		return protocol.CancelRunResult{Accepted: false}, nil
	}
	a.runCancelled = true
	uploadStop := a.uploadStop
	cancel := a.runCancel
	runID := r.RunID
	phase := r.Phase
	switch r.Phase {
	case protocol.PhaseArchiveReady, protocol.PhaseUploading:
		r.Phase = protocol.PhaseError
		r.Error = "отменено администратором"
		r.Detail = ""
		r.UpdatedAt = nowMs()
		if err := a.persistRunLocked(r); err != nil {
			a.cfg.Log.Printf("сохранение отменённого запуска %s: %v", runID, err)
		}
	case protocol.PhaseScanning, protocol.PhaseArchiving:
		r.Detail = "отмена запуска администратором"
		r.UpdatedAt = nowMs()
	}
	a.mu.Unlock()
	if uploadStop != nil {
		uploadStop()
	}
	if cancel != nil {
		cancel()
	}
	a.cfg.Log.Printf("запуск %s отменён по команде сервера (фаза %s)", runID, phase)
	return protocol.CancelRunResult{Accepted: true, Phase: phase}, nil
}

func (a *Agent) uploadRun(ctx context.Context, runID, uploadID, archivePath, manifestPath, sha, msha string, size, offset int64) {
	err := a.client.uploadAll(ctx, uploadID, archivePath, manifestPath, sha, msha, size, offset, &a.uploadProg)
	if ctx.Err() != nil {
		// Загрузка отменена, потому что запуск подтверждён, отменён
		// администратором или агент останавливается; не перезаписываем
		// подтверждённое состояние.
		a.mutate(runID, true, func(r *runState) {
			if a.runCancelled && r.Phase == protocol.PhaseUploading {
				r.Phase = protocol.PhaseError
				r.Error = "отменено администратором"
				r.Detail = ""
			}
		})
		// ack_run мог попытаться удалить архив, пока файл ещё читался
		// загрузкой (на Windows это невозможно); повторяем очистку после
		// остановки передачи.
		_ = os.RemoveAll(a.runDir(runID))
		a.removeArchiveStaging(runID, archivePath)
		return
	}
	if err != nil {
		a.cfg.Log.Printf("загрузка %s: ошибка: %v", uploadID, err)
		a.mutate(runID, true, func(r *runState) {
			r.Phase = protocol.PhaseError
			r.Error = "загрузка: " + err.Error()
			r.Detail = ""
		})
		return
	}
	a.cfg.Log.Printf("загрузка %s: архив передан, ожидается подтверждение сервера", uploadID)
	a.mutate(runID, true, func(r *runState) {
		r.Phase = protocol.PhaseUploaded
		r.Detail = "загружено, ожидается подтверждение сервера"
		r.Progress.UploadBytes = size
		r.Progress.UploadTotal = size
		r.Error = ""
	})
}

// ackRun очищает завершённый запуск. Для опубликованного полного архива
// ожидающий снимок становится зафиксированной базой, используемой следующими
// дифференциальными запусками. Это единственное место, где снимки переводятся в
// постоянные: локальное состояние никогда не считает архив сохранённым до
// подтверждения публикации сервером.
func (a *Agent) ackRun(p protocol.AckRunParams) (map[string]any, error) {
	a.mu.Lock()
	r := a.run
	if r == nil || r.RunID != p.RunID {
		a.mu.Unlock()
		return map[string]any{"ok": true}, nil
	}
	if a.uploadStop != nil {
		a.uploadStop()
		a.uploadStop = nil
	}
	if a.runCancel != nil {
		a.runCancel()
	}
	a.runCancel = nil
	a.runCtx = nil
	a.runCancelled = false
	published := p.Reason == "published" || p.Reason == "already_published"
	emptyDiff := p.Reason == "empty" && r.Type == protocol.ArchiveDiff
	if published {
		// Полные запуски начинают снимок новой группы; опубликованные diff
		// продвигают снимок цепочки своей базовой полной копии.
		a.commitSnapshotLocked(r)
	} else if emptyDiff {
		// Пустой diff фиксируется, только если он нёс изменения снимка от
		// одних удалений (ожидающий снимок существует); ротации нет.
		if _, err := os.Stat(a.pendingSnapshotPath(r.RunID)); err == nil {
			a.commitSnapshotLocked(r)
		}
	}
	runID := r.RunID
	archivePath := r.ArchivePath
	runDir := a.runDir(runID)
	stateFile := a.stateFile(runID)
	a.run = nil
	a.uploadID = ""
	a.mu.Unlock()
	_ = os.RemoveAll(runDir)
	a.removeArchiveStaging(runID, archivePath)
	_ = os.Remove(stateFile)
	return map[string]any{"ok": true}, nil
}

func (a *Agent) commitSnapshotLocked(r *runState) {
	pending := a.pendingSnapshotPath(r.RunID)
	// Полный архив начинает новую группу, состояние цепочки которой привязано к
	// ID новой полной копии. Опубликованный diff обновляет состояние цепочки
	// своей базовой полной копии.
	snapID := r.ArchiveID
	if r.Type != protocol.ArchiveFull {
		snapID = r.BaseArchiveID
	}
	dst := a.snapshotFile(r.JobID, snapID)
	if _, err := os.Stat(pending); err != nil {
		a.cfg.Log.Printf("фиксация снимка для запуска %s: ожидающий снимок отсутствует: %v", r.RunID, err)
		return
	}
	if err := os.Rename(pending, dst); err != nil {
		a.cfg.Log.Printf("фиксация снимка для запуска %s: %v", r.RunID, err)
		return
	}
	a.cfg.Log.Printf("зафиксирован снимок %s для запуска %s -> %s", r.Type, r.RunID, filepath.Base(dst))
	if r.Type != protocol.ArchiveFull {
		// Diff-запуски только обновляют снимок цепочки группы; очистка старых
		// снимков выполняется при публикации новой полной копии (KeepBaseIDs
		// перечисляет сохраняемые группы).
		return
	}
	keep := map[string]bool{r.ArchiveID: true}
	for _, id := range r.KeepBaseIDs {
		keep[id] = true
	}
	stateDir := filepath.Join(a.cfg.WorkDir, "state")
	prefix := fmt.Sprintf("snap-%s-", r.JobID)
	entries, _ := os.ReadDir(stateDir)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".json.gz") {
			continue
		}
		id := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".json.gz")
		if !keep[id] {
			_ = os.Remove(filepath.Join(stateDir, name))
		}
	}
}
