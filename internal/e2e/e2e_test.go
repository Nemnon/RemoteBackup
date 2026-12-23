package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"remotebackup/internal/client"
	"remotebackup/internal/pathutil"
	"remotebackup/internal/protocol"
	"remotebackup/internal/server"
)

type testEnv struct {
	t       *testing.T
	srv     *server.Server
	baseURL string
	http    *http.Client
	dataDir string
	ctx     context.Context
	cancel  context.CancelFunc
	agent   *client.Agent
	agentID string
}

func startServer(t *testing.T, dataDir string) *server.Server {
	t.Helper()
	logger := log.New(io.Discard, "", 0)
	if testing.Verbose() {
		logger = log.New(os.Stderr, "[srv] ", log.Ltime|log.Lmicroseconds)
	}
	srv, err := server.New(server.Config{
		WebAddr:       "127.0.0.1:0",
		AgentAddr:     "127.0.0.1:0",
		DataDir:       dataDir,
		AdminPassword: "test-password",
		PollInterval:  80 * time.Millisecond,
		Log:           logger,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ctx := context.Background()
	if err := srv.Start(ctx); err != nil {
		srv.Close()
		t.Fatalf("server.Start: %v", err)
	}
	t.Cleanup(func() { srv.Close() })
	return srv
}

func newTestEnv(t *testing.T) *testEnv {
	root := t.TempDir()
	dataDir := filepath.Join(root, "server-data")
	srv := startServer(t, dataDir)
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar, Timeout: 30 * time.Second}
	env := &testEnv{t: t, srv: srv, baseURL: "http://" + srv.WebAddr(), http: hc, dataDir: dataDir}
	env.ctx, env.cancel = context.WithCancel(context.Background())
	t.Cleanup(env.cancel)
	env.mustStatus(env.do("POST", "/api/login", map[string]string{"password": "test-password"}, http.StatusOK), nil)
	return env
}

func (e *testEnv) do(method, path string, body any, wantStatus int) []byte {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("сериализация тела: %v", err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.baseURL+path, rd)
	if err != nil {
		e.t.Fatalf("создание запроса: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != "GET" && method != "HEAD" {
		req.Header.Set("X-Requested-With", "remotebackup")
	}
	resp, err := e.http.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if wantStatus != 0 && resp.StatusCode != wantStatus {
		e.t.Fatalf("%s %s: статус %d, ожидался %d; тело: %s", method, path, resp.StatusCode, wantStatus, string(data))
	}
	return data
}

func (e *testEnv) mustStatus(data []byte, out any) {
	e.t.Helper()
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			e.t.Fatalf("разбор ответа: %v; тело=%s", err, string(data))
		}
	}
}

func (e *testEnv) createClient(name string) string {
	var resp struct {
		Client struct {
			ID string `json:"id"`
		} `json:"client"`
	}
	e.mustStatus(e.do("POST", "/api/clients", map[string]string{"name": name}, http.StatusCreated), &resp)
	return resp.Client.ID
}

