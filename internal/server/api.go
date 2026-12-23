package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"remotebackup/internal/archive"
	"remotebackup/internal/cron"
	"remotebackup/internal/pathutil"
	"remotebackup/internal/protocol"
	"remotebackup/internal/webui"
)

const sessionCookie = "rb_session"

var errRunActive = errors.New("у этого задания уже есть активный запуск")

type apiError struct {
	Error string `json:"error"`
}

// clientSummary — лёгкое представление клиента для обзора, списка клиентов
// и вкладки «Клиенты»: без текстов предупреждений и полных архивов заданий.
type clientSummary struct {
	*Client
	ActiveRun *runSummary   `json:"active_run"`
	JobCount  int           `json:"job_count"`
	Jobs      []*jobSummary `json:"jobs,omitempty"`
}

// jobSummary — задание с краткими сведениями о последнем и активном запуске.
// Полные архивы, настройки и предупреждения отдаёт GET /api/jobs/{id}.
type jobSummary struct {
	*Job
	ActiveRun    *runSummary `json:"active_run"`
	LastRun      *runSummary `json:"last_run"`
	ArchivesFull int         `json:"archives_full"`
	ArchivesDiff int         `json:"archives_diff"`
}

// jobView — карточка задания с архивами и краткими сведениями о запусках.
// Полные тексты ошибок и предупреждений отдаёт только GET /api/runs/{id}.
type jobView struct {
	*Job
	ActiveRun *runSummary `json:"active_run"`
	Archives  []*Archive  `json:"archives,omitempty"`
}

func (s *Server) webHandler() http.Handler {
	api := http.NewServeMux()
	api.HandleFunc("POST /api/login", s.apiLogin)
	api.HandleFunc("POST /api/logout", s.apiLogout)
	api.HandleFunc("GET /api/me", s.apiMe)
	api.HandleFunc("GET /api/overview", s.requireAuth(s.apiOverview))
	api.HandleFunc("GET /api/clients", s.requireAuth(s.apiListClients))
	api.HandleFunc("POST /api/clients", s.requireAuth(s.apiCreateClient))
	api.HandleFunc("GET /api/clients/{id}", s.requireAuth(s.apiGetClient))
	api.HandleFunc("PUT /api/clients/{id}", s.requireAuth(s.apiUpdateClient))
	api.HandleFunc("DELETE /api/clients/{id}", s.requireAuth(s.apiDeleteClient))
	api.HandleFunc("GET /api/clients/{id}/jobs", s.requireAuth(s.apiListJobs))
	api.HandleFunc("POST /api/clients/{id}/jobs", s.requireAuth(s.apiCreateJob))
	api.HandleFunc("GET /api/clients/{id}/runs", s.requireAuth(s.apiClientRuns))
	api.HandleFunc("GET /api/clients/{id}/fs", s.requireAuth(s.apiFS))
	api.HandleFunc("GET /api/clients/{id}/tree", s.requireAuth(s.apiTree))
	api.HandleFunc("GET /api/clients/{id}/search", s.requireAuth(s.apiSearch))
	api.HandleFunc("GET /api/clients/{id}/versions", s.requireAuth(s.apiVersions))
	api.HandleFunc("GET /api/clients/{id}/versions/{vid}/download", s.requireAuth(s.handleDownload))
	api.HandleFunc("GET /api/clients/{id}/versions/{vid}/download/status", s.requireAuth(s.apiDownloadStatus))
	api.HandleFunc("POST /api/clients/{id}/versions/{vid}/restore", s.requireAuth(s.apiRestoreVersion))
	api.HandleFunc("POST /api/clients/{id}/folders/restore", s.requireAuth(s.apiRestoreFolder))
	api.HandleFunc("GET /api/jobs/{id}", s.requireAuth(s.apiGetJob))
	api.HandleFunc("PUT /api/jobs/{id}", s.requireAuth(s.apiUpdateJob))
	api.HandleFunc("DELETE /api/jobs/{id}", s.requireAuth(s.apiDeleteJob))
	api.HandleFunc("POST /api/jobs/{id}/run", s.requireAuth(s.apiRunJob))
	api.HandleFunc("POST /api/jobs/{id}/force-full", s.requireAuth(s.apiForceFull))
	api.HandleFunc("GET /api/runs/{id}", s.requireAuth(s.apiGetRun))
	api.HandleFunc("POST /api/runs/{id}/cancel", s.requireAuth(s.apiCancelRun))
	api.HandleFunc("GET /api/schedule/validate", s.requireAuth(s.apiValidateSchedule))
	api.HandleFunc("GET /api/events", s.requireAuth(s.apiEvents))
	api.HandleFunc("/api/", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, apiError{Error: "неизвестный метод API"})
	}))

	spa := webui.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			api.ServeHTTP(w, r)
			return
		}
		spa.ServeHTTP(w, r)
	})
}

