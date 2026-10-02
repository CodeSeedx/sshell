package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sshell/internal/filelock"
)

func TestFileLockIsExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.lock")
	first, acquired, err := filelock.Try(path)
	if err != nil || !acquired {
		t.Fatalf("first filelock.Try() = acquired %v, err %v", acquired, err)
	}

	second, acquired, err := filelock.Try(path)
	if err != nil {
		t.Fatalf("second filelock.Try: %v", err)
	}
	if acquired {
		_ = second.Close()
		t.Fatal("second filelock.Try unexpectedly acquired the lock")
	}

	if err := first.Close(); err != nil {
		t.Fatalf("release first lock: %v", err)
	}
	third, acquired, err := filelock.Try(path)
	if err != nil || !acquired {
		t.Fatalf("third filelock.Try() = acquired %v, err %v", acquired, err)
	}
	if err := third.Close(); err != nil {
		t.Fatalf("release third lock: %v", err)
	}
}

func TestRunRejectsLockedState(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "daemon.json")
	lock, acquired, err := filelock.Try(statePath + ".lock")
	if err != nil || !acquired {
		t.Fatalf("filelock.Try() = acquired %v, err %v", acquired, err)
	}
	defer lock.Close()

	err = Run(statePath)
	if !errors.Is(err, ErrDaemonAlreadyRunning) {
		t.Fatalf("Run() error = %v, want ErrDaemonAlreadyRunning", err)
	}
}

func TestEnsureClientPreservesStateWhileDaemonOwnsLock(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "daemon.json")
	original := []byte("state-being-published")
	if err := os.WriteFile(statePath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	lock, acquired, err := filelock.Try(statePath + ".lock")
	if err != nil || !acquired {
		t.Fatalf("filelock.Try() = acquired %v, err %v", acquired, err)
	}
	defer lock.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := EnsureClient(ctx, statePath); err == nil {
		t.Fatal("EnsureClient unexpectedly succeeded")
	}
	got, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read preserved state: %v", err)
	}
	if string(got) != string(original) {
		t.Fatalf("state changed to %q, want %q", got, original)
	}
}
