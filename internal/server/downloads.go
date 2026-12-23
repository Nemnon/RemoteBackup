package server

import (
	"net/http"
	"strconv"
	"time"
)

// downloadActivity описывает текущее или недавно завершённое скачивание
// версии файла. Веб-интерфейс опрашивает его состояние, чтобы показывать на
// кнопке «Извлечение…» / «Скачивание… N%» и не давать нажимать её повторно.
type downloadActivity struct {
	ClientID   string
	VersionID  int64
	Token      string
	StartedAt  int64
	FinishedAt int64
	Size       int64
	Written    int64
	Phase      string // extracting | streaming | done | error
	Error      string
}

const downloadActivityKeep = 60 * time.Second

func downloadKey(clientID string, versionID int64, token string) string {
	return clientID + "|" + strconv.FormatInt(versionID, 10) + "|" + token
}

func (s *Server) cleanupDownloadsLocked(now int64) {
	keepMs := int64(downloadActivityKeep / time.Millisecond)
	for k, a := range s.downloads {
		if a.FinishedAt != 0 && now-a.FinishedAt > keepMs {
			delete(s.downloads, k)
		}
	}
}

// downloadBegin регистрирует начало скачивания и заменяет прежнюю запись с тем
// же ключом (повторная попытка с тем же токеном).
func (s *Server) downloadBegin(clientID string, versionID int64, token string, size int64) *downloadActivity {
	now := nowMs()
	act := &downloadActivity{
		ClientID: clientID, VersionID: versionID, Token: token,
		StartedAt: now, Size: size, Phase: "extracting",
	}
	s.downloadMu.Lock()
	if s.downloads == nil {
		s.downloads = map[string]*downloadActivity{}
	}
	s.cleanupDownloadsLocked(now)
	s.downloads[downloadKey(clientID, versionID, token)] = act
	s.downloadMu.Unlock()
	return act
}

func (s *Server) downloadSetSize(act *downloadActivity, size int64) {
	s.downloadMu.Lock()
	if s.downloads[downloadKey(act.ClientID, act.VersionID, act.Token)] == act {
		act.Size = size
	}
	s.downloadMu.Unlock()
}

func (s *Server) downloadSetPhase(act *downloadActivity, phase string) {
	if act == nil {
		return
	}
	s.downloadMu.Lock()
	if s.downloads[downloadKey(act.ClientID, act.VersionID, act.Token)] == act {
		act.Phase = phase
	}
	s.downloadMu.Unlock()
}

func (s *Server) downloadAddWritten(act *downloadActivity, n int) {
	if act == nil || n <= 0 {
		return
	}
	s.downloadMu.Lock()
	if s.downloads[downloadKey(act.ClientID, act.VersionID, act.Token)] == act {
		act.Written += int64(n)
	}
	s.downloadMu.Unlock()
}

// downloadFinish завершает запись. Текст ошибки сохраняется, чтобы интерфейс
// успел его показать; успешные записи тоже остаются на короткое время, чтобы
// опрос статуса не принял завершение за ещё не начавшийся запрос.
func (s *Server) downloadFinish(act *downloadActivity, errText string) {
	if act == nil {
		return
	}
	now := nowMs()
	s.downloadMu.Lock()
	if s.downloads[downloadKey(act.ClientID, act.VersionID, act.Token)] == act {
		if errText != "" {
			act.Error = errText
			act.Phase = "error"
		} else {
			act.Phase = "done"
		}
		act.FinishedAt = now
	}
	s.downloadMu.Unlock()
}

// downloadRecordError сохраняет ошибку, возникшую до создания активности
// (например, некорректный идентификатор версии), чтобы интерфейс мог её узнать.
func (s *Server) downloadRecordError(clientID string, versionID int64, token, msg string) {
	now := nowMs()
	act := &downloadActivity{
		ClientID: clientID, VersionID: versionID, Token: token,
		StartedAt: now, FinishedAt: now, Phase: "error", Error: msg,
	}
	s.downloadMu.Lock()
	if s.downloads == nil {
		s.downloads = map[string]*downloadActivity{}
	}
	s.cleanupDownloadsLocked(now)
	s.downloads[downloadKey(clientID, versionID, token)] = act
	s.downloadMu.Unlock()
}

func (s *Server) apiDownloadStatus(w http.ResponseWriter, r *http.Request) {
	clientID := r.PathValue("id")
	vid, err := strconv.ParseInt(r.PathValue("vid"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "некорректный идентификатор версии"})
		return
	}
	token := r.URL.Query().Get("dl")
	now := nowMs()
	s.downloadMu.Lock()
	s.cleanupDownloadsLocked(now)
	act := s.downloads[downloadKey(clientID, vid, token)]
	resp := map[string]any{
		"active": false, "phase": "", "written": int64(0), "size": int64(0),
		"started_at": int64(0), "error": "",
	}
	if act != nil {
		resp["active"] = act.FinishedAt == 0
		resp["phase"] = act.Phase
		resp["written"] = act.Written
		resp["size"] = act.Size
		resp["started_at"] = act.StartedAt
		resp["error"] = act.Error
	}
	s.downloadMu.Unlock()
	writeJSON(w, http.StatusOK, resp)
}