// ---------- аутентификация администратора ----------

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authenticated(r) {
			writeJSON(w, http.StatusUnauthorized, apiError{Error: "требуется аутентификация"})
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if r.Header.Get("X-Requested-With") != "remotebackup" {
				writeJSON(w, http.StatusForbidden, apiError{Error: "отсутствует заголовок X-Requested-With"})
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) authenticated(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return false
	}
	var exp int64
	err = s.store.QueryRow(`SELECT expires_at FROM sessions WHERE token_hash=?`, hashToken(c.Value)).Scan(&exp)
	if err != nil {
		return false
	}
	if exp < nowMs() {
		_, _ = s.store.Exec(`DELETE FROM sessions WHERE token_hash=?`, hashToken(c.Value))
		return false
	}
	return true
}

func (s *Server) apiLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "некорректное тело запроса"})
		return
	}
	hash, err := s.store.GetSetting("admin_password_hash")
	if err != nil || hash == "" {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "пароль администратора не настроен"})
		return
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Password)) != nil {
		time.Sleep(400 * time.Millisecond)
		writeJSON(w, http.StatusUnauthorized, apiError{Error: "неверный пароль"})
		return
	}
	token := randomHex(32)
	exp := nowMs() + int64((30*24*time.Hour)/time.Millisecond)
	if _, err := s.store.Exec(`INSERT INTO sessions(token_hash, expires_at) VALUES(?,?)`, hashToken(token), exp); err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Expires: time.Now().Add(30 * 24 * time.Hour),
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) apiLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		_, _ = s.store.Exec(`DELETE FROM sessions WHERE token_hash=?`, hashToken(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) apiMe(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"authenticated": s.authenticated(r)})
}

// ---------- вспомогательные функции ----------

func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("некорректное JSON-тело: %w", err)
	}
	return nil
}

func (s *Server) clientSummaryOf(c *Client) *clientSummary {
	v := &clientSummary{Client: c}
	if r, err := s.store.GetActiveRunSummaryForClient(c.ID); err == nil {
		v.ActiveRun = r
	}
	if jobs, err := s.store.ListJobs(c.ID); err == nil {
		v.JobCount = len(jobs)
	}
	return v
}

