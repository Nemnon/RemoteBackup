package server

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"remotebackup/internal/protocol"
)

func TestSemverComparison(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"2.0.1", "2.1.0", -1},
		{"2.1.0", "2.0.9", 1},
		{"2.1.0", "2.1.0", 0},
		{"v2.1.0", "2.1.0", 0},
		{"2.1", "2.1.0", 0},
		{"2.10.0", "2.9.9", 1},
		{"2.1.0", "2.1.0-rc.1", 1},
		{"2.1.0-rc.1", "2.1.0-rc.2", -1},
		{"2.1.0-rc.1", "2.1.0-beta.9", 1},
		{"2.1.0-alpha", "2.1.0-alpha.1", -1},
		{"2.1.0+build5", "2.1.0", 0},
		{"dev-build", "2.1.0", -1},
	}
	for _, tc := range cases {
		got := compareClientVersions(tc.a, tc.b)
		if sign(got) != tc.want {
			t.Errorf("compareClientVersions(%q,%q)=%d, ожидалось %d", tc.a, tc.b, got, tc.want)
		}
	}
	for _, bad := range []string{"", "abc", "1..2", "1.2-", "1.2.3.4.5", "1.2.x", "-1.2.3"} {
		if _, ok := parseSemver(bad); ok {
			t.Errorf("parseSemver(%q) должен был завершиться ошибкой", bad)
		}
	}
}

func sign(v int) int {
	switch {
	case v < 0:
		return -1
	case v > 0:
		return 1
	}
	return 0
}

func writeReleaseFile(t *testing.T, clientsDir, version, platform string, content []byte) string {
	t.Helper()
	osName, _, _ := splitPlatform(platform)
	bin := "remote-backup-client"
	if osName == "windows" {
		bin += ".exe"
	}
	p := filepath.Join(clientsDir, version, platform, bin)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, content, 0644); err != nil {
		t.Fatal(err)
	}
	return p
}

