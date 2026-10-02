package filelock

import (
	"path/filepath"
	"testing"
)

func TestTryIsExclusiveAndCanBeReacquired(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transfer.lock")
	first, acquired, err := Try(path)
	if err != nil || !acquired {
		t.Fatalf("first lock = %v, acquired=%t", err, acquired)
	}
	second, acquired, err := Try(path)
	if err != nil {
		t.Fatalf("second lock: %v", err)
	}
	if acquired || second != nil {
		t.Fatal("second lock unexpectedly acquired")
	}
	if err := first.Close(); err != nil {
		t.Fatalf("release first lock: %v", err)
	}

	third, acquired, err := Try(path)
	if err != nil || !acquired {
		t.Fatalf("reacquire lock = %v, acquired=%t", err, acquired)
	}
	if err := third.Close(); err != nil {
		t.Fatalf("release reacquired lock: %v", err)
	}
}
