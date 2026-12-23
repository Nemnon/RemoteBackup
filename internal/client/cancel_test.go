package client

import (
	"context"
	"io"
	"log"
	"testing"

	"remotebackup/internal/protocol"
)

func newCancelTestAgent(t *testing.T) *Agent {
	t.Helper()
	a, err := New(Config{
		Server:  "127.0.0.1:1",
		WorkDir: t.TempDir(),
		TempDir: t.TempDir(),
		Roots:   []string{t.TempDir()},
		Log:     log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func TestCancelRunArchiveReady(t *testing.T) {
	a := newCancelTestAgent(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.mu.Lock()
	a.run = &runState{
		RunID: "r-1", JobID: "j-1", JobName: "job", Type: protocol.ArchiveFull,
		ArchiveID: "a-1", Phase: protocol.PhaseArchiveReady,
	}
	a.runCtx = ctx
	a.runCancel = cancel
	a.mu.Unlock()

	res, err := a.cancelRun(protocol.CancelRunParams{RunID: "r-1"})
	if err != nil {
		t.Fatalf("cancelRun: %v", err)
	}
	if !res.Accepted || res.Phase != protocol.PhaseArchiveReady {
		t.Fatalf("неожиданный результат cancel_run: %+v", res)
	}
	select {
	case <-ctx.Done():
	default:
		t.Fatal("контекст запуска не отменён")
	}
	a.mu.Lock()
	phase, errText, cancelled := a.run.Phase, a.run.Error, a.runCancelled
	a.mu.Unlock()
	if phase != protocol.PhaseError || errText != "отменено администратором" || !cancelled {
		t.Fatalf("состояние после отмены: phase=%q error=%q cancelled=%v", phase, errText, cancelled)
	}

	// Чужой/неизвестный запуск не отменяется.
	res, err = a.cancelRun(protocol.CancelRunParams{RunID: "r-other"})
	if err != nil || res.Accepted {
		t.Fatalf("отмена чужого запуска: res=%+v err=%v", res, err)
	}
}

func TestFailRunUsesCancelMessage(t *testing.T) {
	a := newCancelTestAgent(t)
	a.mu.Lock()
	a.run = &runState{RunID: "r-2", JobID: "j-1", Phase: protocol.PhaseScanning}
	a.runCancelled = true
	a.mu.Unlock()
	a.failRun("r-2", "сканирование: context canceled")
	a.mu.Lock()
	phase, errText := a.run.Phase, a.run.Error
	a.mu.Unlock()
	if phase != protocol.PhaseError || errText != "отменено администратором" {
		t.Fatalf("после отмены: phase=%q error=%q", phase, errText)
	}
}
