package client

import (
	"bufio"
	"context"
	"io"
	"log"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"remotebackup/internal/protocol"
)

func TestReconnectBackoffSequenceAndReset(t *testing.T) {
	var bo reconnectBackoff
	want := []time.Duration{
		1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
		15 * time.Second, 15 * time.Second,
	}
	for i, w := range want {
		if got := bo.Next(); got != w {
			t.Fatalf("шаг %d: ожидалось %v, получено %v", i, w, got)
		}
	}
	bo.Reset()
	if got := bo.Next(); got != time.Second {
		t.Fatalf("после успешного подключения ожидалась пауза 1s, получено %v", got)
	}
}

func TestControlReadTimeout(t *testing.T) {
	cases := []struct {
		pollMs int
		want   time.Duration
	}{
		{0, 30 * time.Second},
		{1000, 30 * time.Second},
		{20000, 60 * time.Second},
		{600000, 10 * time.Minute},
	}
	for _, tc := range cases {
		if got := controlReadTimeout(tc.pollMs); got != tc.want {
			t.Fatalf("poll=%d: ожидалось %v, получено %v", tc.pollMs, tc.want, got)
		}
	}
}

func TestAgentReconnectsAfterSilentServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var accepts atomic.Int32
	var mu sync.Mutex
	var conns []net.Conn
	done := make(chan struct{})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
			accepts.Add(1)
			go func(c net.Conn) {
				br := bufio.NewReader(c)
				if _, err := protocol.ReadMessage(br); err != nil {
					return
				}
				// Сервер отвечает на hello, но после этого молчит: клиент
				// должен сам обнаружить потерю канала по таймауту чтения.
				_ = protocol.WriteMessage(c, nil, protocol.HelloAck{
					Type: protocol.TypeHelloAck, OK: true, ClientID: "c-test", PollIntervalMs: 10,
				})
				<-done
			}(conn)
		}
	}()
	cleanup := func() {
		close(done)
		ln.Close()
		mu.Lock()
		for _, c := range conns {
			c.Close()
		}
		mu.Unlock()
	}
	defer cleanup()

	work := t.TempDir()
	roots := t.TempDir()
	if err := os.WriteFile(roots+"/x.txt", []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	a, err := New(Config{
		Server:  ln.Addr().String(),
		WorkDir: work,
		TempDir: t.TempDir(),
		Roots:   []string{roots},
		Log:     log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	a.controlTimeout = 150 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- a.Run(ctx) }()

	deadline := time.Now().Add(4 * time.Second)
	for accepts.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		t.Fatal("агент не остановился после отмены контекста")
	}
	if got := accepts.Load(); got < 2 {
		t.Fatalf("клиент не переподключился после молчания сервера, подключений: %d", got)
	}
}
