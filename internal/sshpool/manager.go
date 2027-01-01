package sshpool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"sshell/internal/control"
)

const (
	keepAliveInterval     = 20 * time.Second
	sessionShutdownGrace  = 250 * time.Millisecond
	transportShutdownWait = 250 * time.Millisecond
)

type sessionCloser interface {
	Signal(ssh.Signal) error
	Close() error
}

type commandOutput struct {
	dst     io.Writer
	stopped *atomic.Bool
}

func (w commandOutput) Write(payload []byte) (int, error) {
	if w.stopped.Load() {
		return len(payload), nil
	}
	return w.dst.Write(payload)
}

type Manager struct {
	mu              sync.RWMutex
	connections     map[string]*connection
	transferMu      sync.Mutex
	activeTransfers map[string]struct{}
}

type connection struct {
	mu          sync.Mutex
	dialMu      sync.Mutex
	name        string
	target      Target
	config      *ssh.ClientConfig
	authCloser  io.Closer
	client      *ssh.Client
	connectedAt time.Time
	lastUsedAt  time.Time
	lastError   string
	dialing     bool
	stop        chan struct{}
	closed      bool
	closeOnce   sync.Once
}

func NewManager() *Manager {
	return &Manager{
		connections: make(map[string]*connection), activeTransfers: make(map[string]struct{}),
	}
}

func (m *Manager) beginTransfer(key string) bool {
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	if _, exists := m.activeTransfers[key]; exists {
		return false
	}
	m.activeTransfers[key] = struct{}{}
	return true
}

func (m *Manager) endTransfer(key string) {
	m.transferMu.Lock()
	delete(m.activeTransfers, key)
	m.transferMu.Unlock()
}

func (m *Manager) Connect(ctx context.Context, req control.ConnectRequest) error {
	if err := validateName(req.Name); err != nil {
		return err
	}
	target, err := ParseTarget(req.Target, req.User)
	if err != nil {
		return err
	}
	config, authCloser, err := clientConfig(req, target)
	if err != nil {
		return err
	}
	client, err := dialSSH(ctx, target.Address, config)
	if err != nil {
		if authCloser != nil {
			_ = authCloser.Close()
		}
		return fmt.Errorf("connect to %s: %w", target.Address, err)
	}

	conn := &connection{
		name:        req.Name,
		target:      target,
		config:      config,
		authCloser:  authCloser,
		client:      client,
		connectedAt: time.Now(),
		stop:        make(chan struct{}),
	}

	m.mu.Lock()
	old := m.connections[req.Name]
	m.connections[req.Name] = conn
	m.mu.Unlock()
	if old != nil {
		old.close()
	}
	go conn.keepAlive()
	return nil
}

// Restore registers a saved connection without delaying daemon startup on a
// network dial. The connection is re-established immediately in the
// background and synchronously on first use if that attempt is still pending.
func (m *Manager) Restore(req control.ConnectRequest) error {
	if err := validateName(req.Name); err != nil {
		return err
	}
	target, err := ParseTarget(req.Target, req.User)
	if err != nil {
		return err
	}
	config, authCloser, err := clientConfig(req, target)
	if err != nil {
		return err
	}
	conn := &connection{
		name: req.Name, target: target, config: config, authCloser: authCloser,
		stop: make(chan struct{}),
	}

	m.mu.Lock()
	if m.connections[req.Name] != nil {
		m.mu.Unlock()
		conn.close()
		return nil
	}
	m.connections[req.Name] = conn
	m.mu.Unlock()

	go conn.keepAlive()
	go conn.keepAliveOnce()
	return nil
}

func (m *Manager) ExecStream(
	ctx context.Context,
	req control.ExecRequest,
	stdout io.Writer,
	stderr io.Writer,
) (int, error) {
	if req.Command == "" {
		return -1, errors.New("command is required")
	}
	if req.TimeoutSeconds < 0 || req.TimeoutSeconds > 86400 {
		return -1, errors.New("timeout must be between 0 and 86400 seconds")
	}

	m.mu.RLock()
	conn := m.connections[req.Name]
	m.mu.RUnlock()
	if conn == nil {
		return -1, fmt.Errorf("connection %q does not exist", req.Name)
	}
	return conn.execStream(ctx, req.Command, time.Duration(req.TimeoutSeconds)*time.Second, stdout, stderr)
}

