package client

import (
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

var instanceTestSeq atomic.Uint64

func TestInstanceLockOnlyOneCopy(t *testing.T) {
	name := fmt.Sprintf("remote-backup-client-test-%d-%d-%d", os.Getpid(), time.Now().UnixNano(), instanceTestSeq.Add(1))
	release, err := AcquireInstanceLock(name)
	if err != nil {
		t.Fatalf("первый захват блокировки: %v", err)
	}
	defer release()

	if _, err := AcquireInstanceLock(name); !errors.Is(err, ErrInstanceAlreadyRunning) {
		t.Fatalf("повторный захват: ожидалась ErrInstanceAlreadyRunning, получено %v", err)
	}

	release()
	release2, err := AcquireInstanceLock(name)
	if err != nil {
		t.Fatalf("захват после освобождения: %v", err)
	}
	release2()

	release3, err := AcquireInstanceLock(name)
	if err != nil {
		t.Fatalf("повторный захват после освобождения: %v", err)
	}
	release3()
}