// clientSummaries собирает лёгкие представления всех клиентов за фиксированное
// число запросов (без N+1 по клиентам).
func (s *Server) clientSummaries(includeJobs bool) ([]*clientSummary, error) {
	clients, err := s.store.ListClients()
	if err != nil {
		return nil, err
	}
	jobs, err := s.store.ListAllJobs()
	if err != nil {
		return nil, err
	}
	active, err := s.store.ListActiveRunSummaries()
	if err != nil {
		return nil, err
	}
	var latest map[string]*runSummary
	if includeJobs {
		if latest, err = s.store.LatestRunSummaries(); err != nil {
			return nil, err
		}
	}
	archiveCounts, err := s.store.ArchiveCountsByJob()
	if err != nil {
		return nil, err
	}
	jobsByClient := make(map[string][]*Job, len(clients))
	for _, j := range jobs {
		jobsByClient[j.ClientID] = append(jobsByClient[j.ClientID], j)
	}
	// Список active упорядочен по created_at, id: последний запуск задания —
	// самый поздний, а активный запуск клиента — первый не из очереди.
	jobActive := make(map[string]*runSummary, len(active))
	clientActive := make(map[string]*runSummary, len(clients))
	for _, r := range active {
		jobActive[r.JobID] = r
		if r.Status != "queued" {
			if _, ok := clientActive[r.ClientID]; !ok {
				clientActive[r.ClientID] = r
			}
		}
	}
	out := make([]*clientSummary, 0, len(clients))
	for _, c := range clients {
		v := &clientSummary{Client: c, ActiveRun: clientActive[c.ID], JobCount: len(jobsByClient[c.ID])}
		if includeJobs {
			for _, j := range jobsByClient[c.ID] {
				ac := archiveCounts[j.ID]
				v.Jobs = append(v.Jobs, &jobSummary{
					Job: j, ActiveRun: jobActive[j.ID], LastRun: latest[j.ID],
					ArchivesFull: ac.Full, ArchivesDiff: ac.Diff,
				})
			}
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Server) jobViewOf(j *Job) *jobView {
	v := &jobView{Job: j}
	if r, err := s.store.GetActiveRunSummaryForJob(j.ID); err == nil {
		v.ActiveRun = r
	}
	if arcs, err := s.store.ListActiveArchivesByJob(j.ID); err == nil {
		v.Archives = arcs
	}
	return v
}

// ---------- обзор / клиенты ----------

func (s *Server) apiOverview(w http.ResponseWriter, r *http.Request) {
	out, err := s.clientSummaries(true)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	archivesSize, err := s.store.TotalActiveArchivesSize()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"server_time":   nowMs(),
		"clients":       out,
		"agent_port":    s.AgentPort(),
		"archives_size": archivesSize,
	})
}

func (s *Server) apiListClients(w http.ResponseWriter, r *http.Request) {
	out, err := s.clientSummaries(false)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"clients": out})
}

func (s *Server) apiCreateClient(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "требуется имя клиента"})
		return
	}
	c, err := s.store.CreateClient(req.Name)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	s.broadcast()
	writeJSON(w, http.StatusCreated, map[string]any{"client": s.clientSummaryOf(c)})
}

func (s *Server) apiGetClient(w http.ResponseWriter, r *http.Request) {
	c, err := s.store.GetClient(r.PathValue("id"))
	if err != nil {
		s.writeStoreErr(w, err)
		return
	}
	v := s.clientSummaryOf(c)
	if jobs, err := s.store.ListJobs(c.ID); err == nil {
		var active map[string]*runSummary
		if list, err := s.store.ListActiveRunSummaries(); err == nil {
			active = make(map[string]*runSummary, len(list))
			for _, run := range list {
				active[run.JobID] = run
			}
		}
		archiveCounts, _ := s.store.ArchiveCountsByJob()
		for _, j := range jobs {
			ac := archiveCounts[j.ID]
			js := &jobSummary{Job: j, ActiveRun: active[j.ID], ArchivesFull: ac.Full, ArchivesDiff: ac.Diff}
			if runs, err := s.store.ListRunSummariesByJob(j.ID, 1); err == nil && len(runs) > 0 {
				js.LastRun = runs[0]
			}
			v.Jobs = append(v.Jobs, js)
		}
	}
	if runs, err := s.store.ListRunSummariesByClient(c.ID, 100); err == nil {
		writeJSON(w, http.StatusOK, map[string]any{"client": v, "runs": runs})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"client": v})
}