func (m *Manager) Disconnect(name string) error {
	m.mu.Lock()
	conn := m.connections[name]
	if conn != nil {
		delete(m.connections, name)
	}
	m.mu.Unlock()
	if conn == nil {
		return fmt.Errorf("connection %q does not exist", name)
	}
	conn.close()
	return nil
}

func (m *Manager) List() []control.ConnectionInfo {
	m.mu.RLock()
	connections := make([]*connection, 0, len(m.connections))
	for _, conn := range m.connections {
		connections = append(connections, conn)
	}
	m.mu.RUnlock()

	result := make([]control.ConnectionInfo, 0, len(connections))
	for _, conn := range connections {
		result = append(result, conn.info())
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

func (m *Manager) Close() {
	m.mu.Lock()
	connections := m.connections
	m.connections = make(map[string]*connection)
	m.mu.Unlock()
	for _, conn := range connections {
		conn.close()
	}
}

func (c *connection) execStream(
	ctx context.Context,
	command string,
	timeout time.Duration,
	stdout io.Writer,
	stderr io.Writer,
) (int, error) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	client, err := c.ensureClient(ctx)
	if err != nil {
		return -1, err
	}
	session, err := client.NewSession()
	if err != nil {
		c.markDead(client, err)
		client, err = c.ensureClient(ctx)
		if err != nil {
			return -1, err
		}
		session, err = client.NewSession()
		if err != nil {
			c.markDead(client, err)
			return -1, fmt.Errorf("open SSH session: %w", err)
		}
	}
	closeSessionOnReturn := true
	defer func() {
		if closeSessionOnReturn {
			_ = session.Close()
		}
	}()

	var outputStopped atomic.Bool
	session.Stdout = commandOutput{dst: stdout, stopped: &outputStopped}
	session.Stderr = commandOutput{dst: stderr, stopped: &outputStopped}
	if err := session.Start(command); err != nil {
		return -1, fmt.Errorf("start remote command: %w", err)
	}
	runCtx := ctx
	cancel := func() {}
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()

	c.mu.Lock()
	c.lastUsedAt = time.Now()
	c.mu.Unlock()

	wait := make(chan error, 1)
	go func() { wait <- session.Wait() }()

	var waitErr error
	select {
	case waitErr = <-wait:
	case <-runCtx.Done():
		// Session.Signal, Session.Close, and Session.Wait all depend on the
		// remote peer continuing to service the SSH transport. Run cleanup in
		// the background and abandon the transport after a short grace period
		// so an unresponsive peer cannot defeat the command deadline.
		outputStopped.Store(true)
		closeSessionOnReturn = false
		stopSession(session, wait, func() {
			c.abandonClient(client, runCtx.Err())
		}, sessionShutdownGrace, transportShutdownWait)
		if timeout > 0 && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return -1, &control.CommandTimeoutError{Limit: timeout}
		}
		return -1, runCtx.Err()
	}

	if waitErr == nil {
		return 0, nil
	}
	var exitErr *ssh.ExitError
	if errors.As(waitErr, &exitErr) {
		return exitErr.ExitStatus(), nil
	}
	return -1, fmt.Errorf("wait for remote command: %w", waitErr)
}

func stopSession(
	session sessionCloser,
	wait <-chan error,
	forceClose func(),
	sessionGrace time.Duration,
	transportGrace time.Duration,
) {
	go func() {
		_ = session.Signal(ssh.SIGKILL)
		_ = session.Close()
	}()

	timer := time.NewTimer(sessionGrace)
	defer timer.Stop()
	select {
	case <-wait:
		return
	case <-timer.C:
	}

	// forceClose may need a connection mutex currently held by a reconnect.
	// Do not let that coordination extend the caller-visible command timeout.
	go forceClose()
	timer.Reset(transportGrace)
	select {
	case <-wait:
	case <-timer.C:
	}
}

