package control

import (
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func testPublicKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	return signer.PublicKey()
}

func TestAppendKnownHostCreatesFile(t *testing.T) {
	key := testPublicKey(t)
	path := filepath.Join(t.TempDir(), "known_hosts")
	host := "example.com:2222"

	if err := AppendKnownHost(path, host, key.Marshal()); err != nil {
		t.Fatalf("AppendKnownHost: %v", err)
	}
	callback, err := knownhosts.New(path)
	if err != nil {
		t.Fatalf("knownhosts.New: %v", err)
	}
	if err := callback("example.com:2222", &net.TCPAddr{}, key); err != nil {
		t.Fatalf("recorded key does not verify: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
		}
	}
}

func TestAppendKnownHostPreservesContentAndMode(t *testing.T) {
	key := testPublicKey(t)
	path := filepath.Join(t.TempDir(), "known_hosts")
	host := "example.com:2222"

	if err := os.WriteFile(path, []byte("# header comment\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := AppendKnownHost(path, host, key.Marshal()); err != nil {
		t.Fatalf("AppendKnownHost: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), "# header comment\n") {
		t.Fatalf("original content lost: %q", string(data))
	}
	if !strings.Contains(string(data), knownhosts.Line([]string{host}, key)) {
		t.Fatalf("line missing: %q", string(data))
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("mode = %v, want 0644 preserved", info.Mode().Perm())
		}
	}
}

func TestAppendKnownHostIdempotent(t *testing.T) {
	key := testPublicKey(t)
	path := filepath.Join(t.TempDir(), "known_hosts")
	host := "example.com:2222"

	if err := AppendKnownHost(path, host, key.Marshal()); err != nil {
		t.Fatal(err)
	}
	if err := AppendKnownHost(path, host, key.Marshal()); err != nil {
		t.Fatalf("second append: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line := knownhosts.Line([]string{host}, key) + "\n"
	if count := strings.Count(string(data), line); count != 1 {
		t.Fatalf("line appears %d times, want 1: %q", count, string(data))
	}
}

func TestAppendKnownHostAddsNewlineAfterTrailingText(t *testing.T) {
	key := testPublicKey(t)
	path := filepath.Join(t.TempDir(), "known_hosts")
	host := "example.com:2222"

	// A pre-existing line with no trailing newline must be preserved and the
	// new line placed on its own line.
	first := testPublicKey(t)
	existingLine := knownhosts.Line([]string{"other.example.com"}, first)
	if err := os.WriteFile(path, []byte(existingLine), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AppendKnownHost(path, host, key.Marshal()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 lines, got %d: %q", len(lines), string(data))
	}
}

func TestAppendKnownHostRejectsBadBlob(t *testing.T) {
	if err := AppendKnownHost(filepath.Join(t.TempDir(), "kh"), "example.com", []byte("not a key")); err == nil {
		t.Fatal("AppendKnownHost accepted garbage blob")
	}
}

func TestAppendKnownHostNormalizesPort22(t *testing.T) {
	key := testPublicKey(t)
	path := filepath.Join(t.TempDir(), "known_hosts")
	host := "example.com:22"

	if err := AppendKnownHost(path, host, key.Marshal()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// knownhosts.Normalize drops ":22", so the line header must be the bare host.
	line := knownhosts.Line([]string{host}, key) + "\n"
	if !strings.Contains(string(data), line) {
		t.Fatalf("line missing: %q", string(data))
	}
	header := strings.Fields(line)[0]
	if header != "example.com" {
		t.Fatalf("line header = %q, want bare hostname for port 22", header)
	}
}

func TestAppendKnownHostNoConfusingPrefixMatch(t *testing.T) {
	key := testPublicKey(t)
	path := filepath.Join(t.TempDir(), "known_hosts")
	host := "example.com:2222"
	line := knownhosts.Line([]string{host}, key) + "\n"

	// Write a prefix of the full line so exact-match dedup must not trigger.
	if err := os.WriteFile(path, []byte(line[:len(line)-4]), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AppendKnownHost(path, host, key.Marshal()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(string(data), line); count != 1 {
		t.Fatalf("full line appears %d times after append, want 1", count)
	}
}
