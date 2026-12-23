package server

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"remotebackup/internal/archive"
	"remotebackup/internal/pathutil"
	"remotebackup/internal/protocol"
)

type TreeNode struct {
	Key      string `json:"key"`
	Path     string `json:"path"`
	Name     string `json:"name"`
	IsDir    bool   `json:"is_dir"`
	Versions int64  `json:"versions,omitempty"`
	LatestAt int64  `json:"latest_at,omitempty"`
}

type SearchResult struct {
	Key      string   `json:"key"`
	Path     string   `json:"path"`
	Name     string   `json:"name"`
	Versions int64    `json:"versions"`
	LatestAt int64    `json:"latest_at"`
	Jobs     []string `json:"jobs"`
}

type VersionView struct {
	VersionID     int64  `json:"version_id"`
	Path          string `json:"path"`
	Size          int64  `json:"size"`
	MtimeNs       int64  `json:"mtime_ns"`
	SHA256        string `json:"sha256"`
	JobID         string `json:"job_id"`
	JobName       string `json:"job_name"`
	ArchiveID     string `json:"archive_id"`
	ArchiveType   string `json:"archive_type"`
	BaseArchiveID string `json:"base_archive_id,omitempty"`
	ArchiveAt     int64  `json:"archive_at"`
	ArchiveSize   int64  `json:"archive_size"`
}

func clientIsWindows(c *Client) bool {
	if c.OS != "" {
		return c.OS == "windows"
	}
	for _, r := range c.Roots {
		if len(r.Path) >= 2 && r.Path[1] == ':' {
			return true
		}
	}
	return false
}

// TreeChildren возвращает один уровень единого дерева восстановления для
// клиента. parentKey == "" возвращает корни верхнего уровня. Запрашиваются
// только таблицы индекса; архивы не открываются, а всё дерево никогда не
// загружается в память целиком.
func (s *Server) TreeChildren(clientID, parentKey string) ([]TreeNode, error) {
	client, err := s.store.GetClient(clientID)
	if err != nil {
		return nil, err
	}
	windows := clientIsWindows(client)
	if windows {
		parentKey = strings.ToLower(parentKey)
	}
	nodes := []TreeNode{}
	seenDir := map[string]bool{}
	rows, err := s.store.Query(`SELECT path_key, path, name FROM dirs WHERE client_id=? AND parent_key=? ORDER BY name_key`, clientID, parentKey)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var n TreeNode
		if err := rows.Scan(&n.Key, &n.Path, &n.Name); err != nil {
			rows.Close()
			return nil, err
		}
		n.IsDir = true
		seenDir[n.Key] = true
		nodes = append(nodes, n)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	frows, err := s.store.Query(`SELECT f.path_key, f.path, f.name, COUNT(*) AS versions, MAX(a.published_at) AS latest
		FROM files f JOIN archives a ON a.id=f.archive_id AND a.deleted_at=0
		WHERE f.client_id=? AND f.parent_key=?
		GROUP BY f.path_key ORDER BY f.name_key`, clientID, parentKey)
	if err != nil {
		return nil, err
	}
	defer frows.Close()
	for frows.Next() {
		var n TreeNode
		if err := frows.Scan(&n.Key, &n.Path, &n.Name, &n.Versions, &n.LatestAt); err != nil {
			return nil, err
		}
		n.IsDir = false
		nodes = append(nodes, n)
	}
	if err := frows.Err(); err != nil {
		return nil, err
	}
	// Сначала каталоги, затем файлы; внутри каждой группы — по имени для
	// стабильного порядка в дереве.
	sortTreeNodes(nodes)
	return nodes, nil
}