// ensureClient returns the live SSH transport, dialing one if needed. Dials are
// serialized by dialMu but never run under mu: closing or disconnecting a
// connection must not wait for an unresponsive server's handshake (bounded only
// by the dial timeout) to finish. A dial that completes after close discards
// its transport instead of installing it.
func (c *connection) ensureClient(ctx context.Context) (*ssh.Client, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("connection is closed")
	}
	if c.client != nil {
		client := c.client
		c.mu.Unlock()
		return client, nil
	}
	c.mu.Unlock()

	c.dialMu.Lock()
	defer c.dialMu.Unlock()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("connection is closed")
	}
	if c.client != nil {
		client := c.client
		c.mu.Unlock()
		return client, nil
	}
	c.dialing = true
	c.mu.Unlock()

	if err := ctx.Err(); err != nil {
		c.mu.Lock()
		c.dialing = false
		c.mu.Unlock()
		return nil, fmt.Errorf("reconnect to %s: %w", c.target.Address, err)
	}

	client, err := dialSSH(ctx, c.target.Address, c.config)
	c.mu.Lock()
	c.dialing = false
	if err != nil {
		closed := c.closed
		if !closed {
			c.lastError = err.Error()
		}
		c.mu.Unlock()
		if closed {
			return nil, errors.New("connection is closed")
		}
		return nil, fmt.Errorf("reconnect to %s: %w", c.target.Address, err)
	}
	if c.closed {
		c.mu.Unlock()
		_ = client.Close()
		return nil, errors.New("connection is closed")
	}
	c.client = client
	c.connectedAt = time.Now()
	c.lastError = ""
	c.mu.Unlock()
	return client, nil
}

func (c *connection) keepAlive() {
	ticker := time.NewTicker(keepAliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			c.keepAliveOnce()
		case <-c.stop:
			return
		}
	}
}

func (c *connection) keepAliveOnce() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := c.ensureClient(ctx)
	if err != nil {
		return
	}

	done := make(chan error, 1)
	go func() {
		_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			c.markDead(client, err)
		}
	case <-ctx.Done():
		c.markDead(client, ctx.Err())
	}
}

func (c *connection) markDead(client *ssh.Client, cause error) {
	c.mu.Lock()
	if c.client != client {
		c.mu.Unlock()
		return
	}
	c.client = nil
	c.lastError = cause.Error()
	c.mu.Unlock()
	_ = client.Close()
}

func (c *connection) abandonClient(client *ssh.Client, cause error) {
	// Close the transport immediately even if another goroutine currently owns
	// the connection mutex for a reconnect.
	go func() { _ = client.Close() }()
	c.mu.Lock()
	if c.client != client {
		c.mu.Unlock()
		return
	}
	c.client = nil
	c.lastError = cause.Error()
	c.mu.Unlock()
}

func (c *connection) info() control.ConnectionInfo {
	info := control.ConnectionInfo{
		Name:   c.name,
		Target: c.target.Address,
		User:   c.target.User,
	}
	if !c.mu.TryLock() {
		info.LastError = "connection attempt in progress"
		return info
	}
	defer c.mu.Unlock()
	info.Connected = c.client != nil
	info.ConnectedAt = c.connectedAt
	info.LastUsedAt = c.lastUsedAt
	if c.dialing {
		info.LastError = "connection attempt in progress"
		return info
	}
	info.LastError = c.lastError
	return info
}

func (c *connection) close() {
	c.closeOnce.Do(func() {
		close(c.stop)
		c.mu.Lock()
		c.closed = true
		client := c.client
		c.client = nil
		authCloser := c.authCloser
		c.authCloser = nil
		c.mu.Unlock()
		if client != nil {
			_ = client.Close()
		}
		if authCloser != nil {
			_ = authCloser.Close()
		}
	})
}

func dialSSH(ctx context.Context, address string, config *ssh.ClientConfig) (*ssh.Client, error) {
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(config.Timeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	if err := raw.SetDeadline(deadline); err != nil {
		_ = raw.Close()
		return nil, err
	}
	clientConn, channels, requests, err := ssh.NewClientConn(raw, address, config)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	_ = raw.SetDeadline(time.Time{})
	return ssh.NewClient(clientConn, channels, requests), nil
}

func validateName(name string) error {
	if name == "" || len(name) > 64 {
		return errors.New("connection name must contain 1 to 64 characters")
	}
	for _, char := range name {
		valid := char >= 'a' && char <= 'z' ||
			char >= 'A' && char <= 'Z' ||
			char >= '0' && char <= '9' ||
			char == '.' || char == '_' || char == '-'
		if !valid {
			return errors.New("connection name may contain only letters, digits, dot, underscore, and dash")
		}
	}
	return nil
}
