package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"sshell/internal/control"
	"sshell/internal/filelock"
)

const daemonStartupTimeout = 8 * time.Second

func ExistingClient(ctx context.Context, statePath string) (*control.Client, error) {
	state, err := control.ReadState(statePath)
	if err != nil {
		return nil, err
	}
	client := control.NewClient(state)
	healthCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if err := client.Health(healthCtx); err != nil {
		return nil, err
	}
	return client, nil
}

func EnsureClient(ctx context.Context, statePath string) (*control.Client, error) {
	if client, err := ExistingClient(ctx, statePath); err == nil {
		return client, nil
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		return nil, fmt.Errorf("create daemon directory: %w", err)
	}

	startupCtx, cancel := context.WithTimeout(ctx, daemonStartupTimeout)
	defer cancel()
	startupLock, err := acquireFileLock(startupCtx, statePath+".startup.lock")
	if err != nil {
		return nil, fmt.Errorf("lock daemon startup: %w", err)
	}
	defer startupLock.Close()

	if client, err := ExistingClient(startupCtx, statePath); err == nil {
		return client, nil
	}

	var lastErr error
	for {
		client, err := ExistingClient(startupCtx, statePath)
		if err == nil {
			return client, nil
		}
		lastErr = err

		daemonLock, acquired, err := filelock.Try(statePath + ".lock")
		if err != nil {
			return nil, fmt.Errorf("inspect daemon lock: %w", err)
		}
		if acquired {
			_ = daemonLock.Close()
			break
		}
		if err := waitForRetry(startupCtx, 50*time.Millisecond); err != nil {
			return nil, daemonStartupError(startupCtx, lastErr)
		}
	}

	if err := os.Remove(statePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove stale daemon state: %w", err)
	}
	if err := startDaemon(statePath); err != nil {
		return nil, err
	}
	return waitForClient(startupCtx, statePath, lastErr)
}

func startDaemon(statePath string) error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find sshell executable: %w", err)
	}
	logFile, err := os.OpenFile(
		filepath.Join(filepath.Dir(statePath), "daemon.log"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY,
		0o600,
	)
	if err != nil {
		return fmt.Errorf("open daemon log: %w", err)
	}

	command := exec.Command(executable, "daemon", "--state", statePath)
	command.Stdin = nil
	command.Stdout = logFile
	command.Stderr = logFile
	configureDetached(command)
	if err := command.Start(); err != nil {
		_ = logFile.Close()
		return fmt.Errorf("start daemon: %w", err)
	}
	_ = logFile.Close()
	_ = command.Process.Release()
	return nil
}

func waitForClient(ctx context.Context, statePath string, lastErr error) (*control.Client, error) {
	for {
		client, err := ExistingClient(ctx, statePath)
		if err == nil {
			return client, nil
		}
		lastErr = err
		if err := waitForRetry(ctx, 50*time.Millisecond); err != nil {
			return nil, daemonStartupError(ctx, lastErr)
		}
	}
}

func acquireFileLock(ctx context.Context, path string) (io.Closer, error) {
	for {
		lock, acquired, err := filelock.Try(path)
		if err != nil {
			return nil, err
		}
		if acquired {
			return lock, nil
		}
		if err := waitForRetry(ctx, 50*time.Millisecond); err != nil {
			return nil, err
		}
	}
}

func waitForRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func daemonStartupError(ctx context.Context, lastErr error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	if lastErr == nil {
		lastErr = ctx.Err()
	}
	return fmt.Errorf("daemon did not become ready: %w", lastErr)
}
