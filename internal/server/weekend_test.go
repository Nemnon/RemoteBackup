package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"remotebackup/internal/protocol"
)

func TestInWeekendFullWindow(t *testing.T) {
	cases := []struct {
		at   time.Time
		want bool
	}{
		{time.Date(2026, time.December, 17, 23, 59, 0, 0, time.Local), false}, // четверг
		{time.Date(2026, time.December, 18, 17, 59, 0, 0, time.Local), false}, // пятница до 18:00
		{time.Date(2026, time.December, 18, 18, 0, 0, 0, time.Local), true},   // пятница 18:00
		{time.Date(2026, time.December, 19, 0, 0, 0, 0, time.Local), true},    // суббота
		{time.Date(2026, time.December, 20, 23, 59, 0, 0, time.Local), true},  // воскресенье
		{time.Date(2026, time.December, 21, 0, 0, 0, 0, time.Local), false},   // понедельник
	}
	for _, tc := range cases {
		if got := inWeekendFullWindow(tc.at); got != tc.want {
			t.Errorf("inWeekendFullWindow(%s)=%v, ожидалось %v", tc.at, got, tc.want)
		}
	}
}

func TestChooseArchiveTypeWeekendOnly(t *testing.T) {
	full := &Archive{ID: "a-full"}
	weekday := time.Date(2026, time.December, 16, 12, 0, 0, 0, time.Local) // среда
	fridayEvening := time.Date(2026, time.December, 18, 18, 0, 0, 0, time.Local)
	saturday := time.Date(2026, time.December, 19, 12, 0, 0, 0, time.Local)
	monday := time.Date(2026, time.December, 21, 12, 0, 0, 0, time.Local)

	cases := []struct {
		name         string
		job          *Job
		latestFull   *Archive
		diffsInGroup int
		now          time.Time
		wantType     string
		wantBase     string
	}{
		{
			name: "нет полного архива — полный сразу",
			job:  &Job{MaxDiff: 10, FullOnWeekend: true},
			now:  weekday, wantType: protocol.ArchiveFull,
		},
		{
			name: "лимит не исчерпан — diff",
			job:  &Job{MaxDiff: 10, FullOnWeekend: true}, latestFull: full,
			diffsInGroup: 4, now: weekday, wantType: protocol.ArchiveDiff, wantBase: full.ID,
		},
		{
			name: "лимит исчерпан в будни — diff продолжается",
			job:  &Job{MaxDiff: 10, FullOnWeekend: true}, latestFull: full,
			diffsInGroup: 10, now: weekday, wantType: protocol.ArchiveDiff, wantBase: full.ID,
		},
		{
			name: "лимит исчерпан в пятницу до 18:00 — diff",
			job:  &Job{MaxDiff: 10, FullOnWeekend: true}, latestFull: full,
			diffsInGroup: 10, now: time.Date(2026, time.December, 18, 17, 59, 0, 0, time.Local),
			wantType: protocol.ArchiveDiff, wantBase: full.ID,
		},
		{
			name: "лимит исчерпан в пятницу вечером — full",
			job:  &Job{MaxDiff: 10, FullOnWeekend: true}, latestFull: full,
			diffsInGroup: 10, now: fridayEvening, wantType: protocol.ArchiveFull,
		},
		{
			name: "лимит исчерпан в субботу — full",
			job:  &Job{MaxDiff: 10, FullOnWeekend: true}, latestFull: full,
			diffsInGroup: 10, now: saturday, wantType: protocol.ArchiveFull,
		},
		{
			name: "лимит исчерпан в понедельник — снова diff до выходных",
			job:  &Job{MaxDiff: 10, FullOnWeekend: true}, latestFull: full,
			diffsInGroup: 11, now: monday, wantType: protocol.ArchiveDiff, wantBase: full.ID,
		},
		{
			name: "опция выключена — полный при исчерпанном лимите",
			job:  &Job{MaxDiff: 10}, latestFull: full,
			diffsInGroup: 10, now: weekday, wantType: protocol.ArchiveFull,
		},
		{
			name: "MaxDiff меньше 5 — опция не действует",
			job:  &Job{MaxDiff: 4, FullOnWeekend: true}, latestFull: full,
			diffsInGroup: 4, now: weekday, wantType: protocol.ArchiveFull,
		},
		{
			name: "принудительный полный в будни — full",
			job:  &Job{MaxDiff: 10, FullOnWeekend: true, ForceFull: true}, latestFull: full,
			diffsInGroup: 2, now: weekday, wantType: protocol.ArchiveFull,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			typ, base := chooseArchiveType(tc.job, tc.latestFull, tc.diffsInGroup, tc.now)
			if typ != tc.wantType || base != tc.wantBase {
				t.Fatalf("получено (%s, %q), ожидалось (%s, %q)", typ, base, tc.wantType, tc.wantBase)
			}
		})
	}
}

func TestJobFullOnWeekendAPI(t *testing.T) {
	s := newUpdateTestServer(t, "", 0)
	c, err := s.store.CreateClient("client")
	if err != nil {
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
	do := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		var rd *strings.Reader
		if body != "" {
			rd = strings.NewReader(body)
		} else {
			rd = strings.NewReader("")
		}
		req := httptest.NewRequest(method, path, rd)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if method != http.MethodGet {
			req.Header.Set("X-Requested-With", "remotebackup")
		}
		for _, ck := range cookies {
			req.AddCookie(ck)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// MaxDiff=4: опция недоступна.
	rec := do(http.MethodPost, "/api/clients/"+c.ID+"/jobs", `{
		"name":"weekend","folders":["C:/data"],"schedule":"0 13 * * *",
		"max_full":2,"max_diff":4,"full_on_weekend":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("MaxDiff=4 с опцией: статус %d, тело %s", rec.Code, rec.Body.String())
	}

	// MaxDiff=5: опция сохраняется и возвращается.
	rec = do(http.MethodPost, "/api/clients/"+c.ID+"/jobs", `{
		"name":"weekend","folders":["C:/data"],"schedule":"0 13 * * *",
		"max_full":2,"max_diff":5,"full_on_weekend":true}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("создание задания: статус %d, тело %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Job struct {
			ID            string `json:"id"`
			MaxDiff       int    `json:"max_diff"`
			FullOnWeekend bool   `json:"full_on_weekend"`
		} `json:"job"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Job.MaxDiff != 5 || !created.Job.FullOnWeekend {
		t.Fatalf("созданное задание: %+v", created.Job)
	}
	j, err := s.store.GetJob(created.Job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !j.FullOnWeekend || j.MaxDiff != 5 {
		t.Fatalf("сохранённое задание: %+v", j)
	}

	// Уменьшение MaxDiff ниже 5 требует выключить опцию.
	rec = do(http.MethodPut, "/api/jobs/"+j.ID, `{"max_diff":4,"full_on_weekend":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("уменьшение MaxDiff с включённой опцией: статус %d, тело %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodPut, "/api/jobs/"+j.ID, `{"max_diff":4,"full_on_weekend":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("обновление задания: статус %d, тело %s", rec.Code, rec.Body.String())
	}
	j, err = s.store.GetJob(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if j.FullOnWeekend || j.MaxDiff != 4 {
		t.Fatalf("после обновления: %+v", j)
	}
}
