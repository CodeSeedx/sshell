package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"sshell/internal/control"
)

const (
	defaultOutputLimit int64 = 64 << 20
	maxRetainedJobs          = 256
)

type Runner interface {
	ExecStream(context.Context, control.ExecRequest, io.Writer, io.Writer) (int, error)
}

type Manager struct {
	mu          sync.RWMutex
	jobs        map[string]*job
	runner      Runner
	directory   string
	outputLimit int64
	wait        sync.WaitGroup
	closeOnce   sync.Once
	closed      bool
}

type job struct {
	mu              sync.Mutex
	id              string
	connectionName  string
	command         string
	timeoutSeconds  int
	status          control.JobStatus
	startedAt       time.Time
	finishedAt      time.Time
	exitCode        int
	hasExitCode     bool
	err             string
	outputBytes     int64
	outputTruncated bool
	done            bool
	cancelRequested bool
	cancel          context.CancelFunc
	notify          chan struct{}
	path            string
}

func New(parentDirectory string, runner Runner) (*Manager, error) {
	directory, err := os.MkdirTemp(parentDirectory, ".jobs-")
	if err != nil {
		return nil, fmt.Errorf("create job spool directory: %w", err)
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		_ = os.RemoveAll(directory)
		return nil, fmt.Errorf("protect job spool directory: %w", err)
	}
	return &Manager{
		jobs: make(map[string]*job), runner: runner, directory: directory,
		outputLimit: defaultOutputLimit,
	}, nil
}

func (m *Manager) Start(req control.ExecRequest) (control.JobInfo, error) {
	if req.Name == "" || req.Command == "" {
		return control.JobInfo{}, errors.New("connection name and command are required")
	}
	if req.TimeoutSeconds < 0 || req.TimeoutSeconds > 86400 {
		return control.JobInfo{}, errors.New("timeout must be between 0 and 86400 seconds")
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return control.JobInfo{}, errors.New("job manager is closed")
	}
	m.pruneLocked()
	if len(m.jobs) >= maxRetainedJobs {
		m.mu.Unlock()
		return control.JobInfo{}, fmt.Errorf("too many running jobs (maximum %d)", maxRetainedJobs)
	}
	id, err := m.newIDLocked()
	if err != nil {
		m.mu.Unlock()
		return control.JobInfo{}, err
	}
	path := filepath.Join(m.directory, id+".stream")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		m.mu.Unlock()
		return control.JobInfo{}, fmt.Errorf("create job output: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := &job{
		id: id, connectionName: req.Name, command: req.Command,
		timeoutSeconds: req.TimeoutSeconds, status: control.JobRunning,
		startedAt: time.Now(), cancel: cancel, notify: make(chan struct{}), path: path,
	}
	m.jobs[id] = job
	m.wait.Add(1)
	m.mu.Unlock()

	go m.run(ctx, job, req, file)
	return job.info(), nil
}

func (m *Manager) List() []control.JobInfo {
	m.mu.RLock()
	jobs := make([]*job, 0, len(m.jobs))
	for _, job := range m.jobs {
		jobs = append(jobs, job)
	}
	m.mu.RUnlock()
	result := make([]control.JobInfo, 0, len(jobs))
	for _, job := range jobs {
		result = append(result, job.info())
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].StartedAt.After(result[j].StartedAt)
	})
	return result
}

func (m *Manager) Info(id string) (control.JobInfo, bool) {
	m.mu.RLock()
	job := m.jobs[id]
	m.mu.RUnlock()
	if job == nil {
		return control.JobInfo{}, false
	}
	return job.info(), true
}

func (m *Manager) Cancel(id string) (control.JobInfo, error) {
	m.mu.RLock()
	job := m.jobs[id]
	m.mu.RUnlock()
	if job == nil {
		return control.JobInfo{}, fmt.Errorf("job %q does not exist", id)
	}
	job.mu.Lock()
	if !job.done {
		job.cancelRequested = true
		job.cancel()
	}
	job.mu.Unlock()
	return job.info(), nil
}

