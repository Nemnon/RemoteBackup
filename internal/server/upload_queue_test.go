package server

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"remotebackup/internal/protocol"
)

type queueFakeAgent struct {
	mu        sync.Mutex
	uploads   int
	uploadIDs []string
}

func (f *queueFakeAgent) handle(method string, params json.RawMessage) (any, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch method {
	case protocol.MethodUpload:
		var p protocol.UploadParams
		_ = json.Unmarshal(params, &p)
		f.uploads++
		f.uploadIDs = append(f.uploadIDs, p.UploadID)
		return protocol.UploadAck{Accepted: true, Phase: protocol.PhaseUploading}, ""
	case protocol.MethodAckRun, protocol.MethodStartRun, protocol.MethodCancelRun:
		return struct{}{}, ""
	default:
		return nil, "неизвестный метод"
	}
}

func (f *queueFakeAgent) uploadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.uploads
}

func TestUploadQueueLimit(t *testing.T) {
	s, err := New(Config{
		WebAddr: "127.0.0.1:0", AgentAddr: "127.0.0.1:0",
		DataDir:       filepath.Join(t.TempDir(), "data"),
		AdminPassword: "pw", PollInterval: 20 * time.Millisecond,
		UploadConcurrency: 1,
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

	type agentEnv struct {
		clientID string
		runID    string
		fake     *queueFakeAgent
		ac       *agentConn
		cleanup  func()
	}
	newAgent := func(name string) *agentEnv {
		c, err := s.store.CreateClient(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.store.UpdateClientHello(c.ID, "linux", "amd64", "3.0.1", name, "127.0.0.1", []protocol.Root{{Path: "/", Label: "/"}}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.SetClientOnline(c.ID, true, ""); err != nil {
			t.Fatal(err)
		}
		job := &Job{ClientID: c.ID, Name: name, Folders: []string{"/data"}, Schedule: "0 0 1 1 *", Preset: "fast", MaxFull: 2, MaxDiff: 1, Enabled: true}
		if err := s.store.CreateJob(job); err != nil {
			t.Fatal(err)
		}
		run := &Run{ClientID: c.ID, JobID: job.ID, Trigger: "manual", Status: "dispatched", Phase: "dispatched",
			Type: protocol.ArchiveFull, ArchiveID: newID("a"), ProgressJSON: "{}", WarningsJSON: "[]"}
		if err := s.store.CreateRun(run); err != nil {
			t.Fatal(err)
		}
		fake := &queueFakeAgent{}
		ac, cleanup := newFakeAgentConn(t, s, c.ID, fake.handle)
		return &agentEnv{clientID: c.ID, runID: run.ID, fake: fake, ac: ac, cleanup: cleanup}
	}
	reportReady := func(a *agentEnv) {
		s.processStatus(a.ac, &protocol.StatusResult{
			Run: &protocol.RunStatus{RunID: a.runID, Phase: protocol.PhaseArchiveReady, ArchiveSize: 100},
			Now: nowMs(),
		})
	}

	first := newAgent("first")
	defer first.cleanup()
	second := newAgent("second")
	defer second.cleanup()

	reportReady(first)
	if got := first.fake.uploadCount(); got != 1 {
		t.Fatalf("первая загрузка должна получить команду upload, вызовов: %d", got)
	}
	reportReady(second)
	if got := second.fake.uploadCount(); got != 0 {
		t.Fatalf("вторая загрузка должна ждать очереди, вызовов upload: %d", got)
	}
	r2, err := s.store.GetRun(second.runID)
	if err != nil {
		t.Fatal(err)
	}
	if r2.UploadID != "" {
		t.Fatalf("сеанс загрузки для ожидающего запуска не должен создаваться: %q", r2.UploadID)
	}

	// Освобождаем слот: первая загрузка завершается ошибкой.
	if err := s.store.FinishRun(first.runID, "failed", protocol.PhaseError, "тест", nil, protocol.RunProgress{}); err != nil {
		t.Fatal(err)
	}
	reportReady(second)
	if got := second.fake.uploadCount(); got != 1 {
		t.Fatalf("вторая загрузка должна получить команду upload после освобождения слота, вызовов: %d", got)
	}
}