func sortTreeNodes(nodes []TreeNode) {
	// Простая сортировка вставками без дополнительных зависимостей.
	for i := 1; i < len(nodes); i++ {
		for j := i; j > 0; j-- {
			a, b := nodes[j-1], nodes[j]
			if a.IsDir == b.IsDir {
				if strings.ToLower(a.Name) <= strings.ToLower(b.Name) {
					break
				}
			} else if a.IsDir {
				break
			}
			nodes[j-1], nodes[j] = nodes[j], nodes[j-1]
		}
	}
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// SearchFiles ищет по именам и полным путям файлов в индексе (без учёта
// регистра для Windows-клиентов, с учётом регистра для Linux-клиентов).
// Количество результатов ограничено.
func (s *Server) SearchFiles(clientID, query string, limit int) ([]SearchResult, error) {
	client, err := s.store.GetClient(clientID)
	if err != nil {
		return nil, err
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return []SearchResult{}, nil
	}
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	q := query
	if clientIsWindows(client) {
		q = strings.ToLower(q)
	}
	pattern := "%" + escapeLike(q) + "%"
	rows, err := s.store.Query(`SELECT f.path_key, f.path, f.name, COUNT(*) AS versions, MAX(a.published_at) AS latest,
			GROUP_CONCAT(DISTINCT j.name) AS jobs
		FROM files f
		JOIN archives a ON a.id=f.archive_id AND a.deleted_at=0
		JOIN jobs j ON j.id=f.job_id
		WHERE f.client_id=? AND (f.name_key LIKE ? ESCAPE '\' OR f.path_key LIKE ? ESCAPE '\')
		GROUP BY f.path_key
		ORDER BY latest DESC, f.path_key
		LIMIT ?`, clientID, pattern, pattern, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SearchResult{}
	for rows.Next() {
		var r SearchResult
		var jobs sql.NullString
		if err := rows.Scan(&r.Key, &r.Path, &r.Name, &r.Versions, &r.LatestAt, &jobs); err != nil {
			return nil, err
		}
		r.Jobs = []string{}
		if jobs.Valid && jobs.String != "" {
			for _, j := range strings.Split(jobs.String, ",") {
				if j != "" {
					r.Jobs = append(r.Jobs, j)
				}
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// FileVersions возвращает все сохранённые версии одного канонического пути,
// принадлежащего выбранному клиенту, начиная с самой новой.
func (s *Server) FileVersions(clientID, pathKey string) ([]VersionView, string, error) {
	client, err := s.store.GetClient(clientID)
	if err != nil {
		return nil, "", err
	}
	if clientIsWindows(client) {
		pathKey = strings.ToLower(pathKey)
	}
	rows, err := s.store.Query(`SELECT f.id, f.path, f.size, f.mtime_ns, f.sha256, f.job_id, j.name,
			a.id, a.type, a.base_archive_id, a.published_at, a.size
		FROM files f
		JOIN archives a ON a.id=f.archive_id
		JOIN jobs j ON j.id=f.job_id
		WHERE f.client_id=? AND f.path_key=? AND a.deleted_at=0
		ORDER BY a.published_at DESC, a.published_seq DESC, f.id DESC`, clientID, pathKey)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := []VersionView{}
	displayPath := ""
	for rows.Next() {
		var v VersionView
		var base sql.NullString
		if err := rows.Scan(&v.VersionID, &v.Path, &v.Size, &v.MtimeNs, &v.SHA256, &v.JobID, &v.JobName,
			&v.ArchiveID, &v.ArchiveType, &base, &v.ArchiveAt, &v.ArchiveSize); err != nil {
			return nil, "", err
		}
		v.BaseArchiveID = base.String
		v.ArchiveType = strings.TrimSpace(v.ArchiveType)
		if displayPath == "" {
			displayPath = v.Path
		}
		out = append(out, v)
	}
	return out, displayPath, rows.Err()
}

// FolderRestoreInfo описывает папку и последние версии всех файлов в её
// поддереве, которые нужно вернуть на клиент.
type FolderRestoreInfo struct {
	Path          string
	LatestMtimeNs int64
	Files         []protocol.RestoreFolderFile
}

// FolderForRestore собирает последнюю версию каждого файла внутри папки
// (включая вложенные папки) из активных архивов клиента.
func (s *Server) FolderForRestore(clientID, pathKey string) (*FolderRestoreInfo, error) {
	client, err := s.store.GetClient(clientID)
	if err != nil {
		return nil, err
	}
	if clientIsWindows(client) {
		pathKey = strings.ToLower(pathKey)
	}
	var folderPath string
	err = s.store.QueryRow(`SELECT path FROM dirs WHERE client_id=? AND path_key=?`, clientID, pathKey).Scan(&folderPath)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	prefixKey := pathKey
	if !strings.HasSuffix(prefixKey, "/") {
		prefixKey += "/"
	}
	pattern := escapeLike(prefixKey) + "%"
	rows, err := s.store.Query(`SELECT id, path, path_key, mtime_ns, size, sha256 FROM (
			SELECT f.id, f.path, f.path_key, f.mtime_ns, f.size, f.sha256,
				ROW_NUMBER() OVER (PARTITION BY f.path_key ORDER BY a.published_at DESC, a.published_seq DESC, f.id DESC) AS rn
			FROM files f
			JOIN archives a ON a.id=f.archive_id AND a.deleted_at=0
			WHERE f.client_id=? AND (f.path_key=? OR f.path_key LIKE ? ESCAPE '\')
		) WHERE rn=1 ORDER BY path_key`, clientID, pathKey, pattern)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	info := &FolderRestoreInfo{Path: folderPath}
	for rows.Next() {
		var vid, mtime, size int64
		var filePath, fileKey, sha string
		if err := rows.Scan(&vid, &filePath, &fileKey, &mtime, &size, &sha); err != nil {
			return nil, err
		}
		rel := filePath
		if strings.HasPrefix(rel, folderPath) {
			rel = strings.TrimPrefix(rel, folderPath)
			if !strings.HasSuffix(folderPath, "/") {
				rel = strings.TrimPrefix(rel, "/")
			}
		} else {
			rel = strings.TrimPrefix(fileKey, prefixKey)
		}
		if !pathutil.SafeRelative(rel) {
			continue
		}
		if len(info.Files) == 0 || mtime > info.LatestMtimeNs {
			info.LatestMtimeNs = mtime
		}
		info.Files = append(info.Files, protocol.RestoreFolderFile{
			VersionID: vid, Path: filePath, RelPath: rel, MtimeNs: mtime, Size: size, SHA256: sha,
			URL: "/agent/restore/" + strconv.FormatInt(vid, 10),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(info.Files) == 0 {
		return nil, errors.New("в папке нет сохранённых файлов для восстановления")
	}
	return info, nil
}

type downloadVersion struct {
	VersionID  int64
	Path       string
	Size       int64
	MtimeNs    int64
	SHA256     string
	RelPath    string
	ArchiveID  string
	Type       string
	ClientOS   string
	Offset     int64
	Compressed int64
}

func (s *Server) lookupVersionForDownload(clientID string, versionID int64) (*downloadVersion, error) {
	var v downloadVersion
	err := s.store.QueryRow(`SELECT f.id, f.path, f.size, f.mtime_ns, f.sha256, a.rel_path, a.id, a.type, c.os, f.data_offset, f.compressed_size
		FROM files f
		JOIN archives a ON a.id=f.archive_id AND a.client_id=f.client_id
		JOIN clients c ON c.id=f.client_id
		WHERE f.id=? AND f.client_id=? AND a.deleted_at=0`, versionID, clientID).
		Scan(&v.VersionID, &v.Path, &v.Size, &v.MtimeNs, &v.SHA256, &v.RelPath, &v.ArchiveID, &v.Type, &v.ClientOS, &v.Offset, &v.Compressed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

type flushWriter struct {
	w       http.ResponseWriter
	onWrite func(int)
}

func (f *flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if f.onWrite != nil && n > 0 {
		f.onWrite(n)
	}
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
	return n, err
}

// handleDownload извлекает одну проиндексированную запись архива v3 по её
// диапазону и потоково передаёт её браузеру. Путь к архиву и диапазон берутся
// исключительно из базы данных и проверяются на принадлежность клиенту.
func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	clientID := r.PathValue("id")
	token := r.URL.Query().Get("dl")
	vid, err := strconv.ParseInt(r.PathValue("vid"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "некорректный идентификатор версии"})
		return
	}
	act := s.downloadBegin(clientID, vid, token, 0)
	fail := func(status int, msg string) {
		s.downloadFinish(act, msg)
		writeJSON(w, status, map[string]string{"error": msg})
	}
	v, err := s.lookupVersionForDownload(clientID, vid)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			fail(http.StatusNotFound, "версия файла для этого клиента не найдена")
		} else {
			fail(http.StatusInternalServerError, err.Error())
		}
		return
	}
	s.downloadSetSize(act, v.Size)
	archivePath := filepath.Join(s.archivesDir, filepath.FromSlash(v.RelPath))
	if !containsPath(s.archivesDir, archivePath) {
		fail(http.StatusInternalServerError, "путь к архиву находится вне хранилища")
		return
	}
	if fi, err := os.Stat(archivePath); err != nil || fi.IsDir() {
		fail(http.StatusNotFound, "файл архива недоступен на сервере")
		return
	}
	errText := s.serveArchiveEntry(w, r, archivePath, v.Offset, v.Compressed, v.Path, v.Size, act)
	s.downloadFinish(act, errText)
}

// handleRestoreDownload выдаёт клиенту содержимое версии для восстановления.
// Клиент подтверждает личность заголовком X-Client-ID; версия должна
// принадлежать этому клиенту и активному архиву.
func (s *Server) handleRestoreDownload(w http.ResponseWriter, r *http.Request) {
	clientID := strings.TrimSpace(r.Header.Get(clientIDHeader))
	vid, err := strconv.ParseInt(r.PathValue("vid"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "некорректный идентификатор версии"})
		return
	}
	v, err := s.lookupVersionForDownload(clientID, vid)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "версия файла для этого клиента не найдена"})
		} else {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return
	}
	archivePath := filepath.Join(s.archivesDir, filepath.FromSlash(v.RelPath))
	if !containsPath(s.archivesDir, archivePath) {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "путь к архиву находится вне хранилища"})
		return
	}
	if fi, err := os.Stat(archivePath); err != nil || fi.IsDir() {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "файл архива недоступен на сервере"})
		return
	}
	if errText := s.serveArchiveEntry(w, r, archivePath, v.Offset, v.Compressed, v.Path, v.Size, nil); errText != "" {
		s.log.Warnf("выдача версии %d клиенту %s для восстановления: %s", vid, clientID, errText)
	}
}