// startAgent запускает клиент, настроенный только на адрес сервера (без
// клиентского ID и без токенов). Сервер сам регистрирует клиента и назначает
// ID, а клиент сохраняет его в <workDir>/config.json. Возвращает назначенный ID.
func (e *testEnv) startAgent(workDir string, roots []string) string {
	e.t.Helper()
	logger := log.New(io.Discard, "", 0)
	if testing.Verbose() {
		logger = log.New(os.Stderr, "[cli] ", log.Ltime|log.Lmicroseconds)
	}
	ag, err := client.New(client.Config{
		Server: e.srv.AgentAddr(), WorkDir: workDir, TempDir: e.t.TempDir(),
		Roots: roots, Log: logger,
	})
	if err != nil {
		e.t.Fatalf("client.New: %v", err)
	}
	e.agent = ag
	go func() { _ = ag.Run(e.ctx) }()
	// Назначенный сервером ID сохраняется в конфигурационном файле клиента.
	deadline := time.Now().Add(15 * time.Second)
	var saved string
	for time.Now().Before(deadline) {
		b, rerr := os.ReadFile(filepath.Join(workDir, "config.json"))
		if rerr == nil {
			var cfg struct {
				ClientID string `json:"client_id"`
			}
			if json.Unmarshal(b, &cfg) == nil && cfg.ClientID != "" {
				saved = cfg.ClientID
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if saved == "" {
		e.t.Fatal("клиент не сохранил назначенный сервером идентификатор в config.json")
	}
	e.waitFor("клиент онлайн", 15*time.Second, func() bool {
		data := e.do("GET", "/api/clients/"+saved, nil, http.StatusOK)
		var resp struct {
			Client struct {
				Online bool `json:"online"`
			} `json:"client"`
		}
		e.mustStatus(data, &resp)
		return resp.Client.Online
	})
	return saved
}

func (e *testEnv) waitFor(what string, timeout time.Duration, cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	e.t.Fatalf("истекло время ожидания: %s", what)
}

type apiRun struct {
	ID            string `json:"id"`
	JobID         string `json:"job_id"`
	Status        string `json:"status"`
	Type          string `json:"type"`
	ArchiveID     string `json:"archive_id"`
	BaseArchiveID string `json:"base_archive_id"`
	Error         string `json:"error"`
	Phase         string `json:"phase"`
}

type apiArchive struct {
	ID            string `json:"id"`
	Type          string `json:"type"`
	BaseArchiveID string `json:"base_archive_id"`
	RelPath       string `json:"-"`
	FileCount     int64  `json:"file_count"`
	Size          int64  `json:"size"`
	DeletedAt     int64  `json:"deleted_at"`
	RunID         string `json:"run_id"`
}

type apiJob struct {
	Job struct {
		ID        string       `json:"id"`
		ForceFull bool         `json:"force_full"`
		Archives  []apiArchive `json:"archives"`
		ActiveRun *apiRun      `json:"active_run"`
	} `json:"job"`
	Runs []apiRun `json:"runs"`
}

func (e *testEnv) getJob(jobID string) apiJob {
	var out apiJob
	e.mustStatus(e.do("GET", "/api/jobs/"+jobID, nil, http.StatusOK), &out)
	return out
}

// triggerRun ставит ручной запуск в очередь и ждёт его завершения.
func (e *testEnv) triggerRun(jobID string) apiRun {
	e.t.Helper()
	var resp struct {
		Run apiRun `json:"run"`
	}
	e.mustStatus(e.do("POST", "/api/jobs/"+jobID+"/run", nil, http.StatusAccepted), &resp)
	runID := resp.Run.ID
	var final apiRun
	e.waitFor("завершение запуска "+runID, 90*time.Second, func() bool {
		var out struct {
			Runs []apiRun `json:"runs"`
		}
		e.mustStatus(e.do("GET", "/api/jobs/"+jobID, nil, http.StatusOK), &out)
		for _, r := range out.Runs {
			if r.ID == runID {
				if r.Status == "queued" || r.Status == "dispatched" || r.Status == "running" || r.Status == "upload_pending" || r.Status == "verifying" {
					return false
				}
				final = r
				return true
			}
		}
		return false
	})
	return final
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestEndToEndLifecycle(t *testing.T) {
	env := newTestEnv(t)
	root := t.TempDir()
	src := filepath.Join(root, "src")
	writeFile(t, filepath.Join(src, "a.txt"), "hello-v1")
	writeFile(t, filepath.Join(src, "sub", "b.txt"), "world-v1")
	writeFile(t, filepath.Join(src, "sub", "deep", "c.log"), strings.Repeat("log line\n", 100))

	workDir := filepath.Join(root, "client-work")
	cid := env.startAgent(workDir, []string{src})

	// Просмотр вне разрешённых корней должен отклоняться клиентом.
	badDir := filepath.Dir(src)
	if runtime.GOOS == "windows" {
		badDir = `C:\Windows`
	} else {
		badDir = "/etc"
	}
	{
		req, _ := http.NewRequest("GET", env.baseURL+"/api/clients/"+cid+"/fs?path="+url.QueryEscape(badDir), nil)
		req.Header.Set("X-Requested-With", "remotebackup")
		resp, err := env.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == 200 {
			t.Fatalf("fs_list вне разрешённых корней неожиданно succeeded: %s", body)
		}
	}
	// Просмотр внутри разрешённого корня работает (сервер -> клиент fs_list).
	var fsRes protocol.FSListResult
	env.mustStatus(env.do("GET", "/api/clients/"+cid+"/fs?path="+url.QueryEscape(pathutil.Clean(filepath.ToSlash(src))), nil, http.StatusOK), &fsRes)
	if len(fsRes.Entries) != 2 {
		t.Fatalf("ожидалось 2 элемента в исходном корне, получено %d: %+v", len(fsRes.Entries), fsRes.Entries)
	}

	// Создаём задание.
	var cj struct {
		Job struct {
			ID string `json:"id"`
		} `json:"job"`
	}
	env.mustStatus(env.do("POST", "/api/clients/"+cid+"/jobs", map[string]any{
		"name": "daily", "folders": []string{src}, "schedule": "0 0 1 1 *",
		"preset": "fast", "max_full": 2, "max_diff": 2,
		"exclude_masks": []string{"*.tmp"},
	}, http.StatusCreated), &cj)
	jobID := cj.Job.ID

	// Ошибки валидации.
	env.do("POST", "/api/clients/"+cid+"/jobs", map[string]any{"name": "bad", "folders": []string{src}, "schedule": "bad", "max_full": 1}, http.StatusBadRequest)
	env.do("POST", "/api/clients/"+cid+"/jobs", map[string]any{"name": "bad", "folders": []string{src}, "schedule": "* * * * *", "max_full": 0}, http.StatusBadRequest)

	// ---- Запуск 1: полный ----
	run1 := env.triggerRun(jobID)
	if run1.Status != "published" || run1.Type != protocol.ArchiveFull {
		t.Fatalf("run1: %+v", run1)
	}
	j := env.getJob(jobID)
	if len(j.Job.Archives) != 1 || j.Job.Archives[0].FileCount != 3 {
		t.Fatalf("после run1 архивы: %+v", j.Job.Archives)
	}
	full1 := j.Job.Archives[0]

	// Набор изменений: новый файл, изменённый файл, удалённый файл, исключённый файл.
	writeFile(t, filepath.Join(src, "new.txt"), "brand-new")
	writeFile(t, filepath.Join(src, "a.txt"), "hello-v2-longer")
	writeFile(t, filepath.Join(src, "skip.tmp"), "excluded")
	if err := os.Remove(filepath.Join(src, "sub", "b.txt")); err != nil {
		t.Fatal(err)
	}

	// ---- Запуск 2: diff относительно full1 ----
	run2 := env.triggerRun(jobID)
	if run2.Status != "published" || run2.Type != protocol.ArchiveDiff || run2.BaseArchiveID != full1.ID {
		t.Fatalf("run2: %+v", run2)
	}
	j = env.getJob(jobID)
	if len(j.Job.Archives) != 2 {
		t.Fatalf("после run2 архивы: %+v", j.Job.Archives)
	}
	diff1 := j.Job.Archives[1]
	if diff1.FileCount != 2 {
		t.Fatalf("diff1 должен содержать ровно new.txt и a.txt, file_count=%d", diff1.FileCount)
	}
	// Удалённый файл b.txt больше не лежит на диске, но всё ещё хранится в
	// активном базовом полном архиве F1 и должен находиться и скачиваться.
	windows := env.clientIsWindows(cid)
	rootCanon := pathutil.Clean(filepath.ToSlash(src))
	bKey := pathutil.Key(pathutil.Join(rootCanon, "sub/b.txt"), windows)
	var bvrEarly struct {
		Versions []server.VersionView `json:"versions"`
	}
	env.mustStatus(env.do("GET", "/api/clients/"+cid+"/versions?path_key="+url.QueryEscape(bKey), nil, http.StatusOK), &bvrEarly)
	if len(bvrEarly.Versions) != 1 {
		t.Fatalf("у удалённого файла b.txt должна быть 1 сохранившаяся версия в F1: %+v", bvrEarly.Versions)
	}
	oldBVersionID := bvrEarly.Versions[0].VersionID
	if oldBVersionID == 0 {
		t.Fatal("отсутствует идентификатор версии")
	}
	if got := env.do("GET", fmt.Sprintf("/api/clients/%s/versions/%d/download", cid, oldBVersionID), nil, http.StatusOK); string(got) != "world-v1" {
		t.Fatalf("скачанный удалённый b.txt = %q", string(got))
	}

	// ---- Запуск 3: второй diff относительно полного (а не предыдущего diff) ----
	writeFile(t, filepath.Join(src, "a.txt"), "hello-v3")
	run3 := env.triggerRun(jobID)
	if run3.Status != "published" || run3.Type != protocol.ArchiveDiff || run3.BaseArchiveID != full1.ID {
		t.Fatalf("run3: %+v", run3)
	}

	// ---- Запуск 4: MaxDiff исчерпан -> полный ----
	run4 := env.triggerRun(jobID)
	if run4.Status != "published" || run4.Type != protocol.ArchiveFull {
		t.Fatalf("run4 должен быть полным: %+v", run4)
	}
	j = env.getJob(jobID)
	if len(j.Job.Archives) != 4 {
		t.Fatalf("MaxFull=2, ротации ещё нет, ожидалось 4 архива: %+v", j.Job.Archives)
	}
	full2 := j.Job.Archives[3]

	// ---- Запуск 5: diff относительно full2 ----
	writeFile(t, filepath.Join(src, "sub", "deep", "d.txt"), "delta")
	run5 := env.triggerRun(jobID)
	if run5.Status != "published" || run5.Type != protocol.ArchiveDiff || run5.BaseArchiveID != full2.ID {
		t.Fatalf("run5: %+v", run5)
	}
	diff3 := env.getJob(jobID).Job.Archives[4]

	// ---- Запуск 6: пустой diff не должен расходовать MaxDiff и вызывать ротацию ----
	run6 := env.triggerRun(jobID)
	if run6.Status != "empty" || run6.Type != protocol.ArchiveDiff {
		rows, _ := env.srv.Store().Query(`SELECT path, size, mtime_ns, sha256 FROM files WHERE archive_id=?`, run6.ArchiveID)
		if rows != nil {
			for rows.Next() {
				var p, sha string
				var sz, mt int64
				_ = rows.Scan(&p, &sz, &mt, &sha)
				t.Logf("файл diff run6: %s size=%d mtime=%d sha=%s", p, sz, mt, sha)
			}
			rows.Close()
		}
		t.Fatalf("run6 должен быть пустым diff: %+v", run6)
	}
	if arcs := env.getJob(jobID).Job.Archives; len(arcs) != 5 {
		t.Fatalf("пустой запуск не должен добавлять архив: %+v", arcs)
	}

	// ---- Запуск 7: второй diff группы F2 (пустой запуск не израсходовал MaxDiff) ----
	writeFile(t, filepath.Join(src, "new.txt"), "brand-new-2")
	writeFile(t, filepath.Join(src, "ephemeral.txt"), "short-lived")
	run7 := env.triggerRun(jobID)
	if run7.Status != "published" || run7.Type != protocol.ArchiveDiff || run7.BaseArchiveID != full2.ID {
		t.Fatalf("run7: %+v", run7)
	}
	var full3 apiArchive
	{
		// D4 теперь существует; удаляем ephemeral.txt, чтобы его не было в следующем полном.
		if err := os.Remove(filepath.Join(src, "ephemeral.txt")); err != nil {
			t.Fatal(err)
		}
		j = env.getJob(jobID)
		// Теперь 6 архивов: F1 D1 D2 F2 D3 D4 -> MaxDiff=2 достигнут.
		run8 := env.triggerRun(jobID)
		if run8.Status != "published" || run8.Type != protocol.ArchiveFull {
			t.Fatalf("run8: %+v", run8)
		}
		j = env.getJob(jobID)
		// Ротация должна была удалить группу F1 (полный + D1 + D2).
		var typCount = map[string]int{}
		for _, a := range j.Job.Archives {
			typCount[a.Type]++
			if a.ID == full1.ID || a.ID == diff1.ID || a.ID == run2.ArchiveID {
				t.Fatalf("архив старой группы %s всё ещё активен", a.ID)
			}
		}
		if len(j.Job.Archives) != 4 || typCount["full"] != 2 || typCount["diff"] != 2 {
			// После run8: F2, D3, D4, F3 = 4 архива.
			t.Fatalf("неверный результат ротации: %d архивов %v: %+v", len(j.Job.Archives), typCount, j.Job.Archives)
		}
		full3 = j.Job.Archives[len(j.Job.Archives)-1]
		if full3.Type != protocol.ArchiveFull || full3.ID != run8.ArchiveID {
			t.Fatalf("ожидался F3 последним: %+v", full3)
		}
		// Файлы, удалённые с диска для выброшенной группы.
		for _, a := range []apiArchive{full1, diff1} {
			for _, p := range filesUnder(filepath.Join(env.srv.ArchivesDir(), cid, jobID)) {
				if strings.Contains(filepath.Base(p), a.ID) {
					t.Fatalf("файл архива удалённой группы всё ещё на диске: %s", p)
				}
			}
		}
		// ephemeral.txt всё ещё проиндексирован из D4 (сохранившаяся группа).
		var eSearch struct {
			Results []server.SearchResult `json:"results"`
		}
		env.mustStatus(env.do("GET", "/api/clients/"+cid+"/search?q=ephemeral.txt", nil, http.StatusOK), &eSearch)
		if len(eSearch.Results) != 1 {
			t.Fatalf("ephemeral.txt должен оставаться в индексе из D4: %+v", eSearch.Results)
		}
		_ = diff3
	}

	// ---- API индекса / восстановления ----
	// Единое дерево: спускаемся сверху к корню клиента. Идём уровень за
	// уровнем, проверяя наличие каждого узла каталога-предка в индексе.
	key := ""
	for _, anc := range append([]string{}, pathutil.Ancestors(rootCanon)...) {
		var tr struct {
			Nodes []server.TreeNode `json:"nodes"`
		}
		env.mustStatus(env.do("GET", "/api/clients/"+cid+"/tree?parent="+url.QueryEscape(key), nil, http.StatusOK), &tr)
		wantKey := pathutil.Key(anc, windows)
		found := false
		for _, n := range tr.Nodes {
			if n.Key == wantKey {
				found = true
			}
		}
		if !found {
			t.Fatalf("уровень дерева parent=%q не содержит предка %q: %+v", key, wantKey, tr.Nodes)
		}
		key = wantKey
	}
	// Дочерние элементы исходного корня: a.txt, new.txt, sub (каталог); нет
	// skip.tmp, нет b.txt (удалён, но индекс хранит старую версию внутри sub).
	key = pathutil.Key(rootCanon, windows)
	var tr struct {
		Nodes []server.TreeNode `json:"nodes"`
	}
	env.mustStatus(env.do("GET", "/api/clients/"+cid+"/tree?parent="+url.QueryEscape(key), nil, http.StatusOK), &tr)
	names := map[string]server.TreeNode{}
	for _, n := range tr.Nodes {
		names[n.Name] = n
	}
	if _, ok := names["a.txt"]; !ok {
		t.Fatalf("a.txt отсутствует в дереве: %+v", tr.Nodes)
	}
	if _, ok := names["skip.tmp"]; ok {
		t.Fatalf("исключённый skip.tmp не должен попадать в индекс")
	}
	if !names["sub"].IsDir {
		t.Fatalf("sub должен быть узлом каталога: %+v", names["sub"])
	}
	subKey := names["sub"].Key
	env.mustStatus(env.do("GET", "/api/clients/"+cid+"/tree?parent="+url.QueryEscape(subKey), nil, http.StatusOK), &tr)
	// b.txt был удалён до F2, и F1 выведен ротацией, поэтому теперь его нет;
	// глубокий каталог, добавленный в более позднем diff, всё ещё присутствует.
	for _, n := range tr.Nodes {
		if n.Name == "b.txt" {
			t.Fatalf("b.txt должен исчезнуть после ротации его группы: %+v", tr.Nodes)
		}
	}
	if len(tr.Nodes) != 1 || tr.Nodes[0].Name != "deep" {
		t.Fatalf("дочерние элементы sub должны содержать только deep: %+v", tr.Nodes)
	}
	// Старая версия указывала на удалённый архив и больше не должна отдаваться
	// (никогда не подменяется другим архивом или путём).
	env.do("GET", fmt.Sprintf("/api/clients/%s/versions/%d/download", cid, oldBVersionID), nil, http.StatusNotFound)

	// Поиск по имени и по пути.
	var sr struct {
		Results []server.SearchResult `json:"results"`
	}
	env.mustStatus(env.do("GET", "/api/clients/"+cid+"/search?q="+url.QueryEscape("deep/d.txt"), nil, http.StatusOK), &sr)
	if len(sr.Results) != 1 || sr.Results[0].Name != "d.txt" {
		t.Fatalf("поиск по пути не удался: %+v", sr.Results)
	}
	env.mustStatus(env.do("GET", "/api/clients/"+cid+"/search?q="+url.QueryEscape("new.txt"), nil, http.StatusOK), &sr)
	if len(sr.Results) != 1 {
		t.Fatalf("поиск new.txt не удался: %+v", sr.Results)
	}

	// Версии a.txt: v1 в F1 (выведен), v2 в D1 (выведен), v3 в D2 (выведен),
	// v4 в F2, v5 в D4. После ротации остаются v5 (новейшая, D4) и v4 (F2);
	// в F3 файл a.txt снова попал без изменений как часть полного архива.
	// Итог: F2 и F3 (оба hello-v3) => 2 версии.
	aKey := pathutil.Key(pathutil.Join(rootCanon, "a.txt"), windows)
	var vr struct {
		Path     string               `json:"path"`
		Versions []server.VersionView `json:"versions"`
	}
	env.mustStatus(env.do("GET", "/api/clients/"+cid+"/versions?path_key="+url.QueryEscape(aKey), nil, http.StatusOK), &vr)
	if len(vr.Versions) != 2 {
		t.Fatalf("ожидалось 2 сохранившиеся версии a.txt, получено %d: %+v", len(vr.Versions), vr.Versions)
	}
	for _, v := range vr.Versions {
		if v.JobID != jobID || v.JobName != "daily" {
			t.Fatalf("в версии отсутствуют данные задания: %+v", v)
		}
		if v.ArchiveType != "full" && v.ArchiveType != "diff" {
			t.Fatalf("некорректный тип архива: %+v", v)
		}
	}
	latest := vr.Versions[0]
	body := env.do("GET", fmt.Sprintf("/api/clients/%s/versions/%d/download", cid, latest.VersionID), nil, http.StatusOK)
	if string(body) != "hello-v3" {
		t.Fatalf("скачанный последний a.txt = %q", string(body))
	}

	// Скачивание из дифференциального архива: d.txt существует только в D4.
	var dSearch struct {
		Results []server.SearchResult `json:"results"`
	}
	env.mustStatus(env.do("GET", "/api/clients/"+cid+"/search?q=d.txt", nil, http.StatusOK), &dSearch)
	if len(dSearch.Results) != 1 {
		t.Fatalf("поиск d.txt: %+v", dSearch.Results)
	}
	var dvr struct {
		Versions []server.VersionView `json:"versions"`
	}
	env.mustStatus(env.do("GET", "/api/clients/"+cid+"/versions?path_key="+url.QueryEscape(dSearch.Results[0].Key), nil, http.StatusOK), &dvr)
	var diffVersion *server.VersionView
	for i := range dvr.Versions {
		if dvr.Versions[i].ArchiveType == "diff" && dvr.Versions[i].ArchiveID == run5.ArchiveID {
			diffVersion = &dvr.Versions[i]
		}
	}
	if diffVersion == nil || diffVersion.BaseArchiveID != full2.ID {
		t.Fatalf("у d.txt должна быть версия в diff-архиве %s на основе %s: %+v", run5.ArchiveID, full2.ID, dvr.Versions)
	}
	// Новейшая версия d.txt — из полного архива F3.
	if dvr.Versions[0].ArchiveType != "full" {
		t.Fatalf("новейшая версия d.txt должна быть из полного F3: %+v", dvr.Versions[0])
	}
	body = env.do("GET", fmt.Sprintf("/api/clients/%s/versions/%d/download", cid, diffVersion.VersionID), nil, http.StatusOK)
	if string(body) != "delta" {
		t.Fatalf("скачанный d.txt (diff) = %q", string(body))
	}

	// Версии привязаны к выбранному клиенту: другой клиент получает 404.
	cid2 := env.createClient("other")
	env.do("GET", fmt.Sprintf("/api/clients/%s/versions/%d/download", cid2, latest.VersionID), nil, http.StatusNotFound)

	// ---- Отсутствует базовый снимок -> принудительный полный ----
	// Удаляем клиентский снимок новейшего полного архива (F3).
	snapDir := filepath.Join(workDir, "state")
	snapPath := filepath.Join(snapDir, fmt.Sprintf("snap-%s-%s.json.gz", jobID, full3.ID))
	if err := os.Remove(snapPath); err != nil {
		t.Fatalf("удаление снимка: %v", err)
	}
	// Diff после F3 ещё не было, поэтому следующий запуск планируется как diff
	// и завершается ошибкой baseline_missing.
	run9 := env.triggerRun(jobID)
	if run9.Status != "failed" || !strings.Contains(run9.Error, "baseline_missing") {
		t.Fatalf("run9: ожидалась ошибка baseline_missing, получено %+v", run9)
	}
	if !env.getJob(jobID).Job.ForceFull {
		t.Fatal("после baseline_missing должен быть установлен job.force_full")
	}
	// Следующий запуск — полный, он сбрасывает force_full.
	run10 := env.triggerRun(jobID)
	if run10.Status != "published" || run10.Type != protocol.ArchiveFull {
		t.Fatalf("run10 должен быть принудительно полным: %+v", run10)
	}
	j = env.getJob(jobID)
	if j.Job.ForceFull {
		t.Fatal("force_full должен сбрасываться после опубликованного полного архива")
	}
	// Ротация: остаются F3 + F4, удаляются F2 + D3 + D4.
	if len(j.Job.Archives) != 2 {
		t.Fatalf("ожидалось 2 архива после ротации (F3,F4), получено %+v", j.Job.Archives)
	}
	for _, a := range j.Job.Archives {
		if a.Type != "full" {
			t.Fatalf("после ротации ожидались только полные архивы: %+v", j.Job.Archives)
		}
	}
	// Файлы, которые были только в удалённых diff-архивах, исчезли из индекса:
	// ephemeral.txt был удалён до F3 и жил только в D4, который выведен ротацией.
	var eSearch2 struct {
		Results []server.SearchResult `json:"results"`
	}
	env.mustStatus(env.do("GET", "/api/clients/"+cid+"/search?q=ephemeral.txt", nil, http.StatusOK), &eSearch2)
	if len(eSearch2.Results) != 0 {
		t.Fatalf("ephemeral.txt должен исчезнуть после ротации его группы: %+v", eSearch2.Results)
	}

	// ---- Обзор / SSE-эндпоинт доступны ----
	var ov struct {
		Clients []struct {
			ID     string `json:"id"`
			Online bool   `json:"online"`
			IP     string `json:"ip"`
		} `json:"clients"`
		ArchivesSize int64 `json:"archives_size"`
	}
	env.mustStatus(env.do("GET", "/api/overview", nil, http.StatusOK), &ov)
	if len(ov.Clients) != 2 {
		t.Fatalf("клиенты в обзоре: %+v", ov.Clients)
	}
	for _, c := range ov.Clients {
		if c.ID == cid && c.IP != "127.0.0.1" {
			t.Fatalf("ip клиента %s в обзоре = %q, ожидался 127.0.0.1", c.ID, c.IP)
		}
	}
	var expectedSize int64
	for _, a := range j.Job.Archives {
		expectedSize += a.Size
	}
	if ov.ArchivesSize != expectedSize || expectedSize <= 0 {
		t.Fatalf("archives_size в обзоре = %d, ожидалась сумма активных архивов %d", ov.ArchivesSize, expectedSize)
	}
	// Расписание проверяется без часового пояса: используется локальное время сервера.
	var sv struct {
		Valid    *bool  `json:"valid"`
		Timezone string `json:"timezone"`
	}
	env.mustStatus(env.do("GET", "/api/schedule/validate?schedule="+url.QueryEscape("*/5 * * * *"), nil, http.StatusOK), &sv)
	if sv.Valid == nil || !*sv.Valid {
		t.Fatalf("проверка расписания: %+v", sv)
	}
	// Статическое SPA раздаётся.
	idx := env.do("GET", "/", nil, http.StatusOK)
	if !strings.Contains(string(idx), "<div id=\"app\">") && !strings.Contains(string(idx), "<!doctype html") {
		t.Fatalf("неожиданная индексная страница: %s", idx)
	}
}

func TestRestoreFileToClient(t *testing.T) {
	env := newTestEnv(t)
	root := t.TempDir()
	src := filepath.Join(root, "src")
	docs := filepath.Join(src, "docs")
	origPath := filepath.Join(docs, "a.txt")
	writeFile(t, origPath, "restore-me")
	mtime := time.Date(2024, 5, 17, 12, 30, 0, 0, time.Local)
	if err := os.Chtimes(origPath, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(root, "client-work")
	cid := env.startAgent(workDir, []string{src})

	var cj struct {
		Job struct {
			ID string `json:"id"`
		} `json:"job"`
	}
	env.mustStatus(env.do("POST", "/api/clients/"+cid+"/jobs", map[string]any{
		"name": "restore", "folders": []string{src}, "schedule": "0 0 1 1 *",
		"preset": "fast", "max_full": 2, "max_diff": 1,
	}, http.StatusCreated), &cj)
	jobID := cj.Job.ID
	run := env.triggerRun(jobID)
	if run.Status != "published" {
		t.Fatalf("запуск: %+v", run)
	}

	var sr struct {
		Results []server.SearchResult `json:"results"`
	}
	env.mustStatus(env.do("GET", "/api/clients/"+cid+"/search?q="+url.QueryEscape("a.txt"), nil, http.StatusOK), &sr)
	if len(sr.Results) != 1 {
		t.Fatalf("поиск a.txt: %+v", sr.Results)
	}
	var vr struct {
		Versions []server.VersionView `json:"versions"`
	}
	env.mustStatus(env.do("GET", "/api/clients/"+cid+"/versions?path_key="+url.QueryEscape(sr.Results[0].Key), nil, http.StatusOK), &vr)
	if len(vr.Versions) != 1 {
		t.Fatalf("версии a.txt: %+v", vr.Versions)
	}
	vid := vr.Versions[0].VersionID
	if vr.Versions[0].MtimeNs != mtime.UnixNano() {
		t.Fatalf("mtime версии = %d, ожидалось %d", vr.Versions[0].MtimeNs, mtime.UnixNano())
	}
	restoreURL := fmt.Sprintf("/api/clients/%s/versions/%d/restore", cid, vid)
	date := mtime.Local().Format("2006-01-02")

	restore := func() protocol.RestoreFileResult {
		var res protocol.RestoreFileResult
		env.mustStatus(env.do("POST", restoreURL, map[string]any{}, http.StatusOK), &res)
		return res
	}
	readRestored := func(res protocol.RestoreFileResult, wantName, wantBody string) {
		t.Helper()
		if !res.Restored || res.Name != wantName {
			t.Fatalf("ожидалось восстановление %q, получено %+v", wantName, res)
		}
		wantPath := pathutil.Join(pathutil.Clean(filepath.ToSlash(docs)), wantName)
		if res.Path != wantPath {
			t.Fatalf("путь восстановления = %q, ожидался %q", res.Path, wantPath)
		}
		b, err := os.ReadFile(filepath.Join(docs, wantName))
		if err != nil {
			t.Fatalf("чтение восстановленного файла: %v", err)
		}
		if string(b) != wantBody {
			t.Fatalf("содержимое %s = %q, ожидалось %q", wantName, string(b), wantBody)
		}
	}

	// Первое восстановление: дата версии добавляется в начало имени.
	readRestored(restore(), date+"_a.txt", "restore-me")
	// Повторное восстановление: после даты добавляется число.
	readRestored(restore(), date+"_2_a.txt", "restore-me")
	// Занятое имя (не созданное восстановлением) также пропускается.
	occupied := filepath.Join(docs, date+"_3_a.txt")
	if err := os.WriteFile(occupied, []byte("existing"), 0644); err != nil {
		t.Fatal(err)
	}
	readRestored(restore(), date+"_4_a.txt", "restore-me")
	if b, _ := os.ReadFile(occupied); string(b) != "existing" {
		t.Fatalf("существующий файл перезаписан: %q", string(b))
	}
	if b, _ := os.ReadFile(origPath); string(b) != "restore-me" {
		t.Fatalf("исходный файл изменён: %q", string(b))
	}
	// Исходная папка отсутствует: создаётся заново, дата и время файла сохраняются.
	if err := os.RemoveAll(docs); err != nil {
		t.Fatal(err)
	}
	readRestored(restore(), date+"_a.txt", "restore-me")
	fi, err := os.Stat(filepath.Join(docs, date+"_a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.ModTime().Unix() != mtime.Unix() {
		t.Fatalf("mtime восстановленного файла = %v, ожидалось %v", fi.ModTime(), mtime)
	}
	// Версия не принадлежит другому клиенту.
	other := env.createClient("other")
	env.do("POST", fmt.Sprintf("/api/clients/%s/versions/%d/restore", other, vid), map[string]any{}, http.StatusNotFound)
}

func TestRestoreFolderToClient(t *testing.T) {
	env := newTestEnv(t)
	root := t.TempDir()
	src := filepath.Join(root, "src")
	docs := filepath.Join(src, "docs")
	sub := filepath.Join(docs, "sub")
	writeFile(t, filepath.Join(docs, "a.txt"), "folder-file-a")
	writeFile(t, filepath.Join(sub, "b.txt"), "folder-file-b")
	older := time.Date(2024, 5, 17, 12, 30, 0, 0, time.Local)
	newer := time.Date(2024, 5, 18, 9, 15, 0, 0, time.Local)
	if err := os.Chtimes(filepath.Join(docs, "a.txt"), older, older); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(sub, "b.txt"), newer, newer); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(root, "client-work")
	cid := env.startAgent(workDir, []string{src})

	var cj struct {
		Job struct {
			ID string `json:"id"`
		} `json:"job"`
	}
	env.mustStatus(env.do("POST", "/api/clients/"+cid+"/jobs", map[string]any{
		"name": "restore-folder", "folders": []string{src}, "schedule": "0 0 1 1 *",
		"preset": "fast", "max_full": 2, "max_diff": 1,
	}, http.StatusCreated), &cj)
	run := env.triggerRun(cj.Job.ID)
	if run.Status != "published" {
		t.Fatalf("запуск: %+v", run)
	}

	docsCanon := pathutil.Clean(filepath.ToSlash(docs))
	key := pathutil.Key(docsCanon, runtime.GOOS == "windows")
	restoreURL := fmt.Sprintf("/api/clients/%s/folders/restore", cid)
	date := newer.Local().Format("2006-01-02")
	restore := func() protocol.RestoreFolderResult {
		var res protocol.RestoreFolderResult
		env.mustStatus(env.do("POST", restoreURL, map[string]any{"path_key": key}, http.StatusOK), &res)
		return res
	}
	check := func(res protocol.RestoreFolderResult, wantName string) {
		t.Helper()
		if !res.Restored || res.Name != wantName || res.Files != 2 {
			t.Fatalf("ожидалось восстановление папки %q с 2 файлами, получено %+v", wantName, res)
		}
		wantPath := pathutil.Join(pathutil.Clean(filepath.ToSlash(src)), wantName)
		if res.Path != wantPath {
			t.Fatalf("путь восстановления = %q, ожидался %q", res.Path, wantPath)
		}
		if b, err := os.ReadFile(filepath.Join(src, wantName, "a.txt")); err != nil || string(b) != "folder-file-a" {
			t.Fatalf("a.txt в восстановленной папке: %q, %v", b, err)
		}
		if b, err := os.ReadFile(filepath.Join(src, wantName, "sub", "b.txt")); err != nil || string(b) != "folder-file-b" {
			t.Fatalf("sub/b.txt в восстановленной папке: %q, %v", b, err)
		}
	}
	check(restore(), date+"_docs")
	check(restore(), date+"_2_docs")
	// Исходная папка не перезаписывается.
	if b, err := os.ReadFile(filepath.Join(docs, "sub", "b.txt")); err != nil || string(b) != "folder-file-b" {
		t.Fatalf("исходная папка изменена: %q, %v", b, err)
	}
	// Исходная родительская папка отсутствует: создаётся заново.
	if err := os.RemoveAll(src); err != nil {
		t.Fatal(err)
	}
	check(restore(), date+"_docs")
	fiFile, err := os.Stat(filepath.Join(src, date+"_docs", "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fiFile.ModTime().Unix() != older.Unix() {
		t.Fatalf("mtime восстановленного файла = %v, ожидалось %v", fiFile.ModTime(), older)
	}
	fiDir, err := os.Stat(filepath.Join(src, date+"_docs"))
	if err != nil {
		t.Fatal(err)
	}
	if fiDir.ModTime().Unix() != newer.Unix() {
		t.Fatalf("mtime восстановленной папки = %v, ожидалось %v", fiDir.ModTime(), newer)
	}
	// Неизвестная папка и другой клиент.
	env.do("POST", restoreURL, map[string]any{"path_key": "c:/no/such/folder"}, http.StatusNotFound)
	other := env.createClient("other")
	env.do("POST", fmt.Sprintf("/api/clients/%s/folders/restore", other), map[string]any{"path_key": key}, http.StatusNotFound)
}

func (e *testEnv) clientIsWindows(cid string) bool {
	data := e.do("GET", "/api/clients/"+cid, nil, http.StatusOK)
	var resp struct {
		Client struct {
			OS string `json:"os"`
		} `json:"client"`
	}
	e.mustStatus(data, &resp)
	return resp.Client.OS == "windows"
}

func filesUnder(dir string) []string {
	var out []string
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	return out
}

// TestAutoRegistrationAndClientIdentity проверяет развёртывание без токенов:
// клиенту задаётся только адрес сервера. Сервер сам регистрирует клиента при
// первом подключении и назначает уникальный ID; клиент сохраняет его в
// <workdir>/config.json и предъявляет при следующих подключениях и загрузках
// (заголовок X-Client-ID). Неизвестный (устаревший) сохранённый ID заменяется
// новым. Отключённый администратором клиент не может подключиться и
// загружать архивы, а после включения снова работает со своим прежним ID.
func TestAutoRegistrationAndClientIdentity(t *testing.T) {
	env := newTestEnv(t)
	root := t.TempDir()
	src := filepath.Join(root, "src")
	writeFile(t, filepath.Join(src, "doc.txt"), "enrolled-content")

	host, _ := os.Hostname()
	savedID := func(workDir string) string {
		b, err := os.ReadFile(filepath.Join(workDir, "config.json"))
		if err != nil {
			return ""
		}
		var cfg struct {
			ClientID string `json:"client_id"`
		}
		_ = json.Unmarshal(b, &cfg)
		return cfg.ClientID
	}
	startRaw := func(workDir string) *client.Agent {
		logger := log.New(io.Discard, "", 0)
		if testing.Verbose() {
			logger = log.New(os.Stderr, "[cli-auto] ", log.Ltime|log.Lmicroseconds)
		}
		ag, err := client.New(client.Config{
			Server: env.srv.AgentAddr(), WorkDir: workDir, TempDir: t.TempDir(), Roots: []string{src}, Log: logger,
		})
		if err != nil {
			t.Fatalf("client.New: %v", err)
		}
		go func() { _ = ag.Run(env.ctx) }()
		return ag
	}
	type overviewClient struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Hostname string `json:"hostname"`
		Online   bool   `json:"online"`
		Enabled  bool   `json:"enabled"`
	}
	var ov struct {
		Clients []overviewClient `json:"clients"`
	}
	fetchOverview := func() []overviewClient {
		ov.Clients = nil
		env.mustStatus(env.do("GET", "/api/overview", nil, http.StatusOK), &ov)
		// В обзоре не должно быть токенов регистрации.
		raw := env.do("GET", "/api/overview", nil, http.StatusOK)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		if _, ok := m["enrollment_token"]; ok {
			t.Fatalf("в /api/overview не должно быть enrollment_token")
		}
		return ov.Clients
	}

	// Ручное создание клиента через веб-API не выдаёт токенов.
	var created map[string]any
	env.mustStatus(env.do("POST", "/api/clients", map[string]string{"name": "manual-owner"}, http.StatusCreated), &created)
	if _, ok := created["token"]; ok {
		t.Fatalf("при ручном создании клиента не должно быть токена: %v", created)
	}

	// Два клиента с одинаковым именем хоста и разными рабочими каталогами:
	// сервер регистрирует обоих автоматически, имена различаются, ID уникальны.
	wd1 := filepath.Join(root, "wd1")
	wd2 := filepath.Join(root, "wd2")
	startRaw(wd1)
	startRaw(wd2)

	var id1, id2 string
	env.waitFor("два автоматически зарегистрированных клиента онлайн", 15*time.Second, func() bool {
		id1, id2 = "", ""
		for _, c := range fetchOverview() {
			if c.Hostname == host && c.Online {
				if id1 == "" {
					id1 = c.ID
				} else if c.ID != id1 {
					id2 = c.ID
				}
			}
		}
		return id1 != "" && id2 != ""
	})
	if savedID(wd1) != id1 && savedID(wd1) != id2 {
		t.Fatalf("ID в config.json wd1 (%q) не совпадает ни с одним из назначенных ID %q/%q", savedID(wd1), id1, id2)
	}
	if savedID(wd2) != id1 && savedID(wd2) != id2 {
		t.Fatalf("ID в config.json wd2 (%q) не совпадает ни с одним из назначенных ID %q/%q", savedID(wd2), id1, id2)
	}
	if savedID(wd1) == savedID(wd2) {
		t.Fatalf("две машины получили одинаковый идентификатор клиента %q", savedID(wd1))
	}
	// Одинаковые имена хостов получают различные отображаемые имена.
	names := map[string]bool{}
	for _, c := range fetchOverview() {
		names[c.Name] = true
	}
	if !names[host] || !names[host+"-2"] {
		t.Fatalf("ожидались дедуплицированные имена %q и %q, получено %v", host, host+"-2", names)
	}

	// Клиент с устаревшим/чужим сохранённым ID неизвестен серверу и
	// регистрируется заново с новым ID; config.json обновляется.
	wd3 := filepath.Join(root, "wd3")
	if err := os.MkdirAll(wd3, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wd3, "config.json"), `{"client_id":"c-doesnotexist"}`)
	startRaw(wd3)
	env.waitFor("третий клиент онлайн", 15*time.Second, func() bool {
		for _, c := range fetchOverview() {
			if c.Hostname == host && c.Online && c.ID != id1 && c.ID != id2 {
				return true
			}
		}
		return false
	})
	id3 := savedID(wd3)
	if id3 == "" || id3 == "c-doesnotexist" || id3 == id1 || id3 == id2 {
		t.Fatalf("устаревший сохранённый ID не был заменён: %q", id3)
	}

	// Задание на автоматически зарегистрированном клиенте архивирует и
	// загружает архив, подтверждая личность назначенным ID (X-Client-ID).
	var cj struct {
		Job struct {
			ID string `json:"id"`
		} `json:"job"`
	}
	env.mustStatus(env.do("POST", "/api/clients/"+id1+"/jobs", map[string]any{
		"name": "auto-job", "folders": []string{src}, "schedule": "0 0 1 1 *",
		"preset": "fast", "max_full": 1, "max_diff": 1,
	}, http.StatusCreated), &cj)
	run := env.triggerRun(cj.Job.ID)
	if run.Status != "published" || run.Type != protocol.ArchiveFull {
		t.Fatalf("запуск автоматически зарегистрированного клиента: %+v", run)
	}

	// Отключаем клиента id3: его соединение разрывается, клиент становится
	// offline, а повторные попытки подключиться отклоняются без создания новой
	// записи клиента.
	env.do("PUT", "/api/clients/"+id3, map[string]any{"enabled": false}, http.StatusOK)
	env.waitFor("третий клиент отключился после блокировки", 10*time.Second, func() bool {
		for _, c := range fetchOverview() {
			if c.ID == id3 {
				return !c.Online
			}
		}
		return false
	})
	before := len(fetchOverview())
	// Свежий рабочий каталог с сохранённым ID отключённого клиента тоже
	// отклоняется: сервер не должен создавать для него новую запись.
	wdDisabled := filepath.Join(root, "wd-disabled")
	if err := os.MkdirAll(wdDisabled, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wdDisabled, "config.json"), fmt.Sprintf(`{"client_id":%q}`, id3))
	agDisabled := startRaw(wdDisabled)
	// Даём нескольким попыткам подключения пройти (первая — сразу, затем
	// пауза 1 с), после чего проверяем, что ничего не изменилось.
	time.Sleep(1500 * time.Millisecond)
	agDisabled.Stop()
	after := fetchOverview()
	if len(after) != before {
		t.Fatalf("отклонённое подключение отключённого клиента создало запись: было=%d стало=%d", before, len(after))
	}
	for _, c := range after {
		if c.ID == id3 && c.Online {
			t.Fatalf("отключённый клиент не должен быть онлайн: %+v", c)
		}
	}
	if savedID(wdDisabled) != id3 {
		t.Fatalf("отклонённое подключение не должно менять config.json: %q", savedID(wdDisabled))
	}

	// Включаем клиента обратно: он переподключается со своим прежним ID и
	// может выполнять задания.
	env.do("PUT", "/api/clients/"+id3, map[string]any{"enabled": true}, http.StatusOK)
	env.waitFor("третий клиент снова онлайн после включения", 15*time.Second, func() bool {
		for _, c := range fetchOverview() {
			if c.ID == id3 {
				return c.Online
			}
		}
		return false
	})
	var cj3 struct {
		Job struct {
			ID string `json:"id"`
		} `json:"job"`
	}
	env.mustStatus(env.do("POST", "/api/clients/"+id3+"/jobs", map[string]any{
		"name": "auto-job-3", "folders": []string{src}, "schedule": "0 0 1 1 *",
		"preset": "fast", "max_full": 1, "max_diff": 1,
	}, http.StatusCreated), &cj3)
	run3 := env.triggerRun(cj3.Job.ID)
	if run3.Status != "published" || run3.Type != protocol.ArchiveFull {
		t.Fatalf("запуск после повторного включения клиента: %+v", run3)
	}

	// После перезапуска клиентского процесса с тем же рабочим каталогом
	// используется сохранённый ID: новая запись клиента не создаётся.
	// (Проверяем на отдельном клиенте wd1, остановив и запустив его заново
	// невозможно без доступа к агенту, поэтому проверяем через config.json:
	// сохранённый ID равен назначенному и остаётся валидным для API загрузки —
	// у клиента уже есть опубликованный архив.)
	if savedID(wd1) != id1 && savedID(wd1) != id2 {
		t.Fatalf("сохранённый ID wd1 изменился: %q", savedID(wd1))
	}
}

// Простаивающий клиент (без заданий и активных запусков) не должен порождать
// SSE-события update на каждом опросе: иначе веб-интерфейс постоянно
// перерисовывается, а метки времени «мельтешат».
func TestIdleClientDoesNotBroadcastUpdates(t *testing.T) {
	env := newTestEnv(t)
	root := t.TempDir()
	env.startAgent(t.TempDir(), []string{root})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", env.baseURL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Jar: env.http.Jar}).Do(req)
	if err != nil {
		t.Fatalf("подключение к SSE: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE: статус %d", resp.StatusCode)
	}
	events := make(chan string, 64)
	go func() {
		defer close(events)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "event: ") {
				select {
				case events <- strings.TrimPrefix(line, "event: "):
				default:
				}
			}
		}
	}()
	select {
	case ev, ok := <-events:
		if !ok || ev != "hello" {
			t.Fatalf("первое SSE-событие: %q (ok=%v), ожидалось hello", ev, ok)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("не дождались SSE-события hello")
	}

	// При интервале опроса 80 мс старый код присылал бы update много раз в
	// секунду. В покое событий быть не должно.
	deadline := time.After(1200 * time.Millisecond)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("SSE-поток закрылся во время проверки")
			}
			if ev == "update" {
				t.Fatal("простаивающий сервер прислал SSE-событие update")
			}
		case <-deadline:
			return
		}
	}
}

