package control

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestStateRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "daemon.json")
	want := DaemonState{
		Version: APIVersion, Address: "127.0.0.1:12345", Token: "secret",
		PID: 42, StartedAt: time.Unix(123, 0),
	}
	if err := WriteState(path, want); err != nil {
		t.Fatalf("WriteState: %v", err)
	}
	got, err := ReadState(path)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	if got.Version != want.Version || got.Address != want.Address ||
		got.Token != want.Token || got.PID != want.PID || !got.StartedAt.Equal(want.StartedAt) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if info, err := os.Stat(path); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("state file permissions are too broad: %o", info.Mode().Perm())
	}
}

func TestWriteStateReplacesExistingState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.json")
	first := DaemonState{
		Version: APIVersion, Address: "127.0.0.1:10001", Token: "first",
		PID: 1, StartedAt: time.Unix(1, 0),
	}
	second := DaemonState{
		Version: APIVersion, Address: "127.0.0.1:10002", Token: "second",
		PID: 2, StartedAt: time.Unix(2, 0),
	}
	if err := WriteState(path, first); err != nil {
		t.Fatalf("write first state: %v", err)
	}
	if err := WriteState(path, second); err != nil {
		t.Fatalf("replace state: %v", err)
	}
	got, err := ReadState(path)
	if err != nil {
		t.Fatalf("read replacement state: %v", err)
	}
	if got.Token != second.Token || got.PID != second.PID || got.Address != second.Address {
		t.Fatalf("got %#v, want replacement %#v", got, second)
	}
}
