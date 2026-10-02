//go:build !windows

package sshpool

import (
	"errors"
	"io"
	"net"
	"os"
	"time"
)

func dialAgent(timeout time.Duration) (io.ReadWriteCloser, error) {
	socket := os.Getenv("SSH_AUTH_SOCK")
	if socket == "" {
		return nil, errors.New("SSH_AUTH_SOCK is not set")
	}
	return net.DialTimeout("unix", socket, timeout)
}
