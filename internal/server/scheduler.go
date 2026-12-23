package server

import (
	"context"
	"time"

	"remotebackup/internal/cron"
	"remotebackup/internal/protocol"
)

// offlineSkipAfter — сколько клиент может отсутствовать в сети, чтобы для него
// ещё имело смысл ставить в очередь пропущенное срабатывание расписания. Если
// клиент не в сети дольше, срабатывание пропускается и задание ждёт следующего
// времени по расписанию.
const offlineSkipAfter = time.Hour

const offlineSkipError = "клиент не в сети более часа — запуск пропущен"

// clientOfflineTooLong сообщает, что клиент не в сети и отсутствует дольше
// offlineSkipAfter (в том числе если он ещё ни разу не подключался).
func clientOfflineTooLong(c *Client, now time.Time) bool {
	return !c.Online && now.UnixMilli()-c.LastSeenAt > offlineSkipAfter.Milliseconds()
}

// nextRun вычисляет следующее срабатывание расписания строго после now. Все
// расписания интерпретируются в едином часовом поясе — локальном времени
// сервера (time.Local).
func nextRun(job *Job, now time.Time) (int64, error) {
	sched, err := cron.Parse(job.Schedule)
	if err != nil {
		return 0, err
	}
	next, err := sched.Next(now, time.Local)
	if err != nil {
		return 0, err
	}
	return next.UnixMilli(), nil
}

func (s *Server) schedulerLoop(ctx context.Context) {
	s.pollMu.Lock()
	s.recoverScheduleLocked()
	s.pollMu.Unlock()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.schedulerTick()
		}
	}
}

// recoverScheduleLocked выполняется один раз при запуске. Если next_run_at
// задания находится в прошлом (сервер не работал), ставится в очередь ровно
// один догоняющий запуск с триггером "missed", а расписание сдвигается за
// текущее время. Поэтому перезапуск сервера никогда не вызывает лавину
// пропущенных запусков.
func (s *Server) recoverScheduleLocked() {
	now := time.Now()
	jobs, err := s.store.ListAllJobs()
	if err != nil {
		s.log.Warnf("восстановление расписания: %v", err)
		return
	}
	changed := false
	for _, job := range jobs {
		if job.Enabled && job.NextRunAt == 0 {
			next, err := nextRun(job, now)
			if err != nil {
				s.log.Warnf("задание %s: некорректное расписание %q: %v", job.ID, job.Schedule, err)
				continue
			}
			_ = s.store.SetJobNextRun(job.ID, next)
			job.NextRunAt = next
			continue
		}
		if job.NextRunAt == 0 {
			continue
		}
		if job.NextRunAt <= now.UnixMilli() {
			if job.Enabled {
				skip := false
				if c, err := s.store.GetClient(job.ClientID); err == nil && clientOfflineTooLong(c, now) {
					skip = true
					s.log.Infof("задание %s: пропущенный запуск не создан — клиент %s не в сети более %s", job.ID, c.ID, offlineSkipAfter)
				}
				if !skip {
					if _, err := s.store.GetActiveRunForJob(job.ID); err == ErrNotFound {
						if r, err := s.enqueueRunLocked(job, "missed", job.NextRunAt); err == nil && r != nil {
							changed = true
							s.log.Infof("задание %s: поставлен пропущенный запуск %s (scheduled_for=%d)", job.ID, r.ID, job.NextRunAt)
						}
					}
				}
			}
			next, err := nextRun(job, now)
			if err != nil {
				s.log.Warnf("задание %s: некорректное расписание %q: %v", job.ID, job.Schedule, err)
				continue
			}
			_ = s.store.SetJobNextRun(job.ID, next)
		}
	}
	if changed {
		s.broadcast()
	}
}

