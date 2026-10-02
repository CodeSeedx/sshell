//go:build windows

package sshpool

import (
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

const windowsOpenSSHAgentPipe = `\\.\pipe\openssh-ssh-agent`

func windowsAgentPipe() string {
	if socket := os.Getenv("SSH_AUTH_SOCK"); socket != "" {
		return socket
	}
	return windowsOpenSSHAgentPipe
}

func dialAgent(timeout time.Duration) (io.ReadWriteCloser, error) {
	pipe := windowsAgentPipe()
	name, err := windows.UTF16PtrFromString(pipe)
	if err != nil {
		return nil, fmt.Errorf("invalid SSH agent pipe %q: %w", pipe, err)
	}

	deadline := time.Now().Add(timeout)
	for {
		handle, err := windows.CreateFile(
			name,
			windows.GENERIC_READ|windows.GENERIC_WRITE,
			0,
			nil,
			windows.OPEN_EXISTING,
			windows.FILE_FLAG_OVERLAPPED,
			0,
		)
		if err == nil {
			file := os.NewFile(uintptr(handle), pipe)
			if file == nil {
				_ = windows.CloseHandle(handle)
				return nil, errors.New("create SSH agent pipe file")
			}
			return file, nil
		}
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) || timeout <= 0 || !time.Now().Before(deadline) {
			return nil, fmt.Errorf("connect to SSH agent pipe %s: %w", pipe, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
