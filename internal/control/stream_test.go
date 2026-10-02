package control

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestExecStreamCodecRoundTrip(t *testing.T) {
	var wire bytes.Buffer
	flushes := 0
	encoder := NewStreamEncoder(&wire, func() { flushes++ })

	largeStdout := bytes.Repeat([]byte{0, 1, 2, 3, 255}, 20000)
	stderr := []byte("warning\n")
	if _, err := encoder.Stdout().Write(largeStdout); err != nil {
		t.Fatal(err)
	}
	if _, err := encoder.Stderr().Write(stderr); err != nil {
		t.Fatal(err)
	}
	if err := encoder.Exit(17); err != nil {
		t.Fatal(err)
	}

	var gotStdout, gotStderr bytes.Buffer
	code, err := DecodeExecStream(&wire, &gotStdout, &gotStderr)
	if err != nil {
		t.Fatalf("DecodeExecStream: %v", err)
	}
	if code != 17 {
		t.Fatalf("exit code = %d, want 17", code)
	}
	if !bytes.Equal(gotStdout.Bytes(), largeStdout) {
		t.Fatal("stdout was not preserved")
	}
	if !bytes.Equal(gotStderr.Bytes(), stderr) {
		t.Fatal("stderr was not preserved")
	}
	if flushes != 4 {
		t.Fatalf("flush count = %d, want 4", flushes)
	}
}

func TestExecStreamErrorKeepsEarlierOutput(t *testing.T) {
	var wire bytes.Buffer
	encoder := NewStreamEncoder(&wire, nil)
	_, _ = encoder.Stdout().Write([]byte("partial output\n"))
	if err := encoder.Error(errors.New("remote connection lost")); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	code, err := DecodeExecStream(&wire, &stdout, nil)
	if err == nil || err.Error() != "remote connection lost" {
		t.Fatalf("error = %v", err)
	}
	if code != -1 {
		t.Fatalf("exit code = %d, want -1", code)
	}
	if stdout.String() != "partial output\n" {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestExecStreamTimeoutKeepsEarlierOutput(t *testing.T) {
	var wire bytes.Buffer
	encoder := NewStreamEncoder(&wire, nil)
	_, _ = encoder.Stdout().Write([]byte("started\n"))
	if err := encoder.Timeout(3 * time.Second); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	code, err := DecodeExecStream(&wire, &stdout, nil)
	var timeoutError *CommandTimeoutError
	if !errors.As(err, &timeoutError) {
		t.Fatalf("error = %v, want CommandTimeoutError", err)
	}
	if timeoutError.Limit != 3*time.Second {
		t.Fatalf("timeout limit = %s, want 3s", timeoutError.Limit)
	}
	if timeoutError.Error() != "remote command timed out after 3s" {
		t.Fatalf("timeout message = %q", timeoutError.Error())
	}
	if code != -1 {
		t.Fatalf("exit code = %d, want -1", code)
	}
	if stdout.String() != "started\n" {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestExecStreamCanceledKeepsEarlierOutput(t *testing.T) {
	var wire bytes.Buffer
	encoder := NewStreamEncoder(&wire, nil)
	_, _ = encoder.Stdout().Write([]byte("before cancel\n"))
	if err := encoder.Canceled(); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	code, err := DecodeExecStream(&wire, &stdout, nil)
	var canceledError *JobCanceledError
	if !errors.As(err, &canceledError) {
		t.Fatalf("error = %v, want JobCanceledError", err)
	}
	if code != -1 || stdout.String() != "before cancel\n" {
		t.Fatalf("code = %d, stdout = %q", code, stdout.String())
	}
}

func TestFileStreamReportsResumePrefixMismatch(t *testing.T) {
	var wire bytes.Buffer
	encoder := NewStreamEncoder(&wire, nil)
	if err := encoder.ResumeMismatch(); err != nil {
		t.Fatal(err)
	}

	code, err := DecodeExecStream(&wire, io.Discard, io.Discard)
	var mismatchError *ResumePrefixMismatchError
	if !errors.As(err, &mismatchError) {
		t.Fatalf("error = %#v, want ResumePrefixMismatchError", err)
	}
	if code != -1 {
		t.Fatalf("exit code = %d, want -1", code)
	}
}

func TestClientReceivesOutputBeforeCommandFinishes(t *testing.T) {
	firstFrameSent := make(chan struct{})
	finishCommand := make(chan struct{})
	var finishOnce sync.Once
	finish := func() { finishOnce.Do(func() { close(finishCommand) }) }
	defer finish()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing authorization token")
		}
		w.Header().Set("Content-Type", ExecStreamMediaType)
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		encoder := NewStreamEncoder(w, flusher.Flush)
		_, _ = encoder.Stdout().Write([]byte("first\n"))
		close(firstFrameSent)
		<-finishCommand
		_, _ = encoder.Stdout().Write([]byte("second\n"))
		_ = encoder.Exit(0)
	}))
	defer server.Close()

	client := NewClient(DaemonState{
		Address: strings.TrimPrefix(server.URL, "http://"),
		Token:   "test-token",
	})
	outputArrived := make(chan struct{})
	writer := &notifyingWriter{arrived: outputArrived}
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		code, err := client.ExecStream(
			context.Background(),
			ExecRequest{Name: "test", Command: "slow"},
			writer,
			nil,
		)
		done <- result{code: code, err: err}
	}()

	<-firstFrameSent
	select {
	case <-outputArrived:
	case <-time.After(2 * time.Second):
		t.Fatal("first output did not arrive while the command was still running")
	}
	finish()

	resultValue := <-done
	if resultValue.err != nil {
		t.Fatalf("ExecStream: %v", resultValue.err)
	}
	if resultValue.code != 0 {
		t.Fatalf("exit code = %d, want 0", resultValue.code)
	}
	if got := writer.String(); got != "first\nsecond\n" {
		t.Fatalf("stdout = %q", got)
	}
}

func TestStreamEncoderSupportsConcurrentOutput(t *testing.T) {
	var wire bytes.Buffer
	encoder := NewStreamEncoder(&wire, nil)

	const writes = 100
	var wait sync.WaitGroup
	wait.Add(2)
	go func() {
		defer wait.Done()
		for range writes {
			if _, err := encoder.Stdout().Write([]byte("out\n")); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	go func() {
		defer wait.Done()
		for range writes {
			if _, err := encoder.Stderr().Write([]byte("err\n")); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	wait.Wait()
	if err := encoder.Exit(0); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code, err := DecodeExecStream(&wire, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 || stdout.String() != strings.Repeat("out\n", writes) ||
		stderr.String() != strings.Repeat("err\n", writes) {
		t.Fatal("concurrent stream frames were corrupted")
	}
}

type notifyingWriter struct {
	mu      sync.Mutex
	buffer  bytes.Buffer
	arrived chan struct{}
	once    sync.Once
}

func (w *notifyingWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.once.Do(func() { close(w.arrived) })
	return w.buffer.Write(data)
}

func (w *notifyingWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buffer.String()
}