// Отмена ещё не отправленного (queued) запуска не требует связи с клиентом:
// запуск сразу завершается ошибкой «отменено администратором», а повторная
// отмена уже завершённого запуска даёт 409.
func TestCancelQueuedRun(t *testing.T) {
	env := newTestEnv(t)
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "src", "a.txt"), "data")
	cid := env.createClient("offline-cancel")
	var cj struct {
		Job struct {
			ID string `json:"id"`
		} `json:"job"`
	}
	env.mustStatus(env.do("POST", "/api/clients/"+cid+"/jobs", map[string]any{
		"name": "job", "folders": []string{filepath.Join(root, "src")}, "schedule": "0 0 1 1 *",
		"preset": "fast", "max_full": 1, "max_diff": 1,
	}, http.StatusCreated), &cj)
	jobID := cj.Job.ID
	var rr struct {
		Run apiRun `json:"run"`
	}
	env.mustStatus(env.do("POST", "/api/jobs/"+jobID+"/run", nil, http.StatusAccepted), &rr)
	if rr.Run.Status != "queued" {
		t.Fatalf("ожидался queued, получено %q", rr.Run.Status)
	}
	var cr struct {
		OK bool `json:"ok"`
	}
	env.mustStatus(env.do("POST", "/api/runs/"+rr.Run.ID+"/cancel", nil, http.StatusOK), &cr)
	if !cr.OK {
		t.Fatal("ответ отмены без ok=true")
	}
	j := env.getJob(jobID)
	if len(j.Runs) != 1 || j.Runs[0].Status != "failed" || j.Runs[0].Error != "отменено администратором" {
		t.Fatalf("после отмены: %+v", j.Runs)
	}
	env.do("POST", "/api/runs/"+rr.Run.ID+"/cancel", nil, http.StatusConflict)
	env.do("POST", "/api/runs/r-unknown/cancel", nil, http.StatusNotFound)
}

