package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"remotebackup/internal/protocol"
)

// Автоматическое обновление клиентов.
//
// Администратор кладёт актуальные сборки в каталог ClientsDir (по умолчанию
// <data>/clients) в формате:
//
//	<версия>/<os>-<arch>/remote-backup-client[.exe]
//
// например clients/2.1.0/windows-386/remote-backup-client.exe. Сервер при
// каждом опросе клиента сравнивает его версию с самой новой сборкой для его
// платформы. Если клиент в сети, включён, простаивает (нет активных и
// ожидающих запусков) и его версия устарела, сервер отправляет ему команду
// update_client. Клиент скачивает сборку по HTTP с порта агента (с заголовком
// X-Client-ID), проверяет SHA-256, заменяет свой исполняемый файл и
// перезапускается. Пока идёт обновление, новые запуски клиенту не выдаются.

const (
	updateStateUpdating    = "updating"
	updateStateError       = "error"
	updateStateUnsupported = "unsupported"

	defaultClientUpdateRetry = 2 * time.Minute
	clientUpdateCallTimeout  = 15 * time.Second
)

type clientRelease struct {
	Version  string
	Platform string
	OS       string
	Arch     string
	Path     string
	Size     int64
	SHA256   string
	ModTime  time.Time
}

type cachedReleaseHash struct {
	size    int64
	modTime int64
	sha     string
}

// ClientsDir возвращает каталог сборок клиентов (для журнала и тестов).
func (s *Server) ClientsDir() string { return s.clientsDir }

// ---------- сравнение версий ----------

type semver struct {
	nums [4]int
	n    int
	pre  []string
}

func parseSemver(s string) (semver, bool) {
	var v semver
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "v"), "V")
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	if i := strings.IndexByte(s, '-'); i >= 0 {
		pre := s[i+1:]
		s = s[:i]
		if pre == "" {
			return v, false
		}
		v.pre = strings.Split(pre, ".")
		for _, id := range v.pre {
			if id == "" {
				return v, false
			}
		}
	}
	if s == "" {
		return v, false
	}
	parts := strings.Split(s, ".")
	if len(parts) > 4 {
		return v, false
	}
	for i, p := range parts {
		if p == "" {
			return v, false
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return v, false
			}
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, false
		}
		v.nums[i] = n
	}
	v.n = len(parts)
	return v, true
}

func (a semver) compare(b semver) int {
	for i := 0; i < 4; i++ {
		if a.nums[i] < b.nums[i] {
			return -1
		}
		if a.nums[i] > b.nums[i] {
			return 1
		}
	}
	if len(a.pre) == 0 && len(b.pre) == 0 {
		return 0
	}
	if len(a.pre) == 0 {
		return 1
	}
	if len(b.pre) == 0 {
		return -1
	}
	for i := 0; i < len(a.pre) && i < len(b.pre); i++ {
		x, y := a.pre[i], b.pre[i]
		if x == y {
			continue
		}
		xn, xerr := strconv.ParseUint(x, 10, 64)
		yn, yerr := strconv.ParseUint(y, 10, 64)
		switch {
		case xerr == nil && yerr == nil:
			if xn < yn {
				return -1
			}
			if xn > yn {
				return 1
			}
		case xerr == nil:
			return -1
		case yerr == nil:
			return 1
		default:
			if x < y {
				return -1
			}
			return 1
		}
	}
	if len(a.pre) < len(b.pre) {
		return -1
	}
	if len(a.pre) > len(b.pre) {
		return 1
	}
	return 0
}

// compareClientVersions сравнивает версии клиента и сборки. Версия клиента,
// которую не удалось разобрать как semver, считается устаревшей по отношению к
// корректной версии сборки.
func compareClientVersions(clientVersion, releaseVersion string) int {
	if clientVersion == releaseVersion {
		return 0
	}
	a, oka := parseSemver(clientVersion)
	b, okb := parseSemver(releaseVersion)
	if !oka && !okb {
		return strings.Compare(clientVersion, releaseVersion)
	}
	if !oka {
		return -1
	}
	if !okb {
		return 1
	}
	return a.compare(b)
}

