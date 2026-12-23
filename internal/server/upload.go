package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"remotebackup/internal/archive"
	"remotebackup/internal/manifest"
	"remotebackup/internal/pathutil"
	"remotebackup/internal/protocol"
	"remotebackup/internal/transfer"
)

// partFile — подмножество методов *os.File, используемое при дозаписи данных
// загрузки. В тестах подставляется реализация, возвращающая ENOSPC.
type partFile interface {
	io.WriterAt
	Truncate(size int64) error
	Sync() error
	Close() error
}

func defaultPartOpener(path string) (partFile, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0644)
}

type offsetMismatchError struct{ confirmed int64 }

func (e *offsetMismatchError) Error() string {
	return fmt.Sprintf("смещение не совпадает, сервер подтвердил %d", e.confirmed)
}

type badSizeError struct{ msg string }

func (e *badSizeError) Error() string { return e.msg }

type noSpaceError struct{ err error }

func (e *noSpaceError) Error() string {
	return "на сервере недостаточно места на диске: " + e.err.Error()
}
func (e *noSpaceError) Unwrap() error { return e.err }

func isNoSpace(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no space") || strings.Contains(msg, "disk full") || strings.Contains(msg, "not enough space") || strings.Contains(msg, "insufficient disk")
}

type integrityError struct{ msg string }

func (e *integrityError) Error() string { return e.msg }

// appendStream копирует body в файл .part начиная со смещения offset.
// Подтверждённое смещение фиксируется надёжно в два шага каждые ChunkBytes
// (8 МиБ): сначала fsync файла .part, затем запись нового смещения в БД. Байты
// после последнего подтверждённого смещения отбрасываются при ошибках или
// обрыве связи.
func appendStream(ctx context.Context, upload *Upload, offset int64, body io.Reader, part partFile, commit func(int64) error) (int64, error) {
	if offset < 0 || offset != upload.CommittedOffset {
		return upload.CommittedOffset, &offsetMismatchError{confirmed: upload.CommittedOffset}
	}
	committed := upload.CommittedOffset
	if upload.ExpectedSize > 0 && committed > upload.ExpectedSize {
		return committed, &badSizeError{msg: "подтверждённое смещение превышает ожидаемый размер"}
	}
	buf := make([]byte, 256*1024)
	var chunkDone int64
	truncateToCommitted := func() {
		_ = part.Truncate(committed)
	}
	for {
		if ctx != nil && ctx.Err() != nil {
			truncateToCommitted()
			return committed, ctx.Err()
		}
		n, rerr := body.Read(buf)
		if n > 0 {
			// Проверяем ограничения размера и переполнение до записи в файл.
			pos, aerr := transfer.Add(committed, chunkDone)
			if aerr != nil {
				truncateToCommitted()
				return committed, &badSizeError{msg: "переполнение смещения"}
			}
			end, aerr := transfer.Add(pos, int64(n))
			if aerr != nil {
				truncateToCommitted()
				return committed, &badSizeError{msg: "переполнение смещения"}
			}
			if upload.ExpectedSize > 0 && end > upload.ExpectedSize {
				truncateToCommitted()
				return committed, &badSizeError{msg: fmt.Sprintf("данные превышают ожидаемый размер архива %d", upload.ExpectedSize)}
			}
			if _, werr := part.WriteAt(buf[:n], pos); werr != nil {
				truncateToCommitted()
				if isNoSpace(werr) {
					return committed, &noSpaceError{err: werr}
				}
				return committed, werr
			}
			chunkDone += int64(n)
			if chunkDone >= transfer.DefaultChunk {
				if serr := part.Sync(); serr != nil {
					truncateToCommitted()
					if isNoSpace(serr) {
						return committed, &noSpaceError{err: serr}
					}
					return committed, serr
				}
				newCommitted := committed + chunkDone
				if cerr := commit(newCommitted); cerr != nil {
					truncateToCommitted()
					return committed, fmt.Errorf("запись подтверждённого смещения: %w", cerr)
				}
				committed = newCommitted
				chunkDone = 0
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				break
			}
			truncateToCommitted()
			return committed, rerr
		}
	}
	if chunkDone > 0 {
		if serr := part.Sync(); serr != nil {
			truncateToCommitted()
			if isNoSpace(serr) {
				return committed, &noSpaceError{err: serr}
			}
			return committed, serr
		}
		newCommitted := committed + chunkDone
		if cerr := commit(newCommitted); cerr != nil {
			truncateToCommitted()
			return committed, fmt.Errorf("запись подтверждённого смещения: %w", cerr)
		}
		committed = newCommitted
	}
	return committed, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeUploadErr(w http.ResponseWriter, status int, code, msg string, offset int64) {
	writeJSON(w, status, protocol.UploadError{Error: msg, Code: code, Offset: offset})
}

// clientIDHeader — заголовок, которым клиент предъявляет назначенный сервером
// идентификатор. Токенов нет: в доверенной локальной сети личность клиента
// определяется только этим идентификатором.
const clientIDHeader = "X-Client-ID"

// agentHTTPHandler обслуживает простой HTTP-API загрузки на порту агента.
// Клиент подтверждает личность заголовком X-Client-ID с идентификатором,
// назначенным сервером. Сеансы загрузки привязаны к клиенту-владельцу.
func (s *Server) agentHTTPHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /agent/upload/{id}", s.handleUploadAppend)
	mux.HandleFunc("GET /agent/upload/{id}/status", s.handleUploadStatus)
	mux.HandleFunc("PUT /agent/upload/{id}/manifest", s.handleUploadManifest)
	mux.HandleFunc("POST /agent/upload/{id}/complete", s.handleUploadComplete)
	mux.HandleFunc("GET /agent/client-update/{platform}/{version}", s.handleClientUpdateDownload)
	mux.HandleFunc("GET /agent/restore/{vid}", s.handleRestoreDownload)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.Header.Get(clientIDHeader))
		if id == "" {
			writeUploadErr(w, http.StatusUnauthorized, "unauthorized", "не указан идентификатор клиента (X-Client-ID)", 0)
			return
		}
		client, err := s.store.GetClient(id)
		if err != nil {
			writeUploadErr(w, http.StatusUnauthorized, "unauthorized", "неизвестный идентификатор клиента", 0)
			return
		}
		if !client.Enabled {
			writeUploadErr(w, http.StatusForbidden, "client_disabled", "клиент отключён администратором", 0)
			return
		}
		r.Header.Set(clientIDHeader, client.ID)
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) loadUploadForClient(w http.ResponseWriter, r *http.Request) *Upload {
	id := r.PathValue("id")
	up, err := s.store.GetUpload(id)
	if err != nil {
		writeUploadErr(w, http.StatusNotFound, "not_found", "сеанс загрузки не найден", 0)
		return nil
	}
	clientID := strings.TrimSpace(r.Header.Get(clientIDHeader))
	client, err := s.store.GetClient(up.ClientID)
	if err != nil || !client.Enabled || client.ID != clientID {
		// Не раскрываем, что сеанс существует у другого клиента.
		writeUploadErr(w, http.StatusNotFound, "not_found", "сеанс загрузки не найден", 0)
		return nil
	}
	return up
}

