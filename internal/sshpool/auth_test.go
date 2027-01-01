package sshpool

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"sshell/internal/control"
)

func testHostKey(t *testing.T) ssh.PublicKey {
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

func testRemoteAddr() (string, net.Addr) {
	return "127.0.0.1:2222", &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 2222}
}

func invokeCallback(t *testing.T, req control.ConnectRequest, addr string, remote net.Addr, key ssh.PublicKey) error {
	t.Helper()
	callback, err := hostKeyCallback(req)
	if err != nil {
		t.Fatalf("hostKeyCallback: %v", err)
	}
	return callback(addr, remote, key)
}

func wantHostKeyIssue(t *testing.T, err error, status control.HostKeyStatus, knownHosts string) *control.HostKeyIssueError {
	t.Helper()
	var hostKeyErr *control.HostKeyIssueError
	if !errors.As(err, &hostKeyErr) {
		t.Fatalf("error = %v, want *HostKeyIssueError", err)
	}
	issue := hostKeyErr.Issue
	if issue.Status != status {
		t.Fatalf("status = %q, want %q", issue.Status, status)
	}
	if issue.KnownHosts != knownHosts {
		t.Fatalf("known_hosts = %q, want %q", issue.KnownHosts, knownHosts)
	}
	return hostKeyErr
}

func TestHostKeyCallbackUnknownHost(t *testing.T) {
	key := testHostKey(t)
	knownHostsPath := filepath.Join(t.TempDir(), "known_hosts")
	addr, remote := testRemoteAddr()

	err := invokeCallback(t, control.ConnectRequest{KnownHosts: knownHostsPath}, addr, remote, key)
	hostKeyErr := wantHostKeyIssue(t, err, control.HostKeyUnknown, knownHostsPath)
	issue := hostKeyErr.Issue
	if issue.Host != addr {
		t.Fatalf("host = %q, want %q", issue.Host, addr)
	}
	if issue.Fingerprint != ssh.FingerprintSHA256(key) {
		t.Fatalf("fingerprint = %q, want %q", issue.Fingerprint, ssh.FingerprintSHA256(key))
	}
	if issue.KeyType != key.Type() {
		t.Fatalf("key_type = %q, want %q", issue.KeyType, key.Type())
	}
	if !strings.HasPrefix(issue.Fingerprint, "SHA256:") {
		t.Fatalf("fingerprint %q does not start with SHA256:", issue.Fingerprint)
	}

	// A missing known_hosts file must not break the flow: it is created as an
	// empty database so the first-trust path triggers.
	if _, statErr := os.Stat(knownHostsPath); statErr != nil {
		t.Fatalf("known_hosts was not created: %v", statErr)
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(knownHostsPath)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("known_hosts mode = %v, want 0600", info.Mode().Perm())
		}
	}
}

