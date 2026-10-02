package jobs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"sshell/internal/control"
)

type controlledRunner struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	code    int
}

func (r *controlledRunner) ExecStream(
	ctx context.Context,
	_ control.ExecRequest,
	stdout io.Writer,
	stderr io.Writer,
) (int, error) {
	_, _ = io.WriteString(stdout, "first\n")
	r.once.Do(func() { close(r.started) })
	select {
	case <-r.release:
		_, _ = io.WriteString(stderr, "last\n")
		return r.code, nil
	case <-ctx.Done():
		return -1, ctx.Err()
	}
}

func TestAttachReplaysAndFollowsBackgroundJob(t *testing.T) {
	runner := &controlledRunner{
		started: make(chan struct{}), release: make(chan struct{}), code: 7,
	}
	manager, err := New(t.TempDir(), runner)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	started, err := manager.Start(control.ExecRequest{Name: "prod", Command: "deploy"})
	if err != nil {
		t.Fatal(err)
	}
	<-runner.started

	reader, writer := io.Pipe()
	attachDone := make(chan error, 1)
	go func() {
		err := manager.Attach(context.Background(), started.ID, writer, nil)
		_ = writer.CloseWithError(err)
		attachDone <- err
	}()
	close(runner.release)

	var stdout, stderr bytes.Buffer
	code, err := control.DecodeExecStream(reader, &stdout, &stderr)
	if err != nil {
		t.Fatalf("DecodeExecStream: %v", err)
	}
	if err := <-attachDone; err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if code != 7 || stdout.String() != "first\n" || stderr.String() != "last\n" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	job, found := manager.Info(started.ID)
	if !found || job.Status != control.JobExited || job.ExitCode == nil || *job.ExitCode != 7 {
		t.Fatalf("job = %#v, found = %v", job, found)
	}
}

func TestCancelBackgroundJobProducesCanceledTerminal(t *testing.T) {
	runner := &controlledRunner{started: make(chan struct{}), release: make(chan struct{})}
	manager, err := New(t.TempDir(), runner)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	started, err := manager.Start(control.ExecRequest{Name: "prod", Command: "wait"})
	if err != nil {
		t.Fatal(err)
	}
	<-runner.started
	if _, err := manager.Cancel(started.ID); err != nil {
		t.Fatal(err)
	}

	var wire bytes.Buffer
	if err := manager.Attach(context.Background(), started.ID, &wire, nil); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	var stdout bytes.Buffer
	_, err = control.DecodeExecStream(&wire, &stdout, nil)
	var canceledError *control.JobCanceledError
	if !errors.As(err, &canceledError) {
		t.Fatalf("decode error = %v, want JobCanceledError", err)
	}
	if stdout.String() != "first\n" {
		t.Fatalf("stdout = %q", stdout.String())
	}
	job, _ := manager.Info(started.ID)
	if job.Status != control.JobCanceled {
		t.Fatalf("job status = %s", job.Status)
	}
}

type outputRunner struct {
	output string
}

func (r outputRunner) ExecStream(
	_ context.Context,
	_ control.ExecRequest,
	stdout io.Writer,
	_ io.Writer,
) (int, error) {
	_, err := io.WriteString(stdout, r.output)
	return 0, err
}

func TestBackgroundJobOutputIsBounded(t *testing.T) {
	manager, err := New(t.TempDir(), outputRunner{output: strings.Repeat("x", 32)})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	manager.outputLimit = 8
	started, err := manager.Start(control.ExecRequest{Name: "prod", Command: "verbose"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var wire bytes.Buffer
	if err := manager.Attach(ctx, started.ID, &wire, nil); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code, err := control.DecodeExecStream(&wire, &stdout, &stderr)
	if err != nil || code != 0 {
		t.Fatalf("DecodeExecStream() = %d, %v", code, err)
	}
	if stdout.String() != strings.Repeat("x", 8) || !strings.Contains(stderr.String(), "output truncated") {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	job, _ := manager.Info(started.ID)
	if job.OutputBytes != 8 || !job.OutputTruncated {
		t.Fatalf("job output metadata = %#v", job)
	}
}