func (s *Server) schedulerTick() {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	now := time.Now()
	nowms := now.UnixMilli()
	jobs, err := s.store.ListAllJobs()
	if err != nil {
		return
	}
	changed := false
	// Снимаем запланированные запуски, которые ждут клиента, отсутствующего
	// в сети дольше часа: ожидание прекращается, задание остаётся на своём
	// следующем времени по расписанию. Ручные запуски не трогаем.
	if queued, err := s.store.ListQueuedRuns(); err == nil {
		offline := map[string]bool{}
		for _, r := range queued {
			if r.Trigger != "schedule" && r.Trigger != "missed" {
				continue
			}
			tooLong, ok := offline[r.ClientID]
			if !ok {
				if c, err := s.store.GetClient(r.ClientID); err == nil {
					tooLong = clientOfflineTooLong(c, now)
				}
				offline[r.ClientID] = tooLong
			}
			if !tooLong {
				continue
			}
			if err := s.store.FinishRun(r.ID, "failed", protocol.PhaseError, offlineSkipError, nil, protocol.RunProgress{}); err == nil {
				changed = true
				s.log.Infof("запуск %s задания %s снят с ожидания: клиент не в сети более %s", r.ID, r.JobID, offlineSkipAfter)
			}
		}
	}
	for _, job := range jobs {
		if !job.Enabled || job.NextRunAt == 0 || job.NextRunAt > nowms {
			continue
		}
		scheduledFor := job.NextRunAt
		next, err := nextRun(job, now)
		if err != nil {
			s.log.Warnf("задание %s: некорректное расписание %q: %v", job.ID, job.Schedule, err)
			continue
		}
		_ = s.store.SetJobNextRun(job.ID, next)
		if c, err := s.store.GetClient(job.ClientID); err == nil && clientOfflineTooLong(c, now) {
			s.log.Infof("задание %s: срабатывание расписания в %d пропущено — клиент %s не в сети более %s; следующий запуск %d", job.ID, scheduledFor, c.ID, offlineSkipAfter, next)
			continue
		}
		// Совпадающие расписания нескольких заданий одного клиента допустимы:
		// каждое задание получает собственный запуск, поставленный в очередь.
		// Одновременно отправляется только один запуск на клиента, остальные
		// ждут в очереди.
		if active, err := s.store.GetActiveRunForJob(job.ID); err == nil && active != nil {
			// Предыдущий запуск этого задания всё ещё активен: сворачиваем
			// срабатывание, чтобы не накапливать запуски.
			s.log.Infof("задание %s: срабатывание расписания в %d пропущено, запуск %s всё ещё в состоянии %s", job.ID, scheduledFor, active.ID, active.Status)
			continue
		}
		r, err := s.enqueueRunLocked(job, "schedule", scheduledFor)
		if err != nil {
			s.log.Errorf("задание %s: постановка в очередь: %v", job.ID, err)
			continue
		}
		if r != nil {
			changed = true
			s.log.Infof("задание %s: поставлен запуск %s (scheduled_for=%d)", job.ID, r.ID, scheduledFor)
			s.kickClient(job.ClientID)
		}
	}
	if changed {
		s.broadcast()
	}
}

// enqueueRunLocked создаёт запуск в очереди, если у задания ещё нет активного
// запуска. Вызывающий должен держать pollMu.
func (s *Server) enqueueRunLocked(job *Job, trigger string, scheduledFor int64) (*Run, error) {
	if active, err := s.store.GetActiveRunForJob(job.ID); err == nil && active != nil {
		return nil, nil
	}
	r := &Run{
		ID: newID("r"), ClientID: job.ClientID, JobID: job.ID, Trigger: trigger,
		Status: "queued", ScheduledFor: scheduledFor,
		ProgressJSON: "{}", WarningsJSON: "[]",
	}
	if err := s.store.CreateRun(r); err != nil {
		return nil, err
	}
	return r, nil
}

// EnqueueManualRun ставит запуск в очередь по запросу администратора.
func (s *Server) EnqueueManualRun(jobID string) (*Run, error) {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	job, err := s.store.GetJob(jobID)
	if err != nil {
		return nil, err
	}
	active, err := s.store.GetActiveRunForJob(job.ID)
	if err == nil && active != nil {
		return nil, errRunActive
	}
	r, err := s.enqueueRunLocked(job, "manual", nowMs())
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, errRunActive
	}
	s.broadcast()
	s.kickClient(job.ClientID)
	return r, nil
}