func (s *Server) apiUpdateClient(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	old, err := s.store.GetClient(id)
	if err != nil {
		s.writeStoreErr(w, err)
		return
	}
	var req struct {
		Name    *string `json:"name"`
		Enabled *bool   `json:"enabled"`
		TempDir *string `json:"temp_dir"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return
	}
	name := old.Name
	if req.Name != nil {
		name = strings.TrimSpace(*req.Name)
		if name == "" {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "требуется имя клиента"})
			return
		}
	}
	enabled := old.Enabled
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	tempDir := old.TempDir
	if req.TempDir != nil {
		tempDir = strings.TrimSpace(*req.TempDir)
		if len(tempDir) > 2048 {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "слишком длинный путь временной папки"})
			return
		}
		if strings.ContainsAny(tempDir, "\r\n\x00") {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "некорректный путь временной папки"})
			return
		}
	}
	if err := s.store.UpdateClient(id, name, enabled, tempDir); err != nil {
		s.writeStoreErr(w, err)
		return
	}
	if !enabled {
		if ac := s.getConn(id); ac != nil {
			ac.close(errors.New("клиент отключён администратором"))
		}
	} else if tempDir != old.TempDir {
		// Передаём изменённую настройку подключённому клиенту сразу. Если клиент
		// не в сети или вызов не удался, он получит её в hello_ack при следующем
		// подключении.
		if ac := s.getConn(id); ac != nil && !ac.isClosed() {
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			var res protocol.SetConfigResult
			err := ac.Call(ctx, protocol.MethodSetConfig, protocol.SetConfigParams{TempDir: tempDir}, &res)
			cancel()
			if err != nil {
				s.log.Warnf("отправка настроек клиенту %s: %v", id, err)
			}
		}
	}
	c, _ := s.store.GetClient(id)
	s.broadcast()
	writeJSON(w, http.StatusOK, map[string]any{"client": s.clientSummaryOf(c)})
}

func (s *Server) apiDeleteClient(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if ac := s.getConn(id); ac != nil {
		ac.close(errors.New("клиент удалён администратором"))
	}
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	if _, err := s.store.GetClient(id); err != nil {
		s.writeStoreErr(w, err)
		return
	}
	relPaths, _ := s.archiveRelPaths(`SELECT rel_path FROM archives WHERE client_id=?`, id)
	for _, q := range []string{
		`DELETE FROM files WHERE client_id=?`, `DELETE FROM dirs WHERE client_id=?`,
		`DELETE FROM uploads WHERE client_id=?`, `DELETE FROM archives WHERE client_id=?`,
		`DELETE FROM runs WHERE client_id=?`, `DELETE FROM jobs WHERE client_id=?`,
		`DELETE FROM clients WHERE id=?`,
	} {
		if _, err := s.store.Exec(q, id); err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
			return
		}
	}
	s.removeArchiveFiles(relPaths)
	s.broadcast()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) archiveRelPaths(query string, args ...any) ([]string, error) {
	rows, err := s.store.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var rel string
		if err := rows.Scan(&rel); err == nil {
			out = append(out, rel)
		}
	}
	return out, rows.Err()
}

func (s *Server) removeArchiveFiles(relPaths []string) {
	for _, rel := range relPaths {
		p := filepath.Join(s.archivesDir, filepath.FromSlash(rel))
		if containsPath(s.archivesDir, p) {
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				s.log.Warnf("удаление архива %s: %v", p, err)
			}
		}
	}
}

func (s *Server) writeStoreErr(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrNotFound) {
		writeJSON(w, http.StatusNotFound, apiError{Error: "не найдено"})
		return
	}
	writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
}

// ---------- задания ----------

func (s *Server) apiListJobs(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("id")
	if _, err := s.store.GetClient(cid); err != nil {
		s.writeStoreErr(w, err)
		return
	}
	jobs, err := s.store.ListJobs(cid)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	out := make([]*jobView, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, s.jobViewOf(j))
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": out})
}

type jobInput struct {
	Name            *string   `json:"name"`
	Folders         *[]string `json:"folders"`
	ExcludeMasks    *[]string `json:"exclude_masks"`
	ExcludePaths    *[]string `json:"exclude_paths"`
	Preset          *string   `json:"preset"`
	DeepVerifyEvery *int      `json:"deep_verify_every"`
	Schedule        *string   `json:"schedule"`
	MaxFull         *int      `json:"max_full"`
	MaxDiff         *int      `json:"max_diff"`
	FullOnWeekend   *bool     `json:"full_on_weekend"`
	Enabled         *bool     `json:"enabled"`
}

func cleanList(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

func (s *Server) applyJobInput(j *Job, in *jobInput, create bool) error {
	if in.Name != nil {
		j.Name = strings.TrimSpace(*in.Name)
	}
	if in.Folders != nil {
		j.Folders = cleanList(*in.Folders)
	}
	if in.ExcludeMasks != nil {
		j.ExcludeMasks = cleanList(*in.ExcludeMasks)
	}
	if in.ExcludePaths != nil {
		j.ExcludePaths = cleanList(*in.ExcludePaths)
	}
	if in.Preset != nil {
		j.Preset = strings.TrimSpace(*in.Preset)
	}
	if in.DeepVerifyEvery != nil {
		j.DeepVerifyEvery = *in.DeepVerifyEvery
	}
	if in.Schedule != nil {
		j.Schedule = strings.TrimSpace(*in.Schedule)
	}
	if in.MaxFull != nil {
		j.MaxFull = *in.MaxFull
	}
	if in.MaxDiff != nil {
		j.MaxDiff = *in.MaxDiff
	}
	if in.FullOnWeekend != nil {
		j.FullOnWeekend = *in.FullOnWeekend
	}
	if in.Enabled != nil {
		j.Enabled = *in.Enabled
	}
	if create {
		if j.Name == "" {
			return errors.New("требуется имя задания")
		}
		if len(j.Folders) == 0 {
			return errors.New("требуется хотя бы один исходный каталог")
		}
		if j.Schedule == "" {
			return errors.New("требуется расписание")
		}
	}
	if !archive.ValidPreset(j.Preset) {
		return fmt.Errorf("некорректный пресет сжатия %q (допустимо: %s, %s, %s)", j.Preset, archive.PresetFast, archive.PresetBalanced, archive.PresetMax)
	}
	if j.MaxFull < 1 {
		return errors.New("MaxFull должен быть не меньше 1")
	}
	if j.MaxDiff < 0 {
		return errors.New("MaxDiff должен быть 0 или больше")
	}
	if j.FullOnWeekend && j.MaxDiff < minWeekendFullMaxDiff {
		return fmt.Errorf("полные архивы в выходные доступны при MaxDiff не меньше %d", minWeekendFullMaxDiff)
	}
	if j.DeepVerifyEvery < 0 {
		return errors.New("deep_verify_every должно быть 0 или больше")
	}
	// Расписания интерпретируются в едином часовом поясе — локальном времени
	// сервера (time.Local).
	sched, err := cron.Parse(j.Schedule)
	if err != nil {
		return fmt.Errorf("некорректное расписание: %v", err)
	}
	next, err := sched.Next(time.Now(), time.Local)
	if err != nil {
		return fmt.Errorf("некорректное расписание: %v", err)
	}
	j.NextRunAt = next.UnixMilli()
	return nil
}

func (s *Server) apiCreateJob(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("id")
	if _, err := s.store.GetClient(cid); err != nil {
		s.writeStoreErr(w, err)
		return
	}
	var in jobInput
	if err := decodeJSON(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return
	}
	j := &Job{ClientID: cid, Preset: archive.DefaultPreset, MaxFull: 2, MaxDiff: 3, Enabled: true}
	if err := s.applyJobInput(j, &in, true); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return
	}
	if err := s.store.CreateJob(j); err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	s.broadcast()
	writeJSON(w, http.StatusCreated, map[string]any{"job": s.jobViewOf(j)})
}

func (s *Server) apiGetJob(w http.ResponseWriter, r *http.Request) {
	j, err := s.store.GetJob(r.PathValue("id"))
	if err != nil {
		s.writeStoreErr(w, err)
		return
	}
	v := s.jobViewOf(j)
	runs, _ := s.store.ListRunSummariesByJob(j.ID, 100)
	writeJSON(w, http.StatusOK, map[string]any{"job": v, "runs": runs})
}

func (s *Server) apiGetRun(w http.ResponseWriter, r *http.Request) {
	run, err := s.store.GetRun(r.PathValue("id"))
	if err != nil {
		s.writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"run": run})
}

func (s *Server) apiUpdateJob(w http.ResponseWriter, r *http.Request) {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	j, err := s.store.GetJob(r.PathValue("id"))
	if err != nil {
		s.writeStoreErr(w, err)
		return
	}
	var in jobInput
	if err := decodeJSON(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return
	}
	if err := s.applyJobInput(j, &in, false); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return
	}
	if err := s.store.UpdateJob(j); err != nil {
		s.writeStoreErr(w, err)
		return
	}
	s.broadcast()
	writeJSON(w, http.StatusOK, map[string]any{"job": s.jobViewOf(j)})
}

func (s *Server) apiDeleteJob(w http.ResponseWriter, r *http.Request) {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	id := r.PathValue("id")
	j, err := s.store.GetJob(id)
	if err != nil {
		s.writeStoreErr(w, err)
		return
	}
	relPaths, _ := s.archiveRelPaths(`SELECT rel_path FROM archives WHERE job_id=?`, id)
	// Запуски удаляются каскадно (ON DELETE CASCADE); строки индекса и архивы
	// задания также удаляются.
	for _, q := range []string{`DELETE FROM files WHERE job_id=?`, `DELETE FROM archives WHERE job_id=?`, `DELETE FROM jobs WHERE id=?`} {
		if _, err := s.store.Exec(q, id); err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
			return
		}
	}
	s.removeArchiveFiles(relPaths)
	if err := cleanupDirsTx2(s); err != nil {
		s.log.Warnf("очистка каталогов: %v", err)
	}
	s.broadcast()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "client_id": j.ClientID})
}

func cleanupDirsTx2(s *Server) error {
	tx, err := s.store.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id FROM clients`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if err := cleanupDirsTx(tx, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Server) apiRunJob(w http.ResponseWriter, r *http.Request) {
	run, err := s.EnqueueManualRun(r.PathValue("id"))
	if err != nil {
		if errors.Is(err, errRunActive) {
			writeJSON(w, http.StatusConflict, apiError{Error: "у этого задания уже есть активный запуск"})
			return
		}
		s.writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"run": run})
}

func (s *Server) apiForceFull(w http.ResponseWriter, r *http.Request) {
	s.pollMu.Lock()
	j, err := s.store.GetJob(r.PathValue("id"))
	if err != nil {
		s.pollMu.Unlock()
		s.writeStoreErr(w, err)
		return
	}
	var req struct {
		Force bool `json:"force"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			s.pollMu.Unlock()
			writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
			return
		}
	} else {
		req.Force = true
	}
	err = s.store.SetJobForceFull(j.ID, req.Force)
	s.pollMu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	s.broadcast()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true, "force_full": req.Force})
}

func isActiveRunStatus(status string) bool {
	switch status {
	case "queued", "dispatched", "running", "upload_pending", "verifying":
		return true
	}
	return false
}

// apiCancelRun отменяет текущий запуск: клиент получает команду cancel_run,
// сканирование/архивация/загрузка прерываются, а запуск помечается failed с
// текстом «отменено администратором». Уже опубликованный архив отменить нельзя.
func (s *Server) apiCancelRun(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	s.pollMu.Lock()
	run, err := s.store.GetRun(runID)
	if err != nil {
		s.pollMu.Unlock()
		s.writeStoreErr(w, err)
		return
	}
	if !isActiveRunStatus(run.Status) {
		s.pollMu.Unlock()
		writeJSON(w, http.StatusConflict, apiError{Error: "запуск уже завершён"})
		return
	}
	var uploadState string
	if run.UploadID != "" {
		if up, uerr := s.store.GetUpload(run.UploadID); uerr == nil {
			uploadState = up.State
		}
	}
	if uploadState == "published" {
		s.pollMu.Unlock()
		writeJSON(w, http.StatusConflict, apiError{Error: "запуск уже опубликован, отмена невозможна"})
		return
	}
	if run.Status == "queued" {
		_ = s.store.FinishRun(run.ID, "failed", protocol.PhaseError, "отменено администратором", run.Warnings, run.Progress)
		s.pollMu.Unlock()
		s.broadcast()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run_id": run.ID})
		return
	}
	ac := s.getConn(run.ClientID)
	if ac != nil && !ac.isClosed() {
		ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
		var res protocol.CancelRunResult
		cerr := ac.Call(ctx, protocol.MethodCancelRun, protocol.CancelRunParams{RunID: run.ID}, &res)
		cancel()
		if cerr != nil {
			s.log.Warnf("отмена запуска %s на клиенте %s: %v", run.ID, run.ClientID, cerr)
		}
	}
	if run.UploadID != "" {
		if up, uerr := s.store.GetUpload(run.UploadID); uerr == nil && (up.State == "receiving" || up.State == "uploaded" || up.State == "verified") {
			_ = s.store.SetUploadState(up.ID, "failed", "", "", "отменено администратором")
			_ = os.Remove(up.PartPath)
			_ = os.Remove(up.ManifestPath)
		}
	}
	_ = s.store.FinishRun(run.ID, "failed", protocol.PhaseError, "отменено администратором", run.Warnings, run.Progress)
	if ac != nil && !ac.isClosed() {
		s.sendAck(ac, run.ID, "failed")
	}
	s.pollMu.Unlock()
	s.broadcast()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run_id": run.ID})
}

func (s *Server) apiClientRuns(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("id")
	if _, err := s.store.GetClient(cid); err != nil {
		s.writeStoreErr(w, err)
		return
	}
	limit := 100
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 && v <= 1000 {
		limit = v
	}
	runs, err := s.store.ListRunSummariesByClient(cid, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

func (s *Server) apiValidateSchedule(w http.ResponseWriter, r *http.Request) {
	schedStr := r.URL.Query().Get("schedule")
	sched, err := cron.Parse(schedStr)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"valid": false, "error": err.Error()})
		return
	}
	now := time.Now()
	var next []int64
	t := now
	for i := 0; i < 5; i++ {
		n, err := sched.Next(t, time.Local)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"valid": false, "error": err.Error()})
			return
		}
		next = append(next, n.UnixMilli())
		t = n
	}
	// Расписания интерпретируются в локальном времени сервера (time.Local).
	writeJSON(w, http.StatusOK, map[string]any{"valid": true, "next_runs": next, "timezone": time.Local.String()})
}

// ---------- просмотр файловой системы / восстановление ----------

func (s *Server) apiFS(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("id")
	p := r.URL.Query().Get("path")
	var res protocol.FSListResult
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.CallClient(ctx, cid, protocol.MethodFSList, protocol.FSListParams{Path: p}, &res); err != nil {
		status := http.StatusBadGateway
		if strings.Contains(err.Error(), "не в сети") || strings.Contains(err.Error(), "offline") {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, apiError{Error: err.Error()})
		return
	}
	if res.Entries == nil {
		res.Entries = []protocol.FSEntry{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) apiTree(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("id")
	parent := r.URL.Query().Get("parent")
	nodes, err := s.TreeChildren(cid, parent)
	if err != nil {
		s.writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"parent": parent, "nodes": nodes})
}

func (s *Server) apiSearch(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("id")
	q := r.URL.Query().Get("q")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	res, err := s.SearchFiles(cid, q, limit)
	if err != nil {
		s.writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"query": q, "results": res})
}

func (s *Server) apiVersions(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("id")
	key := r.URL.Query().Get("path_key")
	if key == "" {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "требуется path_key"})
		return
	}
	versions, path, err := s.FileVersions(cid, key)
	if err != nil {
		s.writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": path, "path_key": strings.ToLower(key), "versions": versions})
}

// apiRestoreVersion восстанавливает выбранную версию файла на клиент в
// исходную папку. Команда restore_file ждёт завершения загрузки клиентом;
// если исходной папки нет, клиент возвращает предупреждение без ошибки.
func (s *Server) apiRestoreVersion(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("id")
	vid, err := strconv.ParseInt(r.PathValue("vid"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "некорректный идентификатор версии"})
		return
	}
	v, err := s.lookupVersionForDownload(cid, vid)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeJSON(w, http.StatusNotFound, apiError{Error: "версия файла для этого клиента не найдена"})
			return
		}
		s.writeStoreErr(w, err)
		return
	}
	params := protocol.RestoreFileParams{
		VersionID: vid, Path: v.Path, MtimeNs: v.MtimeNs, Size: v.Size, SHA256: v.SHA256,
		URL: "/agent/restore/" + strconv.FormatInt(vid, 10),
	}
	var res protocol.RestoreFileResult
	if err := s.CallClient(r.Context(), cid, protocol.MethodRestoreFile, params, &res); err != nil {
		status := http.StatusBadGateway
		if strings.Contains(err.Error(), "не в сети") || strings.Contains(err.Error(), "offline") {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, apiError{Error: err.Error()})
		return
	}
	if res.Restored {
		s.log.Infof("версия %d файла %q восстановлена клиентом %s в %s", vid, v.Path, cid, res.Path)
	} else if res.Warning != "" {
		s.log.Warnf("восстановление версии %d файла %q на клиенте %s: %s", vid, v.Path, cid, res.Warning)
	}
	writeJSON(w, http.StatusOK, res)
}

// apiRestoreFolder восстанавливает папку на клиент: сервер отправляет
// последние версии всех файлов её поддерева, клиент создаёт рядом с исходной
// папкой новую с датой в имени и скачивает туда файлы.
func (s *Server) apiRestoreFolder(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("id")
	var body struct {
		PathKey string `json:"path_key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil || strings.TrimSpace(body.PathKey) == "" {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "требуется path_key папки"})
		return
	}
	info, err := s.FolderForRestore(cid, body.PathKey)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeJSON(w, http.StatusNotFound, apiError{Error: "папка для этого клиента не найдена"})
			return
		}
		if strings.Contains(err.Error(), "нет сохранённых файлов") {
			writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
			return
		}
		s.writeStoreErr(w, err)
		return
	}
	if pathutil.Parent(info.Path) == "" {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "корневую папку восстановить нельзя"})
		return
	}
	params := protocol.RestoreFolderParams{
		Path: info.Path, MtimeNs: info.LatestMtimeNs, Files: info.Files,
	}
	var res protocol.RestoreFolderResult
	if err := s.CallClient(r.Context(), cid, protocol.MethodRestoreFolder, params, &res); err != nil {
		status := http.StatusBadGateway
		if strings.Contains(err.Error(), "не в сети") || strings.Contains(err.Error(), "offline") {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, apiError{Error: err.Error()})
		return
	}
	if res.Restored {
		s.log.Infof("папка %q восстановлена клиентом %s в %s (файлов: %d)", info.Path, cid, res.Path, res.Files)
	} else if res.Warning != "" {
		s.log.Warnf("восстановление папки %q на клиенте %s: %s", info.Path, cid, res.Warning)
	}
	writeJSON(w, http.StatusOK, res)
}

// ---------- SSE ----------

func (s *Server) apiEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "потоковая передача не поддерживается"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	ch := s.hub.Subscribe()
	defer s.hub.Unsubscribe(ch)
	fmt.Fprintf(w, "event: hello\ndata: {\"time\":%d}\n\n", nowMs())
	fl.Flush()
	keep := time.NewTicker(20 * time.Second)
	defer keep.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.ctx.Done():
			return
		case <-ch:
			fmt.Fprintf(w, "event: update\ndata: {\"time\":%d}\n\n", nowMs())
			fl.Flush()
		case <-keep.C:
			fmt.Fprintf(w, ": keepalive\n\n")
			fl.Flush()
		}
	}
}

var _ = sql.ErrNoRows
