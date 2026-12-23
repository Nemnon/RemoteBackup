package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Обзор, список клиентов и карточка задания должны оставаться компактными
// даже при больших текстах предупреждений: полные тексты ошибок и
// предупреждений отдаются только отдельным запросом GET /api/runs/{id}.
func TestOverviewIsCompactAndJobDetailsAreComplete(t *testing.T) {
	s := newUpdateTestServer(t, "", 0)
	c, err := s.store.CreateClient("client-a")
	if err != nil {
		t.Fatal(err)
	}
	jobDone := &Job{ClientID: c.ID, Name: "Desktop", Schedule: "0 * * * *", MaxFull: 2, MaxDiff: 3, Enabled: true}
	jobActive := &Job{ClientID: c.ID, Name: "Docs", Schedule: "0 * * * *", MaxFull: 2, MaxDiff: 3, Enabled: true}
	for _, j := range []*Job{jobDone, jobActive} {
		if err := s.store.CreateJob(j); err != nil {
			t.Fatal(err)
		}
	}
	bigWarn := "warning-" + strings.Repeat("w", 2<<20)
	warns, _ := json.Marshal([]string{bigWarn})
	now := nowMs()
	doneRun := &Run{
		ClientID: c.ID, JobID: jobDone.ID, Trigger: "manual", Status: "published", Type: "full",
		CreatedAt: now - 2000, StartedAt: now - 1500, FinishedAt: now - 1000, WarningsJSON: string(warns),
	}
	activeRun := &Run{
		ClientID: c.ID, JobID: jobActive.ID, Trigger: "schedule", Status: "running", Type: "diff",
		Phase: "archiving", ProgressJSON: "{}", CreatedAt: now, StartedAt: now, WarningsJSON: string(warns),
	}
	for _, r := range []*Run{doneRun, activeRun} {
		if err := s.store.CreateRun(r); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.store.db.Exec(`INSERT INTO archives(id,client_id,job_id,run_id,type,base_archive_id,file_name,rel_path,size,sha256,manifest_sha256,file_count,created_at,published_at,deleted_at,published_seq)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"a-1", c.ID, jobDone.ID, doneRun.ID, "full", "", "full.rbz", "full.rbz", 12345, "sha", "msha", 7, now-900, now-800, 0, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.db.Exec(`INSERT INTO archives(id,client_id,job_id,run_id,type,base_archive_id,file_name,rel_path,size,sha256,manifest_sha256,file_count,created_at,published_at,deleted_at,published_seq)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"a-2", c.ID, jobDone.ID, doneRun.ID, "diff", "a-1", "diff.rbz", "diff.rbz", 2345, "sha2", "msha2", 3, now-700, now-600, 0, 2); err != nil {
		t.Fatal(err)
	}
	// Удалённый ротацией архив не должен попадать в счётчики задания.
	if _, err := s.store.db.Exec(`INSERT INTO archives(id,client_id,job_id,run_id,type,base_archive_id,file_name,rel_path,size,sha256,manifest_sha256,file_count,created_at,published_at,deleted_at,published_seq)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"a-3", c.ID, jobDone.ID, doneRun.ID, "diff", "a-1", "old.rbz", "old.rbz", 100, "sha3", "msha3", 1, now-1700, now-1600, now-500, 0); err != nil {
		t.Fatal(err)
	}

	h := s.webHandler()
	login := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"password":"pw"}`))
	loginRec := httptest.NewRecorder()
	h.ServeHTTP(loginRec, login)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login: статус %d: %s", loginRec.Code, loginRec.Body.String())
	}
	cookies := loginRec.Result().Cookies()
	get := func(path string) (int, []byte) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		for _, ck := range cookies {
			req.AddCookie(ck)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.Bytes()
	}

	type runBrief struct {
		ID            string `json:"id"`
		Status        string `json:"status"`
		WarningsCount *int   `json:"warnings_count"`
	}
	type jobBrief struct {
		ID           string    `json:"id"`
		ActiveRun    *runBrief `json:"active_run"`
		LastRun      *runBrief `json:"last_run"`
		ArchivesFull int       `json:"archives_full"`
		ArchivesDiff int       `json:"archives_diff"`
	}
	var ov struct {
		Clients []struct {
			ID        string     `json:"id"`
			JobCount  int        `json:"job_count"`
			ActiveRun *runBrief  `json:"active_run"`
			Jobs      []jobBrief `json:"jobs"`
		} `json:"clients"`
	}

	code, body := get("/api/overview")
	if code != http.StatusOK {
		t.Fatalf("/api/overview: статус %d", code)
	}
	if strings.Contains(string(body), bigWarn) {
		t.Fatal("/api/overview не должен содержать текст предупреждений")
	}
	if len(body) > 64<<10 {
		t.Fatalf("/api/overview слишком большой: %d байт", len(body))
	}
	if err := json.Unmarshal(body, &ov); err != nil {
		t.Fatalf("разбор /api/overview: %v", err)
	}
	if len(ov.Clients) != 1 || ov.Clients[0].JobCount != 2 || len(ov.Clients[0].Jobs) != 2 {
		t.Fatalf("неожиданный состав обзора: %s", body)
	}
	cl := ov.Clients[0]
	if cl.ActiveRun == nil || cl.ActiveRun.Status != "running" || cl.ActiveRun.WarningsCount == nil || *cl.ActiveRun.WarningsCount != 1 {
		t.Fatalf("активный запуск клиента в обзоре: %+v", cl.ActiveRun)
	}
	byID := map[string]jobBrief{}
	for _, j := range cl.Jobs {
		byID[j.ID] = j
	}
	jd := byID[jobDone.ID]
	if jd.ActiveRun != nil || jd.LastRun == nil || jd.LastRun.Status != "published" || jd.LastRun.WarningsCount == nil || *jd.LastRun.WarningsCount != 1 {
		t.Fatalf("задание с завершённым запуском в обзоре: %+v", jd)
	}
	if jd.ArchivesFull != 1 || jd.ArchivesDiff != 1 {
		t.Fatalf("счётчики архивов задания: full=%d diff=%d, ожидалось 1/1", jd.ArchivesFull, jd.ArchivesDiff)
	}
	ja := byID[jobActive.ID]
	if ja.ActiveRun == nil || ja.ActiveRun.Status != "running" || ja.ActiveRun.WarningsCount == nil || *ja.ActiveRun.WarningsCount != 1 {
		t.Fatalf("задание с активным запуском в обзоре: %+v", ja)
	}
	if ja.ArchivesFull != 0 || ja.ArchivesDiff != 0 {
		t.Fatalf("счётчики архивов задания без архивов: full=%d diff=%d", ja.ArchivesFull, ja.ArchivesDiff)
	}

	// Список клиентов (без заданий) тоже без предупреждений.
	code, listBody := get("/api/clients")
	if code != http.StatusOK || strings.Contains(string(listBody), bigWarn) {
		t.Fatalf("/api/clients: статус %d, размер %d", code, len(listBody))
	}

	// История запусков клиента не содержит предупреждений.
	code, clientBody := get("/api/clients/" + c.ID)
	if code != http.StatusOK {
		t.Fatalf("/api/clients/{id}: статус %d", code)
	}
	if strings.Contains(string(clientBody), bigWarn) {
		t.Fatal("/api/clients/{id} не должен содержать текст предупреждений")
	}
	var clientResp struct {
		Runs []runBrief `json:"runs"`
	}
	if err := json.Unmarshal(clientBody, &clientResp); err != nil {
		t.Fatalf("разбор /api/clients/{id}: %v", err)
	}
	if len(clientResp.Runs) != 2 {
		t.Fatalf("история запусков клиента: %+v", clientResp.Runs)
	}
	for _, r := range clientResp.Runs {
		if r.WarningsCount == nil || *r.WarningsCount != 1 {
			t.Fatalf("warnings_count в истории запусков: %+v", r)
		}
	}

	// Карточка задания содержит архивы, но без текстов предупреждений.
	code, jobBody := get("/api/jobs/" + jobDone.ID)
	if code != http.StatusOK {
		t.Fatalf("/api/jobs/{id}: статус %d", code)
	}
	if strings.Contains(string(jobBody), bigWarn) {
		t.Fatal("/api/jobs/{id} не должен содержать текст предупреждений")
	}
	var jobResp struct {
		Job struct {
			Archives  []Archive `json:"archives"`
			ActiveRun *runBrief `json:"active_run"`
		} `json:"job"`
		Runs []runBrief `json:"runs"`
	}
	if err := json.Unmarshal(jobBody, &jobResp); err != nil {
		t.Fatalf("разбор /api/jobs/{id}: %v", err)
	}
	if len(jobResp.Job.Archives) != 2 || len(jobResp.Runs) != 1 || jobResp.Runs[0].WarningsCount == nil {
		t.Fatalf("карточка задания: archives=%d runs=%+v", len(jobResp.Job.Archives), jobResp.Runs)
	}

	// Активный запуск задания тоже краткий (без текстов предупреждений).
	code, activeJobBody := get("/api/jobs/" + jobActive.ID)
	if code != http.StatusOK || strings.Contains(string(activeJobBody), bigWarn) {
		t.Fatalf("/api/jobs/{id} активного задания: статус %d, размер %d", code, len(activeJobBody))
	}
	var activeJobResp struct {
		Job struct {
			ActiveRun *runBrief `json:"active_run"`
		} `json:"job"`
	}
	if err := json.Unmarshal(activeJobBody, &activeJobResp); err != nil {
		t.Fatalf("разбор карточки активного задания: %v", err)
	}
	if activeJobResp.Job.ActiveRun == nil || activeJobResp.Job.ActiveRun.Status != "running" || activeJobResp.Job.ActiveRun.WarningsCount == nil || *activeJobResp.Job.ActiveRun.WarningsCount != 1 {
		t.Fatalf("активный запуск в карточке задания: %+v", activeJobResp.Job.ActiveRun)
	}

	// Подробности запуска (полные предупреждения) отдаются отдельным запросом.
	code, runBody := get("/api/runs/" + doneRun.ID)
	if code != http.StatusOK {
		t.Fatalf("/api/runs/{id}: статус %d", code)
	}
	if !strings.Contains(string(runBody), bigWarn) {
		t.Fatal("/api/runs/{id} должен содержать полный текст предупреждений")
	}
	if code, _ := get("/api/runs/r-unknown"); code != http.StatusNotFound {
		t.Fatalf("/api/runs/r-unknown: статус %d, ожидался 404", code)
	}
}