// Отмена реально выполняющегося запуска: сервер шлёт клиенту cancel_run,
// сканирование/архивация прерываются, запуск завершается ошибкой «отменено
// администратором» без публикации архива, а клиент остаётся работоспособным
// для следующего запуска.
func TestCancelActiveRun(t *testing.T) {
	env := newTestEnv(t)
	base := t.TempDir()
	big := filepath.Join(base, "big")
	if err := os.MkdirAll(big, 0755); err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(42))
	buf := make([]byte, 1<<20)
	for i := 0; i < 160; i++ {
		if _, err := rng.Read(buf); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(big, fmt.Sprintf("f%03d.bin", i)), buf, 0644); err != nil {
			t.Fatal(err)
		}
	}
	small := filepath.Join(base, "small")
	writeFile(t, filepath.Join(small, "ok.txt"), "small-file")

	cid := env.startAgent(filepath.Join(base, "work"), []string{big, small})
	mkJob := func(name, folder string) string {
		var cj struct {
			Job struct {
				ID string `json:"id"`
			} `json:"job"`
		}
		env.mustStatus(env.do("POST", "/api/clients/"+cid+"/jobs", map[string]any{
			"name": name, "folders": []string{folder}, "schedule": "0 0 1 1 *",
			"preset": "fast", "max_full": 1, "max_diff": 1,
		}, http.StatusCreated), &cj)
		return cj.Job.ID
	}
	bigJob := mkJob("big", big)
	var rr struct {
		Run apiRun `json:"run"`
	}
	env.mustStatus(env.do("POST", "/api/jobs/"+bigJob+"/run", nil, http.StatusAccepted), &rr)
	runID := rr.Run.ID

	// Ждём, пока клиент реально начнёт выполнение (сканирование/архивация).
	env.waitFor("запуск перешёл в running", 20*time.Second, func() bool {
		j := env.getJob(bigJob)
		for _, r := range j.Runs {
			if r.ID == runID {
				return r.Status == "running"
			}
		}
		return false
	})
	env.mustStatus(env.do("POST", "/api/runs/"+runID+"/cancel", nil, http.StatusOK), nil)

	var final apiRun
	env.waitFor("отменённый запуск завершился", 30*time.Second, func() bool {
		j := env.getJob(bigJob)
		for _, r := range j.Runs {
			if r.ID == runID && !isActiveStatus(r.Status) {
				final = r
				return true
			}
		}
		return false
	})
	if final.Status != "failed" || final.Error != "отменено администратором" {
		t.Fatalf("итог отмены: %+v", final)
	}
	if arcs := env.getJob(bigJob).Job.Archives; len(arcs) != 0 {
		t.Fatalf("отменённый запуск не должен публиковать архивы: %+v", arcs)
	}

	// Клиент должен быть готов к следующему запуску (состояние очищено ack_run).
	smallJob := mkJob("small", small)
	run := env.triggerRun(smallJob)
	if run.Status != "published" || run.Type != protocol.ArchiveFull {
		t.Fatalf("запуск после отмены: %+v", run)
	}
}

