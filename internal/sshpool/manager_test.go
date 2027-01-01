package sshpool

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"sshell/internal/control"
)

const blockedSFTPRoot = "<block-sftp-subsystem>"

func TestManagerExecAndReconnect(t *testing.T) {
	address, stop := startTestSSHServer(t)
	defer stop()

	manager := NewManager()
	defer manager.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := manager.Connect(ctx, control.ConnectRequest{
		Name: "test", Target: "tester@" + address, Password: "unused", Insecure: true,
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code, err := manager.ExecStream(ctx, control.ExecRequest{Name: "test", Command: "ok"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("ExecStream(ok): %v", err)
	}
	if stdout.String() != "hello\n" || stderr.String() != "warning\n" || code != 0 {
		t.Fatalf("unexpected stream result: stdout=%q stderr=%q code=%d", stdout.String(), stderr.String(), code)
	}

	stdout.Reset()
	stderr.Reset()
	code, err = manager.ExecStream(ctx, control.ExecRequest{Name: "test", Command: "fail"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("ExecStream(fail): %v", err)
	}
	if stderr.String() != "failed\n" || code != 7 {
		t.Fatalf("unexpected failure result: stdout=%q stderr=%q code=%d", stdout.String(), stderr.String(), code)
	}

	stdout.Reset()
	stderr.Reset()
	code, err = manager.ExecStream(ctx, control.ExecRequest{
		Name: "test", Command: "slow", TimeoutSeconds: 1,
	}, &stdout, &stderr)
	var timeoutError *control.CommandTimeoutError
	if !errors.As(err, &timeoutError) {
		t.Fatalf("ExecStream(slow) error = %v, want CommandTimeoutError", err)
	}
	if timeoutError.Limit != time.Second {
		t.Fatalf("timeout limit = %s, want 1s", timeoutError.Limit)
	}
	if code != -1 {
		t.Fatalf("timeout exit code = %d, want -1 before CLI mapping", code)
	}
	if stdout.String() != "started\n" {
		t.Fatalf("timeout stdout = %q", stdout.String())
	}

	manager.mu.RLock()
	client := manager.connections["test"].client
	manager.mu.RUnlock()
	if err := client.Close(); err != nil {
		t.Fatalf("close client transport: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	code, err = manager.ExecStream(ctx, control.ExecRequest{Name: "test", Command: "ok"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("ExecStream after transport close: %v", err)
	}
	if stdout.String() != "hello\n" || code != 0 {
		t.Fatalf("unexpected result after reconnect: stdout=%q code=%d", stdout.String(), code)
	}
}

type blockedSessionCloser struct {
	release chan struct{}
}

func (s *blockedSessionCloser) Signal(ssh.Signal) error {
	<-s.release
	return nil
}

func (s *blockedSessionCloser) Close() error {
	return nil
}

func TestStopSessionHasHardDeadline(t *testing.T) {
	session := &blockedSessionCloser{release: make(chan struct{})}
	defer close(session.release)
	wait := make(chan error)
	forced := make(chan struct{}, 1)

	started := time.Now()
	stopSession(session, wait, func() {
		forced <- struct{}{}
	}, 20*time.Millisecond, 20*time.Millisecond)
	elapsed := time.Since(started)

	if elapsed > 250*time.Millisecond {
		t.Fatalf("stopSession took %s; cleanup deadline was not bounded", elapsed)
	}
	select {
	case <-forced:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("forceClose was not called")
	}
}

func TestManagerRestoreReconnectsOnFirstUse(t *testing.T) {
	address, stop := startTestSSHServer(t)
	defer stop()

	manager := NewManager()
	defer manager.Close()
	if err := manager.Restore(control.ConnectRequest{
		Name: "restored", Target: "tester@" + address, Password: "unused", Insecure: true,
	}); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	code, err := manager.ExecStream(ctx, control.ExecRequest{Name: "restored", Command: "ok"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("ExecStream restored connection: %v", err)
	}
	if stdout.String() != "hello\n" || code != 0 {
		t.Fatalf("unexpected restored result: stdout=%q code=%d", stdout.String(), code)
	}
}

func TestConnectionInfoDoesNotBlockDuringReconnect(t *testing.T) {
	conn := &connection{name: "busy", target: Target{User: "deploy", Address: "example.com:22"}}
	conn.mu.Lock()
	defer conn.mu.Unlock()

	started := time.Now()
	info := conn.info()
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Fatalf("info blocked for %s", elapsed)
	}
	if info.Name != "busy" || info.LastError != "connection attempt in progress" {
		t.Fatalf("info = %#v", info)
	}
}

func startTestSSHServer(t *testing.T) (string, func()) {
	return startTestSSHServerWithSFTP(t, "")
}

func startTestSSHServerWithSFTP(t *testing.T, sftpRoot string) (string, func()) {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostKey, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}

	config := &ssh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(hostKey)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var connections sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			go func() {
				defer connections.Done()
				serveTestSSHConnection(raw, config, sftpRoot)
			}()
		}
	}()

	stop := func() {
		_ = listener.Close()
		<-done
		connections.Wait()
	}
	return listener.Addr().String(), stop
}

func serveTestSSHConnection(raw net.Conn, config *ssh.ServerConfig, sftpRoot string) {
	server, channels, requests, err := ssh.NewServerConn(raw, config)
	if err != nil {
		_ = raw.Close()
		return
	}
	defer server.Close()
	go func() {
		for request := range requests {
			if request.WantReply {
				_ = request.Reply(false, nil)
			}
		}
	}()

	for newChannel := range channels {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(ssh.UnknownChannelType, "session required")
			continue
		}
		channel, requests, err := newChannel.Accept()
		if err != nil {
			continue
		}
		go serveTestSession(channel, requests, sftpRoot)
	}
}

func serveTestSession(channel ssh.Channel, requests <-chan *ssh.Request, sftpRoot string) {
	defer channel.Close()
	for request := range requests {
		if request.Type == "subsystem" && sftpRoot != "" {
			var payload struct {
				Subsystem string
			}
			if err := ssh.Unmarshal(request.Payload, &payload); err != nil ||
				payload.Subsystem != "sftp" {
				_ = request.Reply(false, nil)
				return
			}
			_ = request.Reply(true, nil)
			if sftpRoot == blockedSFTPRoot {
				_, _ = io.Copy(io.Discard, channel)
				return
			}
			server, err := sftp.NewServer(
				channel, sftp.WithServerWorkingDirectory(sftpRoot),
			)
			if err != nil {
				return
			}
			_ = server.Serve()
			_ = server.Close()
			return
		}
		if request.Type != "exec" {
			if request.WantReply {
				_ = request.Reply(false, nil)
			}
			continue
		}
		var payload struct {
			Command string
		}
		if err := ssh.Unmarshal(request.Payload, &payload); err != nil {
			_ = request.Reply(false, nil)
			return
		}
		_ = request.Reply(true, nil)

		status := uint32(0)
		switch payload.Command {
		case "ok":
			_, _ = io.WriteString(channel, "hello\n")
			_, _ = io.WriteString(channel.Stderr(), "warning\n")
		case "slow":
			_, _ = io.WriteString(channel, "started\n")
			for signalRequest := range requests {
				if signalRequest.Type == "signal" {
					if signalRequest.WantReply {
						_ = signalRequest.Reply(true, nil)
					}
					return
				}
			}
			return
		case "fail":
			_, _ = io.WriteString(channel.Stderr(), "failed\n")
			status = 7
		default:
			_, _ = fmt.Fprintf(channel.Stderr(), "unknown command: %s\n", payload.Command)
			status = 127
		}
		_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct {
			Status uint32
		}{Status: status}))
		return
	}
}

