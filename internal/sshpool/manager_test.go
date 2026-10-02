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