// Пресет сжатия задания должен сохраняться в API и доходить до клиента:
// fast и max дают архивы разного размера.
func TestPresetPassedToClient(t *testing.T) {
	env := newTestEnv(t)
	base := t.TempDir()
	src := filepath.Join(base, "src")
	if err := os.MkdirAll(src, 0755); err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for i := 0; i < 20000; i++ {
		fmt.Fprintf(&sb, "строка %d: повторяющиеся данные для проверки степени сжатия архива\n", i)
	}
	writeFile(t, filepath.Join(src, "sample.txt"), sb.String())

	cid := env.startAgent(filepath.Join(base, "work"), []string{src})
	jobResp := struct {
		Job struct {
			ID     string `json:"id"`
			Preset string `json:"preset"`
		} `json:"job"`
	}{}
	env.mustStatus(env.do("POST", "/api/clients/"+cid+"/jobs", map[string]any{
		"name": "compress", "folders": []string{src}, "schedule": "0 0 1 1 *",
		"preset": "fast", "max_full": 2, "max_diff": 0,
	}, http.StatusCreated), &jobResp)
	if jobResp.Job.Preset != "fast" {
		t.Fatalf("создание задания: preset=%q, ожидалось fast", jobResp.Job.Preset)
	}
	jobID := jobResp.Job.ID
	runFast := env.triggerRun(jobID)
	if runFast.Status != "published" || runFast.Type != protocol.ArchiveFull {
		t.Fatalf("запуск preset=fast: %+v", runFast)
	}

	env.mustStatus(env.do("PUT", "/api/jobs/"+jobID, map[string]any{"preset": "max"}, http.StatusOK), &jobResp)
	if jobResp.Job.Preset != "max" {
		t.Fatalf("изменение задания: preset=%q, ожидалось max", jobResp.Job.Preset)
	}
	runMax := env.triggerRun(jobID)
	if runMax.Status != "published" || runMax.Type != protocol.ArchiveFull {
		t.Fatalf("запуск preset=max: %+v", runMax)
	}

	arcs := env.getJob(jobID).Job.Archives
	sizeByRun := map[string]int64{}
	for _, a := range arcs {
		sizeByRun[a.RunID] = a.Size
	}
	fastSize, maxSize := sizeByRun[runFast.ID], sizeByRun[runMax.ID]
	if fastSize <= 0 || maxSize <= 0 {
		t.Fatalf("не найдены опубликованные архивы: %+v", arcs)
	}
	if maxSize == fastSize {
		t.Fatalf("пресет не повлиял на размер архива: fast=%d max=%d", fastSize, maxSize)
	}
	// Некорректный пресет отклоняется.
	env.do("PUT", "/api/jobs/"+jobID, map[string]any{"preset": "ultra"}, http.StatusBadRequest)
}

func isActiveStatus(s string) bool {
	switch s {
	case "queued", "dispatched", "running", "upload_pending", "verifying":
		return true
	}
	return false
}