func (s *Server) handleUploadStatus(w http.ResponseWriter, r *http.Request) {
	up := s.loadUploadForClient(w, r)
	if up == nil {
		return
	}
	writeJSON(w, http.StatusOK, protocol.UploadStatusResponse{
		UploadID: up.ID, Offset: up.CommittedOffset, ExpectedSize: up.ExpectedSize, State: up.State,
	})
}

func (s *Server) handleUploadAppend(w http.ResponseWriter, r *http.Request) {
	up := s.loadUploadForClient(w, r)
	if up == nil {
		return
	}
	offsetRaw := r.URL.Query().Get("offset")
	if offsetRaw == "" {
		writeUploadErr(w, http.StatusBadRequest, "bad_offset", "требуется параметр offset", up.CommittedOffset)
		return
	}
	offset, err := transfer.ParseOffset(offsetRaw)
	if err != nil {
		writeUploadErr(w, http.StatusBadRequest, "bad_offset", err.Error(), up.CommittedOffset)
		return
	}
	switch up.State {
	case "published", "verified":
		writeUploadErr(w, http.StatusConflict, "already_uploaded", "загрузка уже полностью принята", up.ExpectedSize)
		return
	case "failed":
		writeUploadErr(w, http.StatusConflict, "failed", up.Error, up.CommittedOffset)
		return
	case "receiving":
	default:
		writeUploadErr(w, http.StatusConflict, up.State, "загрузка не принимает данные", up.CommittedOffset)
		return
	}
	// Приводим файл .part к длине, подтверждённой в базе данных.
	committed := up.CommittedOffset
	if fi, serr := os.Stat(up.PartPath); serr == nil {
		actual := transfer.ResumeOffset(committed, fi.Size())
		if actual != committed {
			if actual < committed {
				// Файл короче БД (неожиданная ситуация): откатываем смещение.
				s.log.Warnf("загрузка %s: файл .part короче подтверждённого смещения (%d < %d), откат", up.ID, fi.Size(), committed)
				if uerr := s.store.UpdateUploadOffset(up.ID, actual); uerr != nil {
					writeUploadErr(w, http.StatusInternalServerError, "storage_error", uerr.Error(), actual)
					return
				}
				committed = actual
				up.CommittedOffset = actual
			}
			if terr := os.Truncate(up.PartPath, committed); terr != nil {
				if isNoSpace(terr) {
					writeUploadErr(w, http.StatusInsufficientStorage, "no_space", terr.Error(), committed)
				} else {
					s.log.Errorf("загрузка %s: не удалось обрезать .part до смещения %d: %v", up.ID, committed, terr)
					writeUploadErr(w, http.StatusInternalServerError, "storage_error", terr.Error(), committed)
				}
				return
			}
		}
	} else if !os.IsNotExist(serr) {
		s.log.Errorf("загрузка %s: не удалось получить сведения о .part: %v", up.ID, serr)
		writeUploadErr(w, http.StatusInternalServerError, "storage_error", serr.Error(), committed)
		return
	}
	if offset != committed {
		writeUploadErr(w, http.StatusConflict, "offset_mismatch", "смещение не совпадает с подтверждённым смещением", committed)
		return
	}
	part, perr := s.partOpener(up.PartPath)
	if perr != nil {
		if isNoSpace(perr) {
			writeUploadErr(w, http.StatusInsufficientStorage, "no_space", perr.Error(), committed)
		} else {
			s.log.Errorf("загрузка %s: не удалось открыть файл .part: %v", up.ID, perr)
			writeUploadErr(w, http.StatusInternalServerError, "storage_error", perr.Error(), committed)
		}
		return
	}
	defer part.Close()
	if committed == 0 {
		s.log.Infof("загрузка %s: приём архива начат с 0 (ожидается %d байт)", up.ID, up.ExpectedSize)
	} else {
		s.log.Infof("загрузка %s: приём архива возобновлён со смещения %d из %d", up.ID, committed, up.ExpectedSize)
	}

	var body io.Reader = r.Body
	if up.ExpectedSize > 0 {
		remaining := up.ExpectedSize - committed
		// Разрешаем один лишний байт, чтобы appendStream сообщил о превышении размера.
		body = io.LimitReader(r.Body, remaining+1)
	}
	finalOffset, aerr := appendStream(r.Context(), up, committed, body, part, func(newOffset int64) error {
		return s.store.UpdateUploadOffset(up.ID, newOffset)
	})
	if aerr != nil {
		var om *offsetMismatchError
		var bs *badSizeError
		var ns *noSpaceError
		switch {
		case errors.As(aerr, &om):
			writeUploadErr(w, http.StatusConflict, "offset_mismatch", om.Error(), om.confirmed)
		case errors.As(aerr, &bs):
			writeUploadErr(w, http.StatusBadRequest, "bad_size", bs.Error(), finalOffset)
		case errors.As(aerr, &ns):
			s.log.Errorf("загрузка %s: диск заполнен на смещении %d: %v", up.ID, finalOffset, aerr)
			writeUploadErr(w, http.StatusInsufficientStorage, "no_space", ns.Error(), finalOffset)
		case r.Context().Err() != nil:
			// Клиент отключился; подтверждённое смещение уже сохранено.
			return
		default:
			if isNoSpace(aerr) {
				writeUploadErr(w, http.StatusInsufficientStorage, "no_space", aerr.Error(), finalOffset)
			} else {
				s.log.Errorf("загрузка %s: ошибка приёма на смещении %d: %v", up.ID, finalOffset, aerr)
				writeUploadErr(w, http.StatusInternalServerError, "transfer_error", aerr.Error(), finalOffset)
			}
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"offset": finalOffset})
}