func (m *Manager) Attach(ctx context.Context, id string, destination io.Writer, flush func()) error {
	m.mu.RLock()
	job := m.jobs[id]
	m.mu.RUnlock()
	if job == nil {
		return fmt.Errorf("job %q does not exist", id)
	}
	file, err := os.Open(job.path)
	if err != nil {
		return fmt.Errorf("open job output: %w", err)
	}
	defer file.Close()

	buffer := make([]byte, 32<<10)
	for {
		read, readErr := file.Read(buffer)
		if read > 0 {
			if err := writeAll(destination, buffer[:read]); err != nil {
				return err
			}
			if flush != nil {
				flush()
			}
		}
		if readErr == nil {
			continue
		}
		if !errors.Is(readErr, io.EOF) {
			return fmt.Errorf("read job output: %w", readErr)
		}

		job.mu.Lock()
		done := job.done
		notify := job.notify
		job.mu.Unlock()
		if done {
			return nil
		}

		// Retry once after capturing notify. This avoids missing a write that
		// landed between the first EOF and obtaining the notification channel.
		read, readErr = file.Read(buffer)
		if read > 0 {
			if err := writeAll(destination, buffer[:read]); err != nil {
				return err
			}
			if flush != nil {
				flush()
			}
			continue
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return fmt.Errorf("read job output: %w", readErr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-notify:
		}
	}
}

func (m *Manager) Close() {
	m.closeOnce.Do(func() {
		m.mu.Lock()
		m.closed = true
		jobs := make([]*job, 0, len(m.jobs))
		for _, job := range m.jobs {
			jobs = append(jobs, job)
		}
		m.mu.Unlock()
		for _, job := range jobs {
			job.mu.Lock()
			if !job.done {
				job.cancelRequested = true
				job.cancel()
			}
			job.mu.Unlock()
		}
		m.wait.Wait()
		_ = os.RemoveAll(m.directory)
	})
}

func (m *Manager) run(
	ctx context.Context,
	job *job,
	req control.ExecRequest,
	file *os.File,
) {
	defer m.wait.Done()
	notifying := &notifyingWriter{file: file, job: job}
	encoder := control.NewStreamEncoder(notifying, nil)
	output := &limitedOutput{
		remaining: m.outputLimit, stdout: encoder.Stdout(), stderr: encoder.Stderr(), job: job,
	}
	exitCode, runErr := m.runner.ExecStream(ctx, req, output.writer(false), output.writer(true))

	job.mu.Lock()
	cancelRequested := job.cancelRequested
	job.mu.Unlock()
	status := control.JobExited
	var timeoutError *control.CommandTimeoutError
	switch {
	case errors.As(runErr, &timeoutError):
		status = control.JobTimedOut
	case errors.Is(runErr, context.Canceled) || (cancelRequested && runErr != nil):
		status = control.JobCanceled
	case runErr != nil:
		status = control.JobFailed
	}

	job.mu.Lock()
	job.status = status
	job.finishedAt = time.Now()
	if runErr != nil {
		job.err = runErr.Error()
	}
	if runErr == nil {
		job.exitCode = exitCode
		job.hasExitCode = true
	}
	job.mu.Unlock()

	var terminalErr error
	switch status {
	case control.JobTimedOut:
		terminalErr = encoder.Timeout(timeoutError.Limit)
	case control.JobCanceled:
		terminalErr = encoder.Canceled()
	case control.JobFailed:
		terminalErr = encoder.Error(runErr)
	default:
		terminalErr = encoder.Exit(exitCode)
	}
	if terminalErr == nil {
		terminalErr = file.Sync()
	}
	closeErr := file.Close()
	if terminalErr == nil {
		terminalErr = closeErr
	}

	job.mu.Lock()
	if terminalErr != nil {
		job.status = control.JobFailed
		job.err = fmt.Sprintf("write job output: %v", terminalErr)
	}
	job.done = true
	job.signalLocked()
	job.mu.Unlock()
}

func (m *Manager) pruneLocked() {
	for len(m.jobs) >= maxRetainedJobs {
		var oldest *job
		for _, candidate := range m.jobs {
			candidate.mu.Lock()
			done := candidate.done
			finishedAt := candidate.finishedAt
			candidate.mu.Unlock()
			if done && (oldest == nil || finishedAt.Before(oldest.finishedAt)) {
				oldest = candidate
			}
		}
		if oldest == nil {
			return
		}
		delete(m.jobs, oldest.id)
		_ = os.Remove(oldest.path)
	}
}

func (m *Manager) newIDLocked() (string, error) {
	for range 10 {
		data := make([]byte, 8)
		if _, err := rand.Read(data); err != nil {
			return "", fmt.Errorf("generate job ID: %w", err)
		}
		id := hex.EncodeToString(data)
		if m.jobs[id] == nil {
			return id, nil
		}
	}
	return "", errors.New("could not generate a unique job ID")
}

func (j *job) info() control.JobInfo {
	j.mu.Lock()
	defer j.mu.Unlock()
	info := control.JobInfo{
		ID: j.id, ConnectionName: j.connectionName, Command: j.command,
		Status: j.status, TimeoutSeconds: j.timeoutSeconds,
		StartedAt: j.startedAt, FinishedAt: j.finishedAt, Error: j.err,
		OutputBytes: j.outputBytes, OutputTruncated: j.outputTruncated,
	}
	if j.hasExitCode {
		exitCode := j.exitCode
		info.ExitCode = &exitCode
	}
	return info
}

func (j *job) signal() {
	j.mu.Lock()
	j.signalLocked()
	j.mu.Unlock()
}

func (j *job) signalLocked() {
	close(j.notify)
	j.notify = make(chan struct{})
}

type notifyingWriter struct {
	file *os.File
	job  *job
}

func (w *notifyingWriter) Write(data []byte) (int, error) {
	written, err := w.file.Write(data)
	if written > 0 {
		w.job.signal()
	}
	return written, err
}

type limitedOutput struct {
	mu        sync.Mutex
	remaining int64
	stdout    io.Writer
	stderr    io.Writer
	job       *job
	truncated bool
}

type limitedStream struct {
	output *limitedOutput
	stderr bool
}

func (o *limitedOutput) writer(stderr bool) io.Writer {
	return &limitedStream{output: o, stderr: stderr}
}

func (w *limitedStream) Write(data []byte) (int, error) {
	o := w.output
	o.mu.Lock()
	defer o.mu.Unlock()
	allowed := int64(len(data))
	if allowed > o.remaining {
		allowed = o.remaining
	}
	destination := o.stdout
	if w.stderr {
		destination = o.stderr
	}
	if allowed > 0 {
		if _, err := destination.Write(data[:allowed]); err != nil {
			return 0, err
		}
		o.remaining -= allowed
		o.job.mu.Lock()
		o.job.outputBytes += allowed
		o.job.mu.Unlock()
	}
	if allowed < int64(len(data)) && !o.truncated {
		o.truncated = true
		o.job.mu.Lock()
		o.job.outputTruncated = true
		o.job.mu.Unlock()
		if _, err := o.stderr.Write([]byte("\n[sshell: background job output truncated]\n")); err != nil {
			return int(allowed), err
		}
	}
	return len(data), nil
}

func writeAll(destination io.Writer, data []byte) error {
	for len(data) > 0 {
		written, err := destination.Write(data)
		if err != nil {
			return err
		}
		if written == 0 {
			return io.ErrShortWrite
		}
		data = data[written:]
	}
	return nil
}
