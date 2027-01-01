package secretring

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func openTestRing(t *testing.T) *fileRing {
	t.Helper()
	ring, err := openFileRing(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return ring
}

func TestFileRingStoreGetDelete(t *testing.T) {
	ring := openTestRing(t)
	if err := ring.Store("prod", "s3cr3t!"); err != nil {
		t.Fatal(err)
	}
	got, err := ring.Get("prod")
	if err != nil || got != "s3cr3t!" {
		t.Fatalf("Get = %q, %v; want s3cr3t!", got, err)
	}
	if err := ring.Delete("prod"); err != nil {
		t.Fatal(err)
	}
	if _, err := ring.Get("prod"); err == nil {
		t.Fatal("Get after Delete succeeded, want error")
	}
	// Deleting a missing account is a no-op, not an error.
	if err := ring.Delete("absent"); err != nil {
		t.Fatalf("Delete missing = %v", err)
	}
}

func TestFileRingCiphertextDoesNotLeakPlaintext(t *testing.T) {
	directory := t.TempDir()
	ring, err := openFileRing(directory)
	if err != nil {
		t.Fatal(err)
	}
	secret := "hunter2-hunter2-hunter2"
	if err := ring.Store("prod", secret); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(directory, "secretring.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), secret) {
		t.Fatal("keyring file contains the plaintext password")
	}
}

func TestFileRingSurvivesReopen(t *testing.T) {
	directory := t.TempDir()
	ring, err := openFileRing(directory)
	if err != nil {
		t.Fatal(err)
	}
	if err := ring.Store("staging", "pw-1"); err != nil {
		t.Fatal(err)
	}
	ring, err = openFileRing(directory)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ring.Get("staging")
	if err != nil || got != "pw-1" {
		t.Fatalf("after reopen Get = %q, %v; want pw-1", got, err)
	}
}

func TestFileRingIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits are not meaningful on Windows")
	}
	directory := t.TempDir()
	ring, err := openFileRing(directory)
	if err != nil {
		t.Fatal(err)
	}
	if err := ring.Store("prod", "secret"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(directory, "secretring.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("keyring file mode = %o, want no group/other bits", info.Mode().Perm())
	}
}

func TestFileRingRejectsCorruptMasterKey(t *testing.T) {
	directory := t.TempDir()
	ring, err := openFileRing(directory)
	if err != nil {
		t.Fatal(err)
	}
	if err := ring.Store("prod", "secret"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "secretring.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var document fileRingDocument
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	// Flip one hex nibble of the master key; the key must no longer validate.
	// Stay within the hex alphabet so the document still parses.
	const hexDigits = "0123456789abcdef"
	corrupt := []byte(document.MasterKey)
	flipped := false
	for i, b := range corrupt {
		index := strings.IndexByte(hexDigits, b)
		if index < 0 {
			continue
		}
		corrupt[i] = hexDigits[(index+1)%len(hexDigits)]
		flipped = true
		break
	}
	if !flipped {
		t.Fatal("test master key has no nibble to corrupt")
	}
	document.MasterKey = string(corrupt)
	dirty, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, dirty, 0o600); err != nil {
		t.Fatal(err)
	}
	// A changed master key still parses (valid hex), but must no longer be able
	// to open any stored ciphertext.
	ring, err = openFileRing(directory)
	if err != nil {
		t.Fatalf("reopen with corrupt key = %v, want open success and Get failure", err)
	}
	if _, err := ring.Get("prod"); err == nil {
		t.Fatal("Get with corrupt master key succeeded, want error")
	}
}

func TestFileRingToleranceForMissingEntries(t *testing.T) {
	ring := openTestRing(t)
	if _, err := ring.Get("does-not-exist"); err == nil {
		t.Fatal("Get for missing account succeeded, want error")
	}
}

// TestFileRingConcurrentAccessPreservesAllEntries drives the fileRing the way
// the daemon does: concurrent HTTP handlers sharing one ring. Run with -race to
// catch unsynchronized map access; the reopen check catches lost updates.
func TestFileRingConcurrentAccessPreservesAllEntries(t *testing.T) {
	directory := t.TempDir()
	ring, err := openFileRing(directory)
	if err != nil {
		t.Fatal(err)
	}
	const workers = 8
	const perWorker = 10
	var wg sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				account := fmt.Sprintf("conn-%d-%d", worker, i)
				secret := fmt.Sprintf("secret-%d-%d", worker, i)
				if err := ring.Store(account, secret); err != nil {
					t.Errorf("Store(%s): %v", account, err)
					return
				}
				if got, err := ring.Get(account); err != nil || got != secret {
					t.Errorf("Get(%s) = %q, %v; want %q", account, got, err, secret)
					return
				}
			}
		}(worker)
	}
	wg.Wait()

	reopened, err := openFileRing(directory)
	if err != nil {
		t.Fatal(err)
	}
	for worker := 0; worker < workers; worker++ {
		for i := 0; i < perWorker; i++ {
			account := fmt.Sprintf("conn-%d-%d", worker, i)
			want := fmt.Sprintf("secret-%d-%d", worker, i)
			got, err := reopened.Get(account)
			if err != nil || got != want {
				t.Fatalf("after reopen Get(%s) = %q, %v; want %q", account, got, err, want)
			}
		}
	}
}