func (s *Server) handleUploadManifest(w http.ResponseWriter, r *http.Request) {
	up := s.loadUploadForClient(w, r)
	if up == nil {
		return
	}
	if up.State != "receiving" {
		writeUploadErr(w, http.StatusConflict, "bad_state", "загрузка не принимает манифест в состоянии "+up.State, up.CommittedOffset)
		return
	}
	wantSHA := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Manifest-SHA256")))
	if len(wantSHA) != 64 || !isHex(wantSHA) {
		writeUploadErr(w, http.StatusBadRequest, "bad_manifest_hash", "заголовок X-Manifest-SHA256 должен содержать SHA-256 в шестнадцатеричном виде", 0)
		return
	}
	const maxManifest = int64(4) << 30 // 4 ГиБ gzip-манифеста намного больше практических пределов
	tmp := up.ManifestPath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	if err != nil {
		if isNoSpace(err) {
			writeUploadErr(w, http.StatusInsufficientStorage, "no_space", err.Error(), 0)
		} else {
			s.log.Errorf("загрузка %s: не удалось создать временный файл манифеста %s: %v", up.ID, tmp, err)
			writeUploadErr(w, http.StatusInternalServerError, "storage_error", err.Error(), 0)
		}
		return
	}
	h := sha256.New()
	n, cerr := io.Copy(io.MultiWriter(f, h), io.LimitReader(r.Body, maxManifest+1))
	if cerr == nil && n > maxManifest {
		cerr = errors.New("манифест слишком большой")
	}
	if cerr == nil {
		cerr = f.Sync()
	}
	if cerr == nil {
		cerr = f.Close()
	} else {
		f.Close()
	}
	if cerr != nil {
		os.Remove(tmp)
		if isNoSpace(cerr) {
			writeUploadErr(w, http.StatusInsufficientStorage, "no_space", cerr.Error(), 0)
		} else {
			writeUploadErr(w, http.StatusBadRequest, "manifest_upload_failed", cerr.Error(), 0)
		}
		return
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if gotSHA != wantSHA {
		os.Remove(tmp)
		writeUploadErr(w, http.StatusBadRequest, "manifest_integrity", "SHA-256 манифеста не совпадает с X-Manifest-SHA256", 0)
		return
	}
	if err := os.Rename(tmp, up.ManifestPath); err != nil {
		os.Remove(tmp)
		s.log.Errorf("загрузка %s: не удалось сохранить манифест: %v", up.ID, err)
		writeUploadErr(w, http.StatusInternalServerError, "storage_error", err.Error(), 0)
		return
	}
	if err := s.store.UpdateUploadManifest(up.ID, gotSHA); err != nil {
		s.log.Errorf("загрузка %s: не удалось зафиксировать манифест в базе: %v", up.ID, err)
		writeUploadErr(w, http.StatusInternalServerError, "storage_error", err.Error(), 0)
		return
	}
	s.log.Infof("загрузка %s: получен манифест (%d байт)", up.ID, n)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func isHex(s string) bool {
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return len(s) > 0
}

func (s *Server) uploadLock(id string) *sync.Mutex {
	m, _ := s.uploadLocks.LoadOrStore(id, &sync.Mutex{})
	return m.(*sync.Mutex)
}

func (s *Server) handleUploadComplete(w http.ResponseWriter, r *http.Request) {
	up := s.loadUploadForClient(w, r)
	if up == nil {
		return
	}
	var req protocol.CompleteRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeUploadErr(w, http.StatusBadRequest, "bad_request", "некорректное JSON-тело", 0)
		return
	}
	req.SHA256 = strings.ToLower(strings.TrimSpace(req.SHA256))
	if len(req.SHA256) != 64 || !isHex(req.SHA256) {
		writeUploadErr(w, http.StatusBadRequest, "bad_hash", "sha256 должен быть 64-символьной шестнадцатеричной строкой", 0)
		return
	}
	lock := s.uploadLock(up.ID)
	lock.Lock()
	defer lock.Unlock()

	// Перечитываем загрузку под блокировкой конкретного сеанса.
	up, err := s.store.GetUpload(up.ID)
	if err != nil {
		writeUploadErr(w, http.StatusNotFound, "not_found", "сеанс загрузки не найден", 0)
		return
	}
	switch up.State {
	case "published":
		writeJSON(w, http.StatusOK, protocol.CompleteResponse{Status: "published"})
		return
	case "failed":
		writeUploadErr(w, http.StatusConflict, "failed", up.Error, up.CommittedOffset)
		return
	case "receiving":
		if req.Size != up.ExpectedSize {
			writeUploadErr(w, http.StatusBadRequest, "size_mismatch", fmt.Sprintf("заявленный размер %d не совпадает с ожидаемым размером архива %d", req.Size, up.ExpectedSize), up.CommittedOffset)
			return
		}
		if up.CommittedOffset != up.ExpectedSize {
			writeUploadErr(w, http.StatusConflict, "incomplete", fmt.Sprintf("получено только %d из %d байт", up.CommittedOffset, up.ExpectedSize), up.CommittedOffset)
			return
		}
		if up.SHA256 != "" && up.SHA256 != req.SHA256 {
			s.failUpload(up, "SHA-256 архива не совпадает с хешем, сообщённым клиентом")
			writeUploadErr(w, http.StatusUnprocessableEntity, "integrity", "несовпадение SHA-256 архива", up.CommittedOffset)
			return
		}
		partHash, err := sha256FileStream(up.PartPath)
		if err != nil {
			writeUploadErr(w, http.StatusInternalServerError, "storage_error", "хеширование архива: "+err.Error(), up.CommittedOffset)
			return
		}
		if partHash != req.SHA256 {
			s.failUpload(up, fmt.Sprintf("ошибка проверки целостности: SHA-256 архива равно %s, клиент заявил %s", partHash, req.SHA256))
			writeUploadErr(w, http.StatusUnprocessableEntity, "integrity", "ошибка проверки целостности архива: несовпадение SHA-256", up.CommittedOffset)
			return
		}
		if up.ManifestSHA256 == "" {
			s.failUpload(up, "ошибка проверки целостности: манифест не был загружен")
			writeUploadErr(w, http.StatusUnprocessableEntity, "integrity", "манифест не был загружен", up.CommittedOffset)
			return
		}
		manHash, err := sha256FileStream(up.ManifestPath)
		if err != nil {
			s.failUpload(up, "ошибка проверки целостности: манифест отсутствует или не читается: "+err.Error())
			writeUploadErr(w, http.StatusUnprocessableEntity, "integrity", "манифест отсутствует или не читается", up.CommittedOffset)
			return
		}
		if manHash != up.ManifestSHA256 {
			s.failUpload(up, "ошибка проверки целостности: несовпадение SHA-256 манифеста")
			writeUploadErr(w, http.StatusUnprocessableEntity, "integrity", "ошибка проверки целостности манифеста", up.CommittedOffset)
			return
		}
		if err := s.store.SetUploadState(up.ID, "verified", req.SHA256, manHash, ""); err != nil {
			writeUploadErr(w, http.StatusInternalServerError, "storage_error", err.Error(), up.CommittedOffset)
			return
		}
		up.State = "verified"
		up.SHA256 = req.SHA256
		up.ManifestSHA256 = manHash
	case "verified":
		if up.SHA256 != "" && up.SHA256 != req.SHA256 {
			writeUploadErr(w, http.StatusConflict, "integrity", "загрузка была проверена с другим хешем", up.CommittedOffset)
			return
		}
	}
	if err := s.publishArchive(up.ID); err != nil {
		var ie *integrityError
		if errors.As(err, &ie) {
			s.failUpload(up, ie.Error())
			writeUploadErr(w, http.StatusUnprocessableEntity, "integrity", ie.Error(), up.CommittedOffset)
			return
		}
		s.log.Errorf("публикация загрузки %s не удалась: %v", up.ID, err)
		writeUploadErr(w, http.StatusInternalServerError, "publish_failed", err.Error(), up.CommittedOffset)
		return
	}
	writeJSON(w, http.StatusOK, protocol.CompleteResponse{Status: "published"})
}

func (s *Server) failUpload(up *Upload, msg string) {
	_ = s.store.SetUploadState(up.ID, "failed", "", "", msg)
	_ = s.store.FinishRun(up.RunID, "failed", protocol.PhaseError, msg, nil, protocol.RunProgress{})
	// Освобождаем временные данные неудавшейся загрузки; ошибка остаётся у запуска.
	_ = os.Remove(up.PartPath)
	_ = os.Remove(up.ManifestPath)
	s.log.Warnf("загрузка %s завершилась ошибкой для запуска %s: %s", up.ID, up.RunID, msg)
	s.broadcast()
}

func sha256FileStream(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 256*1024)
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", rerr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// publishArchive атомарно делает проверенную загрузку видимой. Файл архива
// переименовывается в archives/ до фиксации транзакции БД; если процесс
// завершится между переименованием и фиксацией, восстановление при запуске
// снова вызовет publishArchive, и он подхватит уже переименованный итоговый
// файл. Все изменения индекса, строка архива, завершение запуска и ротация
// выполняются в одной транзакции SQLite.
func (s *Server) publishArchive(uploadID string) error {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	up, err := s.store.GetUpload(uploadID)
	if err != nil {
		return err
	}
	if up.State == "published" {
		return nil
	}
	if up.State != "verified" {
		return fmt.Errorf("загрузка %s находится в состоянии %s, а не verified", uploadID, up.State)
	}
	if _, err := os.Stat(up.FinalPath); err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(up.FinalPath), 0755); err != nil {
			return err
		}
		if err := os.Rename(up.PartPath, up.FinalPath); err != nil {
			return fmt.Errorf("переименование .part в итоговый файл: %w", err)
		}
	}
	run, err := s.store.GetRun(up.RunID)
	if err != nil {
		return fmt.Errorf("загрузка запуска: %w", err)
	}
	job, err := s.store.GetJob(up.JobID)
	if err != nil {
		return fmt.Errorf("загрузка задания: %w", err)
	}
	client, err := s.store.GetClient(up.ClientID)
	if err != nil {
		return fmt.Errorf("загрузка клиента: %w", err)
	}
	rel, err := filepath.Rel(s.archivesDir, up.FinalPath)
	if err != nil || strings.HasPrefix(rel, "..") {
		return fmt.Errorf("итоговый путь находится вне каталога архивов")
	}
	relSlash := filepath.ToSlash(rel)
	fileName := filepath.Base(up.FinalPath)
	windows := client.OS == "windows"

	tx, err := s.store.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var state string
	if err := tx.QueryRow(`SELECT state FROM uploads WHERE id=?`, up.ID).Scan(&state); err != nil {
		return err
	}
	if state == "published" {
		return nil
	}
	if state != "verified" {
		return fmt.Errorf("состояние загрузки изменилось на %s во время публикации", state)
	}

	var maxSeq sql.NullInt64
	if err := tx.QueryRow(`SELECT MAX(published_seq) FROM archives WHERE job_id=?`, up.JobID).Scan(&maxSeq); err != nil {
		return err
	}
	seq := maxSeq.Int64 + 1
	now := nowMs()

	fileCount, idxErr := s.indexManifestTx(tx, up, relSlash, fileName, run.Type, run.BaseArchiveID, seq, now, windows)
	if idxErr != nil {
		return idxErr
	}
	if fileCount == 0 {
		return &integrityError{msg: "ошибка проверки целостности: манифест не содержит файлов"}
	}
	if _, err := tx.Exec(`UPDATE runs SET status='published', phase='uploaded', error='', finished_at=? WHERE id=?`, now, run.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE uploads SET state='published', error='', updated_at=? WHERE id=?`, now, up.ID); err != nil {
		return err
	}
	if run.Type == protocol.ArchiveFull {
		if _, err := tx.Exec(`UPDATE jobs SET force_full=0 WHERE id=?`, job.ID); err != nil {
			return err
		}
	}

	// Ротация: после публикации нового полного архива у задания остаётся не
	// более MaxFull групп. Каждая удаляемая группа — это полный архив вместе
	// со всеми дифференциальными архивами на его основе.
	var removeRels []string
	if run.Type == protocol.ArchiveFull {
		type arc struct {
			id, rel, typ, base string
		}
		rows, qerr := tx.Query(`SELECT id, rel_path, type, base_archive_id FROM archives WHERE job_id=? ORDER BY published_seq`, job.ID)
		if qerr != nil {
			return qerr
		}
		var all []arc
		for rows.Next() {
			var a arc
			if err := rows.Scan(&a.id, &a.rel, &a.typ, &a.base); err != nil {
				rows.Close()
				return err
			}
			all = append(all, a)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		var fulls []arc
		for _, a := range all {
			if a.typ == protocol.ArchiveFull {
				fulls = append(fulls, a)
			}
		}
		excess := len(fulls) - job.MaxFull
		if excess > 0 && job.MaxFull >= 1 {
			for i := 0; i < excess; i++ {
				victim := fulls[i]
				var group []arc
				for _, a := range all {
					if a.id == victim.id || (a.typ == protocol.ArchiveDiff && a.base == victim.id) {
						group = append(group, a)
					}
				}
				for _, a := range group {
					if _, err := tx.Exec(`DELETE FROM files WHERE archive_id=?`, a.id); err != nil {
						return err
					}
					if _, err := tx.Exec(`DELETE FROM archives WHERE id=?`, a.id); err != nil {
						return err
					}
					removeRels = append(removeRels, a.rel)
				}
			}
			if err := cleanupDirsTx(tx, up.ClientID); err != nil {
				return err
			}
		}
	}
	// Ротация истории: у задания остаётся не более RunHistoryLimit последних
	// завершённых запусков.
	if err := pruneRunsExec(tx, s.cfg.RunHistoryLimit); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("фиксация публикации: %w", err)
	}
	_ = os.Remove(up.ManifestPath)
	for _, r := range removeRels {
		p := filepath.Join(s.archivesDir, filepath.FromSlash(r))
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			s.log.Warnf("ротация: удаление %s: %v", p, err)
		}
	}
	if len(removeRels) > 0 {
		s.cleanupDirs(up.ClientID)
	}
	s.log.Infof("опубликован архив %s (%s, задание %s, файлов: %d) для запуска %s", up.ArchiveID, run.Type, job.ID, fileCount, run.ID)
	s.broadcast()
	return nil
}

// indexManifestTx проверяет манифест и вставляет строки архива, файлов и
// каталогов в рамках переданной транзакции.
func (s *Server) indexManifestTx(tx *sql.Tx, up *Upload, relSlash, fileName, typ, baseID string, seq, now int64, windows bool) (int64, error) {
	mr, err := manifest.OpenGzip(up.ManifestPath)
	if err != nil {
		return 0, &integrityError{msg: "ошибка проверки целостности: манифест не читается: " + err.Error()}
	}
	defer mr.Close()
	ar, err := archive.Open(up.FinalPath)
	if err != nil {
		return 0, &integrityError{msg: "ошибка проверки целостности: архив не читается: " + err.Error()}
	}
	defer ar.Close()
	ir, err := ar.OpenIndex()
	if err != nil {
		return 0, &integrityError{msg: "ошибка проверки целостности: " + err.Error()}
	}
	defer ir.Close()

	if _, err := tx.Exec(`INSERT INTO archives(id,client_id,job_id,run_id,type,base_archive_id,file_name,rel_path,size,sha256,manifest_sha256,file_count,created_at,published_at,published_seq)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,0,?,?,?)`,
		up.ArchiveID, up.ClientID, up.JobID, up.RunID, typ, baseID, fileName, relSlash, up.ExpectedSize, up.SHA256, up.ManifestSHA256, now, now, seq); err != nil {
		return 0, err
	}
	insFile, err := tx.Prepare(`INSERT INTO files(client_id,archive_id,job_id,path,path_key,parent_key,name,name_key,entry_name,data_offset,compressed_size,size,mtime_ns,sha256) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer insFile.Close()
	insDir, err := tx.Prepare(`INSERT OR IGNORE INTO dirs(client_id,path_key,path,parent_key,name,name_key) VALUES(?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer insDir.Close()
	dirCache := map[string]bool{}
	var count int64
	for {
		me, merr := mr.Next()
		ie, ierr := ir.Next()
		if merr == io.EOF && ierr == io.EOF {
			break
		}
		if merr == io.EOF || ierr == io.EOF {
			return 0, &integrityError{msg: "ошибка проверки целостности: число записей манифеста не совпадает с индексом архива"}
		}
		if merr != nil {
			return 0, &integrityError{msg: "ошибка проверки целостности: повреждённый манифест: " + merr.Error()}
		}
		if ierr != nil {
			return 0, &integrityError{msg: "ошибка проверки целостности: повреждённый индекс архива: " + ierr.Error()}
		}
		if !sameIndexEntry(*me, *ie) {
			return 0, &integrityError{msg: "ошибка проверки целостности: запись манифеста не совпадает с индексом архива: " + me.Path}
		}
		e := me
		canon := pathutil.Clean(e.Path)
		if canon == "" || e.Entry == "" || strings.ContainsRune(e.Entry, 0) || strings.ContainsRune(canon, 0) {
			return 0, &integrityError{msg: "ошибка проверки целостности: манифест содержит некорректную запись"}
		}
		if !isAbsCanonical(canon) || strings.Contains(canon, "/../") || strings.HasSuffix(canon, "/..") {
			return 0, &integrityError{msg: "ошибка проверки целостности: путь в манифесте не является абсолютным каноническим путём: " + e.Path}
		}
		// mtime_ns может быть отрицательным для файлов с датой до 1970 года;
		// недопустим только отрицательный размер.
		if e.Size < 0 {
			return 0, &integrityError{msg: "ошибка проверки целостности: манифест содержит отрицательный размер"}
		}
		if len(e.SHA256) != 64 || !isHex(strings.ToLower(e.SHA256)) {
			return 0, &integrityError{msg: "ошибка проверки целостности: запись манифеста содержит некорректный SHA-256"}
		}
		// Каталоги: все предки пути файла.
		for _, anc := range pathutil.Ancestors(canon) {
			ak := pathutil.Key(anc, windows)
			if dirCache[ak] {
				continue
			}
			dirCache[ak] = true
			pk := ""
			if par := pathutil.Parent(anc); par != "" {
				pk = pathutil.Key(par, windows)
			}
			name := pathutil.Base(anc)
			nameKey := name
			if windows {
				nameKey = strings.ToLower(name)
			}
			if _, err := insDir.Exec(up.ClientID, ak, anc, pk, name, nameKey); err != nil {
				return 0, err
			}
		}
		key := pathutil.Key(canon, windows)
		parent := pathutil.Parent(canon)
		parentKey := ""
		if parent != "" {
			parentKey = pathutil.Key(parent, windows)
		}
		name := pathutil.Base(canon)
		nameKey := name
		if windows {
			nameKey = strings.ToLower(name)
		}
		if _, err := insFile.Exec(up.ClientID, up.ArchiveID, up.JobID, canon, key, parentKey, name, nameKey, e.Entry, e.Offset, e.Compressed, e.Size, e.MtimeNs, strings.ToLower(e.SHA256)); err != nil {
			return 0, err
		}
		count++
	}
	if _, err := tx.Exec(`UPDATE archives SET file_count=? WHERE id=?`, count, up.ArchiveID); err != nil {
		return 0, err
	}
	return count, nil
}

func sameIndexEntry(a, b manifest.Entry) bool {
	return a.Path == b.Path && a.Entry == b.Entry && a.Size == b.Size &&
		a.MtimeNs == b.MtimeNs && strings.EqualFold(a.SHA256, b.SHA256) &&
		a.Mode == b.Mode && a.Offset == b.Offset && a.Compressed == b.Compressed
}

func isAbsCanonical(p string) bool {
	if strings.HasPrefix(p, "/") {
		return true
	}
	if len(p) >= 3 && p[1] == ':' && p[2] == '/' {
		return true
	}
	if strings.HasPrefix(p, "//") {
		return true
	}
	return false
}

// cleanupDirsTx удаляет каталоги, в которых больше нет файлов. Повторяет
// проход снизу вверх, потому что родители становятся пустыми только после
// удаления дочерних элементов.
func cleanupDirsTx(tx *sql.Tx, clientID string) error {
	for i := 0; i < 128; i++ {
		res, err := tx.Exec(`DELETE FROM dirs WHERE client_id=? AND NOT EXISTS (SELECT 1 FROM files f WHERE f.client_id=dirs.client_id AND f.parent_key=dirs.path_key) AND NOT EXISTS (SELECT 1 FROM dirs d2 WHERE d2.client_id=dirs.client_id AND d2.parent_key=dirs.path_key)`, clientID, clientID, clientID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return nil
		}
	}
	return nil
}

func (s *Server) cleanupDirs(clientID string) {
	tx, err := s.store.Begin()
	if err != nil {
		return
	}
	defer tx.Rollback()
	if err := cleanupDirsTx(tx, clientID); err == nil {
		_ = tx.Commit()
	}
}