func TestHostKeyCallbackKnownHostPasses(t *testing.T) {
	key := testHostKey(t)
	knownHostsPath := filepath.Join(t.TempDir(), "known_hosts")
	addr, remote := testRemoteAddr()
	if err := os.WriteFile(knownHostsPath, []byte(knownhosts.Line([]string{addr}, key)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := invokeCallback(t, control.ConnectRequest{KnownHosts: knownHostsPath}, addr, remote, key); err != nil {
		t.Fatalf("callback = %v, want nil", err)
	}
}

func TestHostKeyCallbackMismatch(t *testing.T) {
	storedKey := testHostKey(t)
	presentedKey := testHostKey(t)
	knownHostsPath := filepath.Join(t.TempDir(), "known_hosts")
	addr, remote := testRemoteAddr()
	if err := os.WriteFile(knownHostsPath, []byte(knownhosts.Line([]string{addr}, storedKey)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := invokeCallback(t, control.ConnectRequest{KnownHosts: knownHostsPath}, addr, remote, presentedKey)
	hostKeyErr := wantHostKeyIssue(t, err, control.HostKeyMismatch, knownHostsPath)
	if hostKeyErr.Issue.Fingerprint != ssh.FingerprintSHA256(presentedKey) {
		t.Fatalf("fingerprint carries the presented key, got %q", hostKeyErr.Issue.Fingerprint)
	}
}

func TestHostKeyCallbackRevoked(t *testing.T) {
	key := testHostKey(t)
	knownHostsPath := filepath.Join(t.TempDir(), "known_hosts")
	addr, remote := testRemoteAddr()
	line := "@revoked " + knownhosts.Line([]string{addr}, key) + "\n"
	if err := os.WriteFile(knownHostsPath, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}

	err := invokeCallback(t, control.ConnectRequest{KnownHosts: knownHostsPath}, addr, remote, key)
	wantHostKeyIssue(t, err, control.HostKeyRevoked, knownHostsPath)
}

func TestHostKeyCallbackInsecureSkipsVerification(t *testing.T) {
	key := testHostKey(t)
	addr, remote := testRemoteAddr()
	if err := invokeCallback(t, control.ConnectRequest{Insecure: true}, addr, remote, key); err != nil {
		t.Fatalf("insecure callback = %v, want nil", err)
	}
}

func TestHostKeyCallbackExpandHome(t *testing.T) {
	key := testHostKey(t)
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	addr, remote := testRemoteAddr()

	req := control.ConnectRequest{KnownHosts: "~/kh/.known_hosts"}
	err := invokeCallback(t, req, addr, remote, key)
	if err == nil {
		t.Fatal("callback succeeded, want unknown-host error")
	}
	expected := filepath.Join(home, "kh", ".known_hosts")
	var hostKeyErr *control.HostKeyIssueError
	if !errors.As(err, &hostKeyErr) {
		t.Fatalf("error = %v, want *HostKeyIssueError", err)
	}
	if hostKeyErr.Issue.KnownHosts != expected {
		t.Fatalf("known_hosts = %q, want %q", hostKeyErr.Issue.KnownHosts, expected)
	}
	if _, statErr := os.Stat(expected); statErr != nil {
		t.Fatalf("~/.ssh expansion failed: %v", statErr)
	}
}

// TestHostKeyCallbackReloadsKnownHosts proves a callback built once for a
// connection observes later external edits to known_hosts: rotation, @revoked,
// and deletion. This is what makes automatic reconnects honor current policy.
func TestHostKeyCallbackReloadsKnownHosts(t *testing.T) {
	keyA := testHostKey(t)
	keyB := testHostKey(t)
	knownHostsPath := filepath.Join(t.TempDir(), "known_hosts")
	addr, remote := testRemoteAddr()
	if err := os.WriteFile(knownHostsPath, []byte(knownhosts.Line([]string{addr}, keyA)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	callback, err := hostKeyCallback(control.ConnectRequest{KnownHosts: knownHostsPath})
	if err != nil {
		t.Fatalf("hostKeyCallback: %v", err)
	}
	if err := callback(addr, remote, keyA); err != nil {
		t.Fatalf("callback(keyA) = %v, want nil", err)
	}

	// Rotate the recorded key; the SAME callback must pick up the new file.
	if err := os.WriteFile(knownHostsPath, []byte(knownhosts.Line([]string{addr}, keyB)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantHostKeyIssue(t, callback(addr, remote, keyA), control.HostKeyMismatch, knownHostsPath)
	if err := callback(addr, remote, keyB); err != nil {
		t.Fatalf("callback(keyB) after rotation = %v, want nil", err)
	}

	// A revocation written externally must apply to the same callback too.
	revoked := "@revoked " + knownhosts.Line([]string{addr}, keyB) + "\n"
	if err := os.WriteFile(knownHostsPath, []byte(revoked), 0o600); err != nil {
		t.Fatal(err)
	}
	wantHostKeyIssue(t, callback(addr, remote, keyB), control.HostKeyRevoked, knownHostsPath)

	// A deleted known_hosts is recreated as an empty database: unknown host,
	// not a hard load failure, so first-trust can run again.
	if err := os.Remove(knownHostsPath); err != nil {
		t.Fatal(err)
	}
	wantHostKeyIssue(t, callback(addr, remote, keyB), control.HostKeyUnknown, knownHostsPath)
	if _, statErr := os.Stat(knownHostsPath); statErr != nil {
		t.Fatalf("known_hosts was not recreated: %v", statErr)
	}
}