// TestManagerConnectReportsHostKeyIssueAndRecoversAfterAppend drives the full
// first-trust flow against a real in-process SSH server: with an empty
// known_hosts the dial fails with the structured unknown-host error, and after
// the CLI-side append of the presented key the same Connect succeeds with
// strict verification still in place.
func TestManagerConnectReportsHostKeyIssueAndRecoversAfterAppend(t *testing.T) {
	address, stop := startTestSSHServer(t)
	defer stop()

	manager := NewManager()
	defer manager.Close()

	knownHostsPath := filepath.Join(t.TempDir(), "known_hosts")
	req := control.ConnectRequest{
		Name: "trust", Target: "tester@" + address, Password: "unused", KnownHosts: knownHostsPath,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := manager.Connect(ctx, req)
	var hostKeyErr *control.HostKeyIssueError
	if !errors.As(err, &hostKeyErr) {
		t.Fatalf("Connect = %v, want *HostKeyIssueError", err)
	}
	if hostKeyErr.Issue.Status != control.HostKeyUnknown {
		t.Fatalf("status = %q, want unknown", hostKeyErr.Issue.Status)
	}
	if hostKeyErr.Issue.Host != address {
		t.Fatalf("host = %q, want %q", hostKeyErr.Issue.Host, address)
	}
	if len(hostKeyErr.Issue.Key) == 0 || hostKeyErr.Issue.Fingerprint == "" {
		t.Fatalf("issue carries no key material: %+v", hostKeyErr.Issue)
	}

	// Simulate the CLI accept-new step: write the presented key, then retry.
	if err := control.AppendKnownHost(knownHostsPath, hostKeyErr.Issue.Host, hostKeyErr.Issue.Key); err != nil {
		t.Fatalf("AppendKnownHost: %v", err)
	}
	if err := manager.Connect(ctx, req); err != nil {
		t.Fatalf("Connect after append = %v, want success", err)
	}
	info := manager.List()[0]
	if !info.Connected {
		t.Fatalf("connection not established: %+v", info)
	}
}

// TestManagerConnectRefusesMismatchedHostKey proves that a key change is never
// auto-accepted: when known_hosts holds a different key for the same host, the
// connect must fail with the mismatch status.
func TestManagerConnectRefusesMismatchedHostKey(t *testing.T) {
	address, stop := startTestSSHServer(t)
	defer stop()

	manager := NewManager()
	defer manager.Close()

	knownHostsPath := filepath.Join(t.TempDir(), "known_hosts")

	// Record a DIFFERENT key for the same host, as if a previous connect had
	// pinned an older key: the server's key now no longer matches.
	_, otherPrivateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherSigner, err := ssh.NewSignerFromKey(otherPrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := control.AppendKnownHost(knownHostsPath, address, otherSigner.PublicKey().Marshal()); err != nil {
		t.Fatal(err)
	}

	req := control.ConnectRequest{
		Name: "rigid", Target: "tester@" + address, Password: "unused", KnownHosts: knownHostsPath,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = manager.Connect(ctx, req)
	var hostKeyErr *control.HostKeyIssueError
	if !errors.As(err, &hostKeyErr) {
		t.Fatalf("Connect = %v, want *HostKeyIssueError", err)
	}
	if hostKeyErr.Issue.Status != control.HostKeyMismatch {
		t.Fatalf("status = %q, want mismatch", hostKeyErr.Issue.Status)
	}
}

// TestManagerReconnectUsesRefreshedKnownHosts proves an existing connection's
// automatic reconnect re-reads known_hosts instead of pinning the snapshot
// taken when the connection was created.
func TestManagerReconnectUsesRefreshedKnownHosts(t *testing.T) {
	address, stop := startTestSSHServer(t)
	defer stop()

	manager := NewManager()
	defer manager.Close()

	knownHostsPath := filepath.Join(t.TempDir(), "known_hosts")
	req := control.ConnectRequest{
		Name: "refresh", Target: "tester@" + address, Password: "unused", KnownHosts: knownHostsPath,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// First trust: record the server's real key, then connect.
	err := manager.Connect(ctx, req)
	var hostKeyErr *control.HostKeyIssueError
	if !errors.As(err, &hostKeyErr) {
		t.Fatalf("first Connect = %v, want *HostKeyIssueError", err)
	}
	if err := control.AppendKnownHost(knownHostsPath, hostKeyErr.Issue.Host, hostKeyErr.Issue.Key); err != nil {
		t.Fatal(err)
	}
	if err := manager.Connect(ctx, req); err != nil {
		t.Fatalf("Connect after trust = %v", err)
	}

	// Replace known_hosts with a different key for the same host, as an
	// external key rotation or ssh-keygen -R would.
	if err := os.Remove(knownHostsPath); err != nil {
		t.Fatal(err)
	}
	_, otherPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherSigner, err := ssh.NewSignerFromKey(otherPrivate)
	if err != nil {
		t.Fatal(err)
	}
	if err := control.AppendKnownHost(knownHostsPath, address, otherSigner.PublicKey().Marshal()); err != nil {
		t.Fatal(err)
	}

	// Break the live transport so the next command must reconnect through the
	// connection's existing ssh.ClientConfig.
	manager.mu.RLock()
	conn := manager.connections["refresh"]
	manager.mu.RUnlock()
	conn.mu.Lock()
	live := conn.client
	conn.mu.Unlock()
	if live == nil {
		t.Fatal("connection has no live transport")
	}
	if err := live.Close(); err != nil {
		t.Fatalf("close transport: %v", err)
	}

	var stdout, stderr bytes.Buffer
	_, execErr := manager.ExecStream(ctx, control.ExecRequest{Name: "refresh", Command: "ok"}, &stdout, &stderr)
	if !errors.As(execErr, &hostKeyErr) {
		t.Fatalf("ExecStream after known_hosts change = %v, want *HostKeyIssueError", execErr)
	}
	if hostKeyErr.Issue.Status != control.HostKeyMismatch {
		t.Fatalf("status = %q, want mismatch", hostKeyErr.Issue.Status)
	}

	// Restore the real key; the same connection must recover on reconnect.
	if err := os.Remove(knownHostsPath); err != nil {
		t.Fatal(err)
	}
	if err := control.AppendKnownHost(knownHostsPath, address, hostKeyErr.Issue.Key); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code, err := manager.ExecStream(ctx, control.ExecRequest{Name: "refresh", Command: "ok"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("ExecStream after restoring known_hosts: %v", err)
	}
	if code != 0 || stdout.String() != "hello\n" {
		t.Fatalf("ExecStream = code %d stdout %q", code, stdout.String())
	}
}

// startBlackholeSSHListener accepts TCP connections and holds them without
// speaking SSH, so a client dial stalls in the handshake until its deadline.
func startBlackholeSSHListener(t *testing.T) (string, <-chan net.Conn, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan net.Conn, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			select {
			case accepted <- conn:
			default:
				_ = conn.Close()
			}
		}
	}()
	stop := func() {
		_ = listener.Close()
		<-done
		close(accepted)
		for conn := range accepted {
			_ = conn.Close()
		}
	}
	return listener.Addr().String(), accepted, stop
}

// TestCloseAndDisconnectDoNotWaitForInProgressDial guards against close paths
// blocking on a reconnect handshake that an unresponsive server can stall for
// up to the dial timeout.
func TestCloseAndDisconnectDoNotWaitForInProgressDial(t *testing.T) {
	for _, action := range []string{"close", "disconnect"} {
		t.Run(action, func(t *testing.T) {
			address, accepted, stop := startBlackholeSSHListener(t)
			defer stop()

			manager := NewManager()
			defer manager.Close()
			if err := manager.Restore(control.ConnectRequest{
				Name: "slow", Target: "tester@" + address, Password: "unused", Insecure: true,
			}); err != nil {
				t.Fatalf("Restore: %v", err)
			}

			// Wait until the background reconnect reached the TCP accept, i.e.
			// it is inside the SSH handshake.
			var held net.Conn
			select {
			case held = <-accepted:
			case <-time.After(5 * time.Second):
				t.Fatal("reconnect dial never started")
			}
			defer held.Close()

			manager.mu.RLock()
			conn := manager.connections["slow"]
			manager.mu.RUnlock()
			if info := conn.info(); info.Connected || info.LastError != "connection attempt in progress" {
				t.Fatalf("info during dial = %+v, want in-progress error", info)
			}

			started := time.Now()
			switch action {
			case "close":
				manager.Close()
			case "disconnect":
				if err := manager.Disconnect("slow"); err != nil {
					t.Fatalf("Disconnect: %v", err)
				}
			}
			if elapsed := time.Since(started); elapsed > time.Second {
				t.Fatalf("%s took %s while a dial was in progress; it must not wait for the network", action, elapsed)
			}
		})
	}
}
