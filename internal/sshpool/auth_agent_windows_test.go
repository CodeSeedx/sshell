//go:build windows

package sshpool

import (
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsAgentPipeDefaultAndOverride(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	if got := windowsAgentPipe(); got != windowsOpenSSHAgentPipe {
		t.Fatalf("windowsAgentPipe() = %q, want %q", got, windowsOpenSSHAgentPipe)
	}
	t.Setenv("SSH_AUTH_SOCK", `\\.\pipe\custom-agent`)
	if got := windowsAgentPipe(); got != `\\.\pipe\custom-agent` {
		t.Fatalf("windowsAgentPipe() override = %q", got)
	}
}

func TestDialWindowsAgentPipe(t *testing.T) {
	pipe := fmt.Sprintf(`\\.\pipe\sshell-agent-test-%d-%d`, os.Getpid(), time.Now().UnixNano())
	name, err := windows.UTF16PtrFromString(pipe)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateNamedPipe(
		name,
		windows.PIPE_ACCESS_DUPLEX,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT,
		1,
		4096,
		4096,
		0,
		nil,
	)
	if err != nil {
		t.Fatalf("CreateNamedPipe: %v", err)
	}
	defer windows.CloseHandle(handle)

	connected := make(chan error, 1)
	go func() {
		err := windows.ConnectNamedPipe(handle, nil)
		if errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
			err = nil
		}
		connected <- err
	}()

	t.Setenv("SSH_AUTH_SOCK", pipe)
	conn, err := dialAgent(time.Second)
	if err != nil {
		t.Fatalf("dialAgent: %v", err)
	}
	defer conn.Close()
	select {
	case err := <-connected:
		if err != nil {
			t.Fatalf("ConnectNamedPipe: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("named pipe server was not connected")
	}

	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write client pipe: %v", err)
	}
	request := make([]byte, 4)
	var read uint32
	if err := windows.ReadFile(handle, request, &read, nil); err != nil {
		t.Fatalf("read server pipe: %v", err)
	}
	if read != 4 || string(request) != "ping" {
		t.Fatalf("server read %q (%d bytes), want ping", request, read)
	}

	var written uint32
	if err := windows.WriteFile(handle, []byte("pong"), &written, nil); err != nil {
		t.Fatalf("write server pipe: %v", err)
	}
	response := make([]byte, 4)
	if _, err := io.ReadFull(conn, response); err != nil {
		t.Fatalf("read client pipe: %v", err)
	}
	if string(response) != "pong" {
		t.Fatalf("client read %q, want pong", response)
	}
}