// serveArchiveEntry распаковывает диапазон zstd-архива и отдаёт его потоком.
// Возвращает текст ошибки для интерфейса (пустая строка при успехе или отмене).
func (s *Server) serveArchiveEntry(w http.ResponseWriter, r *http.Request, archivePath string, offset, compressed int64, displayPath string, size int64, act *downloadActivity) string {
	ctx := r.Context()
	ar, err := archive.Open(archivePath)
	if err != nil {
		msg := "архив недоступен: " + err.Error()
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": msg})
		return msg
	}
	defer ar.Close()
	rc, err := ar.OpenEntry(offset, compressed)
	if err != nil {
		msg := "ошибка извлечения: " + err.Error()
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": msg})
		return msg
	}
	defer rc.Close()

	first := make([]byte, 32*1024)
	var n int
	var rerr error
	for n == 0 && rerr == nil {
		n, rerr = rc.Read(first)
	}
	if n == 0 {
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			if ctx.Err() != nil {
				return ""
			}
			msg := "ошибка извлечения: " + rerr.Error()
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": msg})
			return msg
		}
		if size != 0 {
			msg := fmt.Sprintf("ошибка извлечения: запись пуста, ожидалось %d байт", size)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": msg})
			return msg
		}
		s.downloadSetPhase(act, "streaming")
		s.writeDownloadHeaders(w, displayPath, 0)
		w.WriteHeader(http.StatusOK)
		return ""
	}
	if int64(n) > size {
		msg := fmt.Sprintf("ошибка извлечения: запись больше ожидаемого размера %d", size)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": msg})
		return msg
	}

	s.downloadSetPhase(act, "streaming")
	s.writeDownloadHeaders(w, displayPath, size)
	w.WriteHeader(http.StatusOK)
	fw := &flushWriter{w: w, onWrite: func(n int) { s.downloadAddWritten(act, n) }}
	written, werr := fw.Write(first[:n])
	written64 := int64(written)
	if werr == nil && rerr != nil && !errors.Is(rerr, io.EOF) {
		werr = rerr
	}
	if werr == nil && written64 < size {
		copied, cerr := io.CopyN(fw, rc, size-written64)
		written64 += copied
		if cerr != nil {
			werr = cerr
		}
	}
	if werr == nil {
		// Убеждаемся, что поток закончился ровно на заявленном размере и
		// контрольная сумма кадра zstd проверена.
		var extra [1]byte
		en, eerr := rc.Read(extra[:])
		if en > 0 {
			werr = fmt.Errorf("размер записи больше указанного (%d)", size)
		} else if eerr != nil && !errors.Is(eerr, io.EOF) {
			werr = eerr
		}
	}
	if werr != nil {
		if ctx.Err() == nil {
			msg := fmt.Sprintf("ошибка передачи файла: запись=%v (передано %d из %d байт)", werr, written64, size)
			s.log.Warnf("извлечение версии при скачивании (архив=%s смещение=%d длина=%d): %s",
				filepath.Base(archivePath), offset, compressed, msg)
			return msg
		}
	}
	return ""
}

func (s *Server) writeDownloadHeaders(w http.ResponseWriter, displayPath string, size int64) {
	name := pathutil.Base(displayPath)
	cd := mime.FormatMediaType("attachment", map[string]string{"filename": name})
	if cd == "" {
		cd = "attachment"
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("Content-Disposition", cd)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}