// ---------- сканирование каталога сборок ----------

func platformKey(osName, arch string) string {
	return strings.ToLower(strings.TrimSpace(osName)) + "-" + strings.ToLower(strings.TrimSpace(arch))
}

func splitPlatform(platform string) (osName, arch string, ok bool) {
	i := strings.LastIndexByte(platform, '-')
	if i <= 0 || i == len(platform)-1 {
		return "", "", false
	}
	return platform[:i], platform[i+1:], true
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// releaseFileInfo возвращает сведения о файле сборки, используя кэш SHA-256.
func (s *Server) releaseFileInfo(path, version, platform, osName, arch string, fi os.FileInfo) (*clientRelease, bool) {
	size, mtime := fi.Size(), fi.ModTime().UnixNano()
	s.releaseMu.Lock()
	cached, ok := s.releaseCache[path]
	if ok && cached.size == size && cached.modTime == mtime {
		s.releaseMu.Unlock()
		return &clientRelease{
			Version: version, Platform: platform, OS: osName, Arch: arch,
			Path: path, Size: size, SHA256: cached.sha, ModTime: fi.ModTime(),
		}, cached.sha != ""
	}
	sha, err := fileSHA256(path)
	if err != nil {
		s.releaseMu.Unlock()
		s.log.Warnf("чтение сборки клиента %s: %v", path, err)
		return nil, false
	}
	if s.releaseCache == nil {
		s.releaseCache = map[string]cachedReleaseHash{}
	}
	s.releaseCache[path] = cachedReleaseHash{size: size, modTime: mtime, sha: sha}
	s.releaseMu.Unlock()
	return &clientRelease{
		Version: version, Platform: platform, OS: osName, Arch: arch,
		Path: path, Size: size, SHA256: sha, ModTime: fi.ModTime(),
	}, true
}

// scanClientReleases читает каталог сборок и возвращает для каждой платформы
// список версий, отсортированный от новой к старой.
func (s *Server) scanClientReleases() map[string][]*clientRelease {
	out := map[string][]*clientRelease{}
	entries, err := os.ReadDir(s.clientsDir)
	if err != nil {
		return out
	}
	for _, ve := range entries {
		if !ve.IsDir() {
			continue
		}
		verName := ve.Name()
		if _, ok := parseSemver(verName); !ok {
			continue
		}
		vdir := filepath.Join(s.clientsDir, verName)
		pEntries, err := os.ReadDir(vdir)
		if err != nil {
			continue
		}
		for _, pe := range pEntries {
			if !pe.IsDir() {
				continue
			}
			platform := strings.ToLower(pe.Name())
			osName, arch, ok := splitPlatform(platform)
			if !ok {
				continue
			}
			binName := "remote-backup-client"
			if osName == "windows" {
				binName += ".exe"
			}
			p := filepath.Join(vdir, pe.Name(), binName)
			fi, err := os.Stat(p)
			if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 {
				continue
			}
			rel, ok := s.releaseFileInfo(p, verName, platform, osName, arch, fi)
			if !ok {
				continue
			}
			out[platform] = append(out[platform], rel)
		}
	}
	for platform := range out {
		rels := out[platform]
		sort.SliceStable(rels, func(i, j int) bool {
			vi, _ := parseSemver(rels[i].Version)
			vj, _ := parseSemver(rels[j].Version)
			if c := vi.compare(vj); c != 0 {
				return c > 0
			}
			return rels[i].Version > rels[j].Version
		})
		out[platform] = rels
	}
	return out
}

// latestClientRelease возвращает самую новую сборку для платформы или nil.
func (s *Server) latestClientRelease(osName, arch string) *clientRelease {
	if strings.TrimSpace(osName) == "" || strings.TrimSpace(arch) == "" {
		return nil
	}
	rels := s.scanClientReleases()[platformKey(osName, arch)]
	if len(rels) == 0 {
		return nil
	}
	return rels[0]
}

// lookupClientRelease находит конкретную сборку по платформе и версии.
func (s *Server) lookupClientRelease(platform, version string) *clientRelease {
	platform = strings.ToLower(strings.TrimSpace(platform))
	rels := s.scanClientReleases()[platform]
	for _, r := range rels {
		if r.Version == version {
			return r
		}
	}
	return nil
}

// clientUpdateURL формирует путь HTTP-запроса на порту агента.
func clientUpdateURL(platform, version string) string {
	return "/agent/client-update/" + url.PathEscape(platform) + "/" + url.PathEscape(version)
}

// ---------- HTTP-выдача сборки ----------

func (s *Server) handleClientUpdateDownload(w http.ResponseWriter, r *http.Request) {
	platform := r.PathValue("platform")
	version := r.PathValue("version")
	rel := s.lookupClientRelease(platform, version)
	if rel == nil {
		writeUploadErr(w, http.StatusNotFound, "not_found", "сборка клиента не найдена", 0)
		return
	}
	f, err := os.Open(rel.Path)
	if err != nil {
		s.log.Warnf("выдача сборки клиента %s: %v", rel.Path, err)
		writeUploadErr(w, http.StatusNotFound, "not_found", "сборка клиента недоступна", 0)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(rel.Size, 10))
	w.Header().Set("X-Content-SHA256", rel.SHA256)
	s.log.Debugf("клиент %s скачивает сборку %s для %s", strings.TrimSpace(r.Header.Get(clientIDHeader)), rel.Version, rel.Platform)
	// ServeContent поддерживает Range и корректно отдаёт файл фиксированного размера.
	http.ServeContent(w, r, filepath.Base(rel.Path), rel.ModTime, f)
}

// ---------- согласование состояния обновления ----------

func (s *Server) clearClientUpdateLocked(client *Client) bool {
	if client.UpdateState == "" && client.UpdateVersion == "" && client.UpdatePhase == "" &&
		client.UpdateError == "" && client.UpdateProgress == 0 && client.UpdateTotal == 0 && client.UpdateAt == 0 {
		return false
	}
	client.UpdateState, client.UpdateVersion, client.UpdatePhase = "", "", ""
	client.UpdateError = ""
	client.UpdateProgress, client.UpdateTotal, client.UpdateAt = 0, 0, 0
	if err := s.store.ClearClientUpdate(client.ID); err != nil {
		s.log.Warnf("сброс состояния обновления клиента %s: %v", client.ID, err)
	}
	return true
}

// setClientUpdateLocked сохраняет новое состояние обновления в базе и в
// переданной структуре клиента.
func (s *Server) setClientUpdateLocked(client *Client, state, version, phase, errText string, progress, total int64) {
	now := nowMs()
	client.UpdateState, client.UpdateVersion, client.UpdatePhase = state, version, phase
	client.UpdateError = errText
	client.UpdateProgress, client.UpdateTotal, client.UpdateAt = progress, total, now
	if err := s.store.UpdateClientUpdate(client.ID, state, version, phase, errText, progress, total, now); err != nil {
		s.log.Warnf("сохранение состояния обновления клиента %s: %v", client.ID, err)
	}
}

// syncClientUpdateLocked переносит в базу сведения об обновлении из ответа
// status. Возвращает true, если видимое состояние изменилось.
func (s *Server) syncClientUpdateLocked(client *Client, st *protocol.StatusResult) bool {
	us := st.Update
	before := *client
	if us != nil {
		errText := us.Error
		if errText == "" && us.Phase == protocol.UpdatePhaseError {
			errText = "ошибка обновления клиента"
		}
		switch us.Phase {
		case protocol.UpdatePhaseError:
			if client.UpdateState != updateStateError || client.UpdateVersion != us.TargetVersion ||
				client.UpdatePhase != "" || client.UpdateError != errText ||
				client.UpdateProgress != us.Downloaded || client.UpdateTotal != us.Total {
				client.UpdateState = updateStateError
				client.UpdateVersion = us.TargetVersion
				client.UpdatePhase = ""
				client.UpdateError = errText
				client.UpdateProgress = us.Downloaded
				client.UpdateTotal = us.Total
				client.UpdateAt = nowMs()
			}
		case protocol.UpdatePhaseDownloading, protocol.UpdatePhaseVerifying, protocol.UpdatePhaseRestarting:
			progress, total := us.Downloaded, us.Total
			if total <= 0 {
				total = client.UpdateTotal
			}
			if us.Phase == protocol.UpdatePhaseRestarting && total > 0 {
				progress = total
			}
			if client.UpdateState != updateStateUpdating || client.UpdateVersion != us.TargetVersion ||
				client.UpdatePhase != us.Phase || client.UpdateError != "" ||
				client.UpdateProgress != progress || client.UpdateTotal != total {
				client.UpdateState = updateStateUpdating
				client.UpdateVersion = us.TargetVersion
				client.UpdatePhase = us.Phase
				client.UpdateError = ""
				client.UpdateProgress = progress
				client.UpdateTotal = total
				client.UpdateAt = nowMs()
			}
		default:
			s.log.Warnf("клиент %s сообщил о неизвестной фазе обновления %q", client.ID, us.Phase)
		}
	} else if client.UpdateState == updateStateUpdating {
		// Сервер считал, что обновление идёт, но клиент больше не сообщает о
		// нём, а его версия не изменилась (например, процесс был перезапущен
		// вручную во время загрузки). Разрешаем повтор после паузы.
		msg := "процесс обновления прерван (клиент перезапустился без обновления)"
		if client.UpdatePhase == protocol.UpdatePhaseRestarting {
			msg = "клиент перезапустился, но версия не изменилась"
		}
		client.UpdateState = updateStateError
		client.UpdatePhase = ""
		client.UpdateError = msg
		client.UpdateAt = nowMs()
	}
	changed := client.UpdateState != before.UpdateState || client.UpdateVersion != before.UpdateVersion ||
		client.UpdatePhase != before.UpdatePhase || client.UpdateError != before.UpdateError ||
		client.UpdateProgress != before.UpdateProgress || client.UpdateTotal != before.UpdateTotal ||
		client.UpdateAt != before.UpdateAt
	if changed {
		if err := s.store.UpdateClientUpdate(client.ID, client.UpdateState, client.UpdateVersion, client.UpdatePhase,
			client.UpdateError, client.UpdateProgress, client.UpdateTotal, client.UpdateAt); err != nil {
			s.log.Warnf("сохранение состояния обновления клиента %s: %v", client.ID, err)
		}
		if before.UpdateState != client.UpdateState || before.UpdateError != client.UpdateError {
			s.log.Infof("обновление клиента %s: состояние %q -> %q, версия %s, фаза %s, ошибка %q",
				client.ID, before.UpdateState, client.UpdateState, client.UpdateVersion, client.UpdatePhase, client.UpdateError)
		}
	}
	return changed
}

// handleHelloUpdateLocked вызывается после hello клиента: при смене версии
// состояние обновления сбрасывается, а перезапуск со старой версией считается
// ошибкой обновления.
func (s *Server) handleHelloUpdateLocked(client *Client, oldVersion, newVersion string) bool {
	if oldVersion != newVersion {
		if s.clearClientUpdateLocked(client) {
			if oldVersion != "" && newVersion != "" {
				s.log.Infof("клиент %s обновился: версия %s -> %s", client.ID, oldVersion, newVersion)
			}
		}
		return true
	}
	if client.UpdateState == updateStateUpdating && client.UpdatePhase == protocol.UpdatePhaseRestarting {
		msg := fmt.Sprintf("клиент перезапустился, но версия не изменилась (%s)", newVersion)
		s.setClientUpdateLocked(client, updateStateError, client.UpdateVersion, "", msg, client.UpdateProgress, client.UpdateTotal)
		s.log.Warnf("обновление клиента %s: %s", client.ID, msg)
		return true
	}
	return false
}

// maybeStartClientUpdateLocked отправляет клиенту команду обновления, если
// его версия устарела, он простаивает и обновление ещё не выполняется и не
// заблокировано ошибкой/неподдерживаемой версией. Вызывающий держит pollMu и
// уже убедился, что у клиента нет активного запуска и очереди.
func (s *Server) maybeStartClientUpdateLocked(ac *agentConn, client *Client) bool {
	if ac.isClosed() || !client.Enabled {
		return false
	}
	rel := s.latestClientRelease(client.OS, client.Arch)
	if rel == nil {
		// Сборок для платформы нет — обновлять нечем. Устаревшее состояние
		// обновления (например, после удаления сборки) не держим.
		if client.UpdateState == updateStateUpdating {
			msg := "актуальная сборка клиента для платформы " + platformKey(client.OS, client.Arch) + " не найдена на сервере"
			s.setClientUpdateLocked(client, updateStateError, client.UpdateVersion, "", msg, client.UpdateProgress, client.UpdateTotal)
			return true
		}
		return false
	}
	if compareClientVersions(client.Version, rel.Version) >= 0 {
		return s.clearClientUpdateLocked(client)
	}
	switch client.UpdateState {
	case updateStateUpdating, updateStateUnsupported:
		return false
	case updateStateError:
		retry := s.cfg.ClientUpdateRetry
		if retry <= 0 {
			retry = defaultClientUpdateRetry
		}
		if nowMs()-client.UpdateAt < retry.Milliseconds() {
			return false
		}
	}
	if queued, err := s.store.ListQueuedRunsForClient(client.ID); err != nil || len(queued) > 0 {
		return false
	}
	params := protocol.UpdateClientParams{
		Version: rel.Version,
		URL:     clientUpdateURL(rel.Platform, rel.Version),
		SHA256:  rel.SHA256,
		Size:    rel.Size,
	}
	ctx, cancel := context.WithTimeout(s.ctx, clientUpdateCallTimeout)
	var res protocol.UpdateClientResult
	err := ac.Call(ctx, protocol.MethodUpdateClient, params, &res)
	cancel()
	if err != nil {
		var re *remoteError
		if errors.As(err, &re) {
			msg := "клиент отклонил команду обновления: " + re.msg
			state := updateStateError
			if strings.Contains(strings.ToLower(re.msg), "неизвестный метод") {
				state = updateStateUnsupported
				msg = "клиент не поддерживает автоматическое обновление (требуется однократное обновление вручную)"
			}
			s.setClientUpdateLocked(client, state, rel.Version, "", msg, 0, rel.Size)
			s.log.Warnf("обновление клиента %s до %s: %s", client.ID, rel.Version, msg)
			return true
		}
		s.log.Warnf("отправка команды обновления клиенту %s: %v", client.ID, err)
		return false
	}
	if !res.Accepted {
		s.setClientUpdateLocked(client, updateStateError, rel.Version, "", "клиент не принял команду обновления", 0, rel.Size)
		s.log.Warnf("клиент %s не принял команду обновления до %s", client.ID, rel.Version)
		return true
	}
	phase := res.Phase
	if phase == "" {
		phase = protocol.UpdatePhaseDownloading
	}
	s.setClientUpdateLocked(client, updateStateUpdating, rel.Version, phase, "", 0, rel.Size)
	s.log.Infof("клиенту %s (%s/%s, версия %s) отправлена команда обновления до версии %s (%s, %d байт, SHA-256 %s)",
		client.ID, client.OS, client.Arch, client.Version, rel.Version, rel.Platform, rel.Size, rel.SHA256)
	return true
}