func newUpdateTestServer(t *testing.T, clientsDir string, retry time.Duration) *Server {
	t.Helper()
	if clientsDir == "" {
		clientsDir = filepath.Join(t.TempDir(), "clients")
	}
	s, err := New(Config{
		WebAddr: "127.0.0.1:0", AgentAddr: "127.0.0.1:0",
		DataDir: filepath.Join(t.TempDir(), "data"), ClientsDir: clientsDir,
		AdminPassword: "pw", PollInterval: 20 * time.Millisecond,
		ClientUpdateRetry: retry,
		Log:               log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := s.Start(context.Background()); err != nil {
		s.Close()
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func createUpdateTestClient(t *testing.T, s *Server, osName, arch, version string) *Client {
	t.Helper()
	c, err := s.store.CreateClient("test-client")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpdateClientHello(c.ID, osName, arch, version, "host", "127.0.0.1", []protocol.Root{{Path: "/", Label: "/"}}); err != nil {
		t.Fatal(err)
	}
	c, err = s.store.GetClient(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func contentSHA(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestClientReleaseScanAndDownloadEndpoint(t *testing.T) {
	clientsDir := filepath.Join(t.TempDir(), "clients")
	oldWin := []byte("windows-386-2.0.1")
	newWin := []byte("windows-386-2.1.0")
	newestWin := []byte("windows-386-2.10.0")
	linux := []byte("linux-amd64-2.1.0")
	writeReleaseFile(t, clientsDir, "2.0.1", "windows-386", oldWin)
	writeReleaseFile(t, clientsDir, "2.1.0", "windows-386", newWin)
	writeReleaseFile(t, clientsDir, "2.10.0", "windows-386", newestWin)
	writeReleaseFile(t, clientsDir, "2.1.0", "linux-amd64", linux)
	// Каталоги с недопустимой версией и без файла сборки игнорируются.
	writeReleaseFile(t, clientsDir, "latest", "windows-386", []byte("ignored"))
	if err := os.MkdirAll(filepath.Join(clientsDir, "3.0.0", "windows-386"), 0755); err != nil {
		t.Fatal(err)
	}

	s := newUpdateTestServer(t, clientsDir, 0)
	rel := s.latestClientRelease("windows", "386")
	if rel == nil || rel.Version != "2.10.0" || string(mustReadFile(t, rel.Path)) != string(newestWin) {
		t.Fatalf("последняя сборка windows-386: %+v", rel)
	}
	if rel := s.latestClientRelease("linux", "amd64"); rel == nil || rel.Version != "2.1.0" {
		t.Fatalf("последняя сборка linux-amd64: %+v", rel)
	}
	if rel := s.latestClientRelease("windows", "amd64"); rel != nil {
		t.Fatalf("неожиданная сборка для windows-amd64: %+v", rel)
	}
	rel210 := s.lookupClientRelease("windows-386", "2.1.0")
	if rel210 == nil || rel210.Size != int64(len(newWin)) || rel210.SHA256 != contentSHA(newWin) {
		t.Fatalf("сборка 2.1.0 windows-386: %+v", rel210)
	}
	if got := s.lookupClientRelease("windows-386", "9.9.9"); got != nil {
		t.Fatalf("несуществующая версия найдена: %+v", got)
	}
	if got := s.lookupClientRelease("linux-amd64", "2.0.1"); got != nil {
		t.Fatalf("несуществующая сборка linux найдена: %+v", got)
	}

	c := createUpdateTestClient(t, s, "windows", "386", "2.0.1")
	h := s.agentHTTPHandler()
	do := func(method, path, clientID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if clientID != "" {
			req.Header.Set(clientIDHeader, clientID)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := do("GET", "/agent/client-update/windows-386/2.1.0", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("без X-Client-ID: статус %d", rec.Code)
	}
	if rec := do("GET", "/agent/client-update/windows-386/2.1.0", "c-unknown"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("неизвестный клиент: статус %d", rec.Code)
	}
	rec := do("GET", "/agent/client-update/windows-386/2.1.0", c.ID)
	if rec.Code != http.StatusOK || rec.Body.String() != string(newWin) {
		t.Fatalf("выдача сборки: статус %d, тело %q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Content-SHA256") != contentSHA(newWin) {
		t.Fatalf("заголовок X-Content-SHA256: %q", rec.Header().Get("X-Content-SHA256"))
	}
	if rec := do("GET", "/agent/client-update/windows-386/9.9.9", c.ID); rec.Code != http.StatusNotFound {
		t.Fatalf("несуществующая версия: статус %d", rec.Code)
	}
	if err := s.store.UpdateClient(c.ID, c.Name, false, c.TempDir); err != nil {
		t.Fatal(err)
	}
	if rec := do("GET", "/agent/client-update/windows-386/2.1.0", c.ID); rec.Code != http.StatusForbidden {
		t.Fatalf("отключённый клиент: статус %d", rec.Code)
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// ---------- поддельный агент для проверки processStatus ----------

type fakeProtocolAgent struct {
	mu           sync.Mutex
	status       protocol.StatusResult
	updateReqs   []protocol.UpdateClientParams
	updateErr    string
	startRuns    int
	acceptStarts bool
}

func (f *fakeProtocolAgent) handle(method string, params json.RawMessage) (any, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch method {
	case protocol.MethodStatus:
		return f.status, ""
	case protocol.MethodUpdateClient:
		var p protocol.UpdateClientParams
		_ = json.Unmarshal(params, &p)
		f.updateReqs = append(f.updateReqs, p)
		if f.updateErr != "" {
			return nil, f.updateErr
		}
		f.status.Update = &protocol.UpdateStatus{
			TargetVersion: p.Version, Phase: protocol.UpdatePhaseDownloading, Total: p.Size,
		}
		return protocol.UpdateClientResult{Accepted: true, Version: p.Version, Phase: protocol.UpdatePhaseDownloading}, ""
	case protocol.MethodStartRun:
		f.startRuns++
		return protocol.StartRunResult{Accepted: true}, ""
	case protocol.MethodAckRun:
		return struct{}{}, ""
	case protocol.MethodCancelRun:
		return protocol.CancelRunResult{Accepted: true}, ""
	default:
		return nil, "неизвестный метод"
	}
}

func (f *fakeProtocolAgent) setUpdate(u *protocol.UpdateStatus) {
	f.mu.Lock()
	f.status.Update = u
	f.mu.Unlock()
}

func (f *fakeProtocolAgent) currentStatus() protocol.StatusResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *fakeProtocolAgent) updateRequests() []protocol.UpdateClientParams {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]protocol.UpdateClientParams(nil), f.updateReqs...)
}

func (f *fakeProtocolAgent) startRunCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.startRuns
}

// newFakeAgentConn создаёт пару net.Pipe: со стороны сервера — agentConn, со
// стороны «клиента» — цикл чтения запросов и вызова handle.
func newFakeAgentConn(t *testing.T, s *Server, clientID string, handle func(method string, params json.RawMessage) (any, string)) (*agentConn, func()) {
	t.Helper()
	srvConn, cliConn := net.Pipe()
	ac := newAgentConn(s, clientID, srvConn, bufio.NewReader(srvConn))
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cliConn.Close()
		br := bufio.NewReader(cliConn)
		for {
			line, err := protocol.ReadMessage(br)
			if err != nil {
				return
			}
			var req protocol.Request
			if err := protocol.Decode(line, protocol.TypeRequest, &req); err != nil {
				return
			}
			res, errText := handle(req.Method, req.Params)
			resp := protocol.Response{Type: protocol.TypeResponse, ID: req.ID, Error: errText}
			if errText == "" && res != nil {
				b, err := json.Marshal(res)
				if err != nil {
					return
				}
				resp.Result = b
			}
			_ = cliConn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := protocol.WriteMessage(cliConn, nil, resp); err != nil {
				return
			}
		}
	}()
	cleanup := func() {
		ac.close(errors.New("тест завершён"))
		_ = cliConn.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	return ac, cleanup
}

func TestClientUpdateTriggerProgressGateAndResume(t *testing.T) {
	clientsDir := filepath.Join(t.TempDir(), "clients")
	content := []byte("new-client-binary-content-2.1.0")
	writeReleaseFile(t, clientsDir, "2.1.0", "windows-386", content)
	s := newUpdateTestServer(t, clientsDir, 0)
	c := createUpdateTestClient(t, s, "windows", "386", "2.0.1")

	fake := &fakeProtocolAgent{}
	ac, cleanup := newFakeAgentConn(t, s, c.ID, fake.handle)
	defer cleanup()

	// 1. Простаивающий устаревший клиент получает команду обновления.
	s.processStatus(ac, &protocol.StatusResult{Now: nowMs()})
	reqs := fake.updateRequests()
	if len(reqs) != 1 {
		t.Fatalf("ожидалась 1 команда обновления, получено %d", len(reqs))
	}
	want := protocol.UpdateClientParams{
		Version: "2.1.0",
		URL:     "/agent/client-update/windows-386/2.1.0",
		SHA256:  contentSHA(content),
		Size:    int64(len(content)),
	}
	if reqs[0] != want {
		t.Fatalf("параметры update_client:\n получено %+v\n ожидалось %+v", reqs[0], want)
	}
	got, _ := s.store.GetClient(c.ID)
	if got.UpdateState != updateStateUpdating || got.UpdateVersion != "2.1.0" ||
		got.UpdatePhase != protocol.UpdatePhaseDownloading || got.UpdateTotal != int64(len(content)) ||
		got.UpdateProgress != 0 || got.UpdateError != "" || got.UpdateAt == 0 {
		t.Fatalf("состояние клиента после отправки команды: %+v", got)
	}
	if !s.clientHasActiveWork(c.ID) {
		t.Fatal("во время обновления клиент должен опрашиваться часто")
	}

	// 2. Прогресс из status переносится в базу.
	fake.setUpdate(&protocol.UpdateStatus{
		TargetVersion: "2.1.0", Phase: protocol.UpdatePhaseDownloading,
		Downloaded: 7, Total: int64(len(content)),
	})
	s.processStatus(ac, &protocol.StatusResult{Update: fake.currentStatus().Update, Now: nowMs()})
	got, _ = s.store.GetClient(c.ID)
	if got.UpdateState != updateStateUpdating || got.UpdateProgress != 7 || got.UpdatePhase != protocol.UpdatePhaseDownloading {
		t.Fatalf("состояние клиента после прогресса: %+v", got)
	}
	if len(fake.updateRequests()) != 1 {
		t.Fatalf("во время обновления команда не должна отправляться повторно")
	}

	// 3. Пока идёт обновление, поставленный в очередь запуск не выдаётся.
	job := &Job{ClientID: c.ID, Name: "job", Folders: []string{"/data"}, Schedule: "0 0 1 1 *", Preset: "fast", MaxFull: 1, MaxDiff: 0, Enabled: true}
	if err := s.store.CreateJob(job); err != nil {
		t.Fatal(err)
	}
	run, err := s.EnqueueManualRun(job.ID)
	if err != nil {
		t.Fatalf("EnqueueManualRun: %v", err)
	}
	fake.setUpdate(&protocol.UpdateStatus{
		TargetVersion: "2.1.0", Phase: protocol.UpdatePhaseVerifying,
		Downloaded: int64(len(content)), Total: int64(len(content)),
	})
	panicIfUpdateStatusNil := fake.currentStatus().Update
	if panicIfUpdateStatusNil == nil {
		t.Fatal("тестовый статус обновления потерян")
	}
	s.processStatus(ac, &protocol.StatusResult{Update: panicIfUpdateStatusNil, Now: nowMs()})
	if fake.startRunCount() != 0 {
		t.Fatalf("во время обновления была отправлена команда start_run (%d)", fake.startRunCount())
	}
	if r, _ := s.store.GetRun(run.ID); r.Status != "queued" {
		t.Fatalf("запуск должен остаться в очереди, получено состояние %q", r.Status)
	}
	got, _ = s.store.GetClient(c.ID)
	if got.UpdatePhase != protocol.UpdatePhaseVerifying || got.UpdateProgress != int64(len(content)) {
		t.Fatalf("состояние после проверки: %+v", got)
	}

	// 4. Ошибка обновления снимает блокировку выдачи запусков (после паузы
	// повтора), и ожидающий запуск отправляется клиенту.
	fake.setUpdate(&protocol.UpdateStatus{
		TargetVersion: "2.1.0", Phase: protocol.UpdatePhaseError,
		Downloaded: 3, Total: int64(len(content)), Error: "сервер недоступен",
	})
	s.processStatus(ac, &protocol.StatusResult{Update: fake.currentStatus().Update, Now: nowMs()})
	got, _ = s.store.GetClient(c.ID)
	if got.UpdateState != updateStateError || got.UpdateError != "сервер недоступен" {
		t.Fatalf("состояние ошибки обновления: %+v", got)
	}
	if fake.startRunCount() != 1 {
		t.Fatalf("после ошибки обновления ожидался запуск из очереди, start_run=%d", fake.startRunCount())
	}
	if r, _ := s.store.GetRun(run.ID); r.Status != "dispatched" {
		t.Fatalf("ожидался запуск в состоянии dispatched, получено %q", r.Status)
	}
	if len(fake.updateRequests()) != 1 {
		t.Fatalf("сразу после ошибки повторная команда обновления не должна отправляться")
	}
}

func TestClientUpdateUnsupportedCooldownAndInterruption(t *testing.T) {
	clientsDir := filepath.Join(t.TempDir(), "clients")
	content := []byte("new-client-binary-content-2.1.0")
	writeReleaseFile(t, clientsDir, "2.1.0", "windows-386", content)

	t.Run("старый клиент не поддерживает метод", func(t *testing.T) {
		s := newUpdateTestServer(t, clientsDir, 10*time.Millisecond)
		c := createUpdateTestClient(t, s, "windows", "386", "2.0.1")
		fake := &fakeProtocolAgent{updateErr: `неизвестный метод "update_client"`}
		ac, cleanup := newFakeAgentConn(t, s, c.ID, fake.handle)
		defer cleanup()

		s.processStatus(ac, &protocol.StatusResult{Now: nowMs()})
		got, _ := s.store.GetClient(c.ID)
		if got.UpdateState != updateStateUnsupported || got.UpdateVersion != "2.1.0" ||
			!strings.Contains(got.UpdateError, "не поддерживает") {
			t.Fatalf("состояние неподдерживаемого обновления: %+v", got)
		}
		time.Sleep(30 * time.Millisecond)
		s.processStatus(ac, &protocol.StatusResult{Now: nowMs()})
		if n := len(fake.updateRequests()); n != 1 {
			t.Fatalf("неподдерживаемая команда не должна повторяться: запросов %d", n)
		}
		// Ручное обновление клиента (смена версии в hello) сбрасывает состояние.
		s.pollMu.Lock()
		s.handleHelloUpdateLocked(got, "2.0.1", "2.1.0")
		s.pollMu.Unlock()
		got, _ = s.store.GetClient(c.ID)
		if got.UpdateState != "" || got.UpdateVersion != "" || got.UpdateError != "" || got.UpdatePhase != "" {
			t.Fatalf("состояние не сброшено после смены версии: %+v", got)
		}
	})

	t.Run("пауза перед повтором после ошибки", func(t *testing.T) {
		// Пауза заметно больше времени, которое занимают обращения к базе,
		// чтобы проверка не зависела от скорости диска.
		s := newUpdateTestServer(t, clientsDir, 300*time.Millisecond)
		c := createUpdateTestClient(t, s, "windows", "386", "2.0.1")
		fake := &fakeProtocolAgent{}
		ac, cleanup := newFakeAgentConn(t, s, c.ID, fake.handle)
		defer cleanup()

		s.processStatus(ac, &protocol.StatusResult{Now: nowMs()})
		if n := len(fake.updateRequests()); n != 1 {
			t.Fatalf("ожидалась 1 команда обновления, получено %d", n)
		}
		fake.setUpdate(&protocol.UpdateStatus{
			TargetVersion: "2.1.0", Phase: protocol.UpdatePhaseError,
			Downloaded: 5, Total: int64(len(content)), Error: "обрыв связи",
		})
		s.processStatus(ac, &protocol.StatusResult{Update: fake.currentStatus().Update, Now: nowMs()})
		got, _ := s.store.GetClient(c.ID)
		if got.UpdateState != updateStateError || got.UpdateError != "обрыв связи" || got.UpdateProgress != 5 {
			t.Fatalf("состояние после ошибки: %+v", got)
		}
		// Сразу же повтор не отправляется.
		s.processStatus(ac, &protocol.StatusResult{Update: fake.currentStatus().Update, Now: nowMs()})
		if n := len(fake.updateRequests()); n != 1 {
			t.Fatalf("повтор до истечения паузы: запросов %d", n)
		}
		time.Sleep(450 * time.Millisecond)
		s.processStatus(ac, &protocol.StatusResult{Update: fake.currentStatus().Update, Now: nowMs()})
		if n := len(fake.updateRequests()); n != 2 {
			t.Fatalf("после паузы ожидался повтор команды обновления: запросов %d", n)
		}
		got, _ = s.store.GetClient(c.ID)
		if got.UpdateState != updateStateUpdating || got.UpdateError != "" || got.UpdateProgress != 0 ||
			got.UpdatePhase != protocol.UpdatePhaseDownloading {
			t.Fatalf("состояние после повтора: %+v", got)
		}
	})

	t.Run("прерванное обновление и перезапуск со старой версией", func(t *testing.T) {
		s := newUpdateTestServer(t, clientsDir, time.Hour)
		c := createUpdateTestClient(t, s, "windows", "386", "2.0.1")
		fake := &fakeProtocolAgent{}
		ac, cleanup := newFakeAgentConn(t, s, c.ID, fake.handle)
		defer cleanup()

		s.processStatus(ac, &protocol.StatusResult{Now: nowMs()})
		// Клиент перезапустился и больше не сообщает об обновлении, версия старая.
		fake.setUpdate(nil)
		s.processStatus(ac, &protocol.StatusResult{Now: nowMs()})
		got, _ := s.store.GetClient(c.ID)
		if got.UpdateState != updateStateError || !strings.Contains(got.UpdateError, "прерван") {
			t.Fatalf("прерванное обновление: %+v", got)
		}
		if n := len(fake.updateRequests()); n != 1 {
			t.Fatalf("прерванное обновление не должно повторяться сразу: запросов %d", n)
		}

		// Перезапуск со старой версией при сохранённой фазе restarting — ошибка.
		s.pollMu.Lock()
		s.setClientUpdateLocked(got, updateStateUpdating, "2.1.0", protocol.UpdatePhaseRestarting, "", int64(len(content)), int64(len(content)))
		s.handleHelloUpdateLocked(got, "2.0.1", "2.0.1")
		s.pollMu.Unlock()
		got, _ = s.store.GetClient(c.ID)
		if got.UpdateState != updateStateError || !strings.Contains(got.UpdateError, "версия не изменилась") {
			t.Fatalf("перезапуск со старой версией: %+v", got)
		}

		// Перезапуск с новой версией сбрасывает состояние обновления.
		s.pollMu.Lock()
		s.setClientUpdateLocked(got, updateStateUpdating, "2.1.0", protocol.UpdatePhaseRestarting, "", int64(len(content)), int64(len(content)))
		s.handleHelloUpdateLocked(got, "2.0.1", "2.1.0")
		s.pollMu.Unlock()
		got, _ = s.store.GetClient(c.ID)
		if got.UpdateState != "" || got.UpdatePhase != "" || got.UpdateError != "" ||
			got.UpdateProgress != 0 || got.UpdateTotal != 0 || got.UpdateAt != 0 || got.UpdateVersion != "" {
			t.Fatalf("состояние не сброшено после успешного обновления: %+v", got)
		}
	})

	t.Run("актуальная версия не обновляется", func(t *testing.T) {
		s := newUpdateTestServer(t, clientsDir, 0)
		c := createUpdateTestClient(t, s, "windows", "386", "2.1.0")
		fake := &fakeProtocolAgent{}
		ac, cleanup := newFakeAgentConn(t, s, c.ID, fake.handle)
		defer cleanup()
		s.processStatus(ac, &protocol.StatusResult{Now: nowMs()})
		if n := len(fake.updateRequests()); n != 0 {
			t.Fatalf("актуальному клиенту отправлена команда обновления (%d)", n)
		}
		got, _ := s.store.GetClient(c.ID)
		if got.UpdateState != "" {
			t.Fatalf("состояние обновления у актуального клиента: %+v", got)
		}
	})
}
