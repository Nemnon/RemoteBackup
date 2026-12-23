package server

import (
	"io"
	"log"
	"path/filepath"
	"testing"
	"time"
)

// newSchedulerTestServer создаёт сервер без запуска фоновых циклов, чтобы
// планировщик можно было проверять детерминированно через schedulerTick.
func newSchedulerTestServer(t *testing.T) *Server {
	t.Helper()
	s, err := New(Config{
		WebAddr: "127.0.0.1:0", AgentAddr: "127.0.0.1:0",
		DataDir:       filepath.Join(t.TempDir(), "data"),
		AdminPassword: "pw", PollInterval: time.Second,
		Log: log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

func setTestClientOffline(t *testing.T, s *Server, clientID string, lastSeen time.Time) {
	t.Helper()
	if _, err := s.store.db.Exec(`UPDATE clients SET online=0, last_seen_at=? WHERE id=?`, lastSeen.UnixMilli(), clientID); err != nil {
		t.Fatal(err)
	}
}

func createTestScheduledJob(t *testing.T, s *Server, clientID string, nextRun int64) *Job {
	t.Helper()
	job := &Job{
		ClientID: clientID, Name: "nightly", Schedule: "0 3 * * *",
		MaxFull: 2, MaxDiff: 3, Enabled: true, NextRunAt: nextRun,
	}
	if err := s.store.CreateJob(job); err != nil {
		t.Fatal(err)
	}
	return job
}

func TestSchedulerSkipsDueJobWhenClientOfflineTooLong(t *testing.T) {
	s := newSchedulerTestServer(t)
	c, err := s.store.CreateClient("offline-client")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	setTestClientOffline(t, s, c.ID, now.Add(-2*time.Hour))
	scheduledFor := now.Add(-time.Minute).UnixMilli()
	job := createTestScheduledJob(t, s, c.ID, scheduledFor)

	s.schedulerTick()

	updated, err := s.store.GetJob(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.NextRunAt <= now.UnixMilli() {
		t.Fatalf("next_run_at не перенесён на следующее время: %d", updated.NextRunAt)
	}
	runs, err := s.store.ListRunSummariesByJob(job.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 {
		t.Fatalf("для отсутствующего более часа клиента запуск не должен ставиться в очередь: %+v", runs)
	}
}

func TestSchedulerQueuesDueJobWhenClientRecentlyOfflineOrOnline(t *testing.T) {
	cases := []struct {
		name     string
		online   bool
		lastSeen time.Time
	}{
		{"offline-less-than-hour", false, time.Now().Add(-30 * time.Minute)},
		{"online-with-old-last-seen", true, time.Now().Add(-2 * time.Hour)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSchedulerTestServer(t)
			c, err := s.store.CreateClient("client")
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			if _, err := s.store.db.Exec(`UPDATE clients SET online=?, last_seen_at=? WHERE id=?`, boolInt(tc.online), tc.lastSeen.UnixMilli(), c.ID); err != nil {
				t.Fatal(err)
			}
			scheduledFor := now.Add(-time.Minute).UnixMilli()
			job := createTestScheduledJob(t, s, c.ID, scheduledFor)

			s.schedulerTick()

			runs, err := s.store.ListRunSummariesByJob(job.ID, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(runs) != 1 || runs[0].Status != "queued" || runs[0].Trigger != "schedule" || runs[0].ScheduledFor != scheduledFor {
				t.Fatalf("ожидался один запуск в очереди: %+v", runs)
			}
			updated, err := s.store.GetJob(job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if updated.NextRunAt <= now.UnixMilli() {
				t.Fatalf("next_run_at не перенесён: %d", updated.NextRunAt)
			}
		})
	}
}

func TestSchedulerDropsQueuedScheduledRunsForLongOfflineClient(t *testing.T) {
	s := newSchedulerTestServer(t)
	now := time.Now()
	c, err := s.store.CreateClient("offline-client")
	if err != nil {
		t.Fatal(err)
	}
	setTestClientOffline(t, s, c.ID, now.Add(-2*time.Hour))
	future := now.Add(24 * time.Hour).UnixMilli()
	job := createTestScheduledJob(t, s, c.ID, future)
	base := Run{
		ClientID: c.ID, JobID: job.ID, Status: "queued", Type: "full",
		ProgressJSON: "{}", WarningsJSON: "[]",
		ScheduledFor: now.Add(-2 * time.Hour).UnixMilli(), CreatedAt: now.Add(-2 * time.Hour).UnixMilli(),
	}
	scheduled := base
	scheduled.ID = "r-scheduled"
	scheduled.Trigger = "schedule"
	manual := base
	manual.ID = "r-manual"
	manual.Trigger = "manual"
	for _, r := range []*Run{&scheduled, &manual} {
		if err := s.store.CreateRun(r); err != nil {
			t.Fatal(err)
		}
	}

	// Клиент, отсутствующий меньше часа, сохраняет свой запуск в очереди.
	c2, err := s.store.CreateClient("recently-offline")
	if err != nil {
		t.Fatal(err)
	}
	setTestClientOffline(t, s, c2.ID, now.Add(-30*time.Minute))
	job2 := createTestScheduledJob(t, s, c2.ID, future)
	recent := base
	recent.ID = "r-recent"
	recent.ClientID = c2.ID
	recent.JobID = job2.ID
	recent.Trigger = "schedule"
	if err := s.store.CreateRun(&recent); err != nil {
		t.Fatal(err)
	}

	s.schedulerTick()

	r, err := s.store.GetRun(scheduled.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "failed" || r.Phase != "error" || r.Error != offlineSkipError {
		t.Fatalf("запланированный запуск должен быть снят: status=%q phase=%q error=%q", r.Status, r.Phase, r.Error)
	}
	if r, _ := s.store.GetRun(manual.ID); r.Status != "queued" {
		t.Fatalf("ручной запуск не должен сниматься: %q", r.Status)
	}
	if r, _ := s.store.GetRun(recent.ID); r.Status != "queued" {
		t.Fatalf("запуск клиента, отсутствующего менее часа, не должен сниматься: %q", r.Status)
	}
	if j, err := s.store.GetJob(job.ID); err != nil || j.NextRunAt != future {
		t.Fatalf("next_run_at задания изменился: %+v, %v", j, err)
	}
}

func TestRecoverScheduleSkipsMissedRunForLongOfflineClient(t *testing.T) {
	s := newSchedulerTestServer(t)
	c, err := s.store.CreateClient("offline-client")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	setTestClientOffline(t, s, c.ID, now.Add(-2*time.Hour))
	job := createTestScheduledJob(t, s, c.ID, now.Add(-time.Hour).UnixMilli())

	s.recoverScheduleLocked()

	runs, err := s.store.ListRunSummariesByJob(job.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 {
		t.Fatalf("пропущенный запуск не должен создаваться для отсутствующего более часа клиента: %+v", runs)
	}
	updated, err := s.store.GetJob(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.NextRunAt <= now.UnixMilli() {
		t.Fatalf("next_run_at не перенесён: %d", updated.NextRunAt)
	}
}
