package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"sshell/internal/control"
	"sshell/internal/filelock"
)

func TestNavigateNowhere(t *testing.T) {}

func TestExecCommandReturnsPartialOutputAndTimeoutExitCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/health":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case "/v1/exec":
			w.Header().Set("Content-Type", control.ExecStreamMediaType)
			w.WriteHeader(http.StatusOK)
			encoder := control.NewStreamEncoder(w, w.(http.Flusher).Flush)
			_, _ = encoder.Stdout().Write([]byte("partial before timeout\n"))
			_ = encoder.Timeout(2 * time.Second)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	statePath := filepath.Join(t.TempDir(), "daemon.json")
	err := control.WriteState(statePath, control.DaemonState{
		Version: control.APIVersion,
		Address: strings.TrimPrefix(server.URL, "http://"),
		Token:   "test-token",
	})
	if err != nil {
		t.Fatal(err)
	}

	readOutput, writeOutput, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	originalStdout := os.Stdout
	os.Stdout = writeOutput
	code, execErr := execCommand(
		context.Background(),
		statePath,
		[]string{"--timeout", "2s", "test", "slow"},
	)
	os.Stdout = originalStdout
	_ = writeOutput.Close()
	output, readErr := io.ReadAll(readOutput)
	_ = readOutput.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}

	var timeoutError *control.CommandTimeoutError
	if !errors.As(execErr, &timeoutError) {
		t.Fatalf("error = %v, want CommandTimeoutError", execErr)
	}
	if code != 124 {
		t.Fatalf("exit code = %d, want 124", code)
	}
	if string(output) != "partial before timeout\n" {
		t.Fatalf("stdout = %q", output)
	}
	if timeoutError.Error() != "remote command timed out after 2s" {
		t.Fatalf("timeout message = %q", timeoutError.Error())
	}
}

func TestExecCommandDetachStartsJob(t *testing.T) {
	requests := make(chan control.ExecRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case "/v1/jobs/start":
			var req control.ExecRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			requests <- req
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(control.StartJobResponse{
				Job: control.JobInfo{ID: "job-123", Status: control.JobRunning},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	statePath := writeTestDaemonState(t, server.URL)
	output, code, execErr := captureStdout(t, func() (int, error) {
		return execCommand(
			context.Background(),
			statePath,
			[]string{"--timeout", "1500ms", "--detach", "prod", "sleep", "10"},
		)
	})
	if execErr != nil {
		t.Fatal(execErr)
	}
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if output != "started job job-123\n" {
		t.Fatalf("stdout = %q", output)
	}
	req := <-requests
	if req.Name != "prod" || req.Command != "sleep 10" || req.TimeoutSeconds != 2 {
		t.Fatalf("request = %+v", req)
	}
}

func TestAttachCommandReturnsCanceledExitCodeAndPreservesOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case "/v1/jobs/attach":
			w.Header().Set("Content-Type", control.ExecStreamMediaType)
			w.WriteHeader(http.StatusOK)
			encoder := control.NewStreamEncoder(w, w.(http.Flusher).Flush)
			_, _ = encoder.Stdout().Write([]byte("before cancellation\n"))
			_ = encoder.Canceled()
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	statePath := writeTestDaemonState(t, server.URL)
	output, code, attachErr := captureStdout(t, func() (int, error) {
		return attachCommand(context.Background(), statePath, []string{"job-123"})
	})
	var canceledError *control.JobCanceledError
	if !errors.As(attachErr, &canceledError) {
		t.Fatalf("error = %v, want JobCanceledError", attachErr)
	}
	if code != 130 {
		t.Fatalf("exit code = %d, want 130", code)
	}
	if output != "before cancellation\n" {
		t.Fatalf("stdout = %q", output)
	}
}

func TestCopyCommandUploadsLocalFile(t *testing.T) {
	var uploaded string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case "/v1/files/upload":
			data, _ := io.ReadAll(r.Body)
			uploaded = string(data)
			_ = json.NewEncoder(w).Encode(control.TransferResponse{
				Path: r.URL.Query().Get("remote_path"), Bytes: int64(len(data)),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	directory := t.TempDir()
	source := filepath.Join(directory, "artifact.txt")
	if err := os.WriteFile(source, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	statePath := writeTestDaemonState(t, server.URL)
	output, code, copyErr := captureStdout(t, func() (int, error) {
		return copyCommand(
			context.Background(), statePath,
			[]string{"--force", source, "prod:/srv/artifact.txt"},
		)
	})
	if copyErr != nil || code != 0 {
		t.Fatalf("copy = %d, %v", code, copyErr)
	}
	if uploaded != "payload" {
		t.Fatalf("uploaded body = %q", uploaded)
	}
	if !strings.Contains(output, "uploaded ") || !strings.Contains(output, "prod:/srv/artifact.txt") {
		t.Fatalf("stdout = %q", output)
	}
}

func TestCopyCommandDownloadsToAtomicLocalFile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case "/v1/files/download":
			w.Header().Set("Content-Type", control.FileStreamMediaType)
			w.Header().Set(control.FileSizeHeader, "7")
			w.WriteHeader(http.StatusOK)
			stream := control.NewStreamEncoder(w, w.(http.Flusher).Flush)
			_, _ = stream.Stdout().Write([]byte("payload"))
			_ = stream.Exit(0)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	destination := filepath.Join(t.TempDir(), "artifact.txt")
	statePath := writeTestDaemonState(t, server.URL)
	output, code, copyErr := captureStdout(t, func() (int, error) {
		return copyCommand(
			context.Background(), statePath,
			[]string{"prod:/srv/artifact.txt", destination},
		)
	})
	if copyErr != nil || code != 0 {
		t.Fatalf("copy = %d, %v", code, copyErr)
	}
	data, err := os.ReadFile(destination)
	if err != nil || string(data) != "payload" {
		t.Fatalf("downloaded file = %q, %v", data, err)
	}
	if !strings.Contains(output, "downloaded prod:/srv/artifact.txt") {
		t.Fatalf("stdout = %q", output)
	}
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(destination), ".*.sshell-*.part"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("temporary files = %v, %v", matches, err)
	}
}

func TestCopyCommandResumesInterruptedDownload(t *testing.T) {
	downloads := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case "/v1/files/info":
			_ = json.NewEncoder(w).Encode(control.TransferResponse{
				Path: "/srv/artifact.bin", Bytes: 7, ModifiedUnixNano: 123,
			})
		case "/v1/files/download":
			var request control.DownloadRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			wantOffset := int64(0)
			if downloads == 1 {
				wantOffset = 3
			}
			if request.ResumeOffset != wantOffset || request.ExpectedSize != 7 ||
				request.ExpectedModifiedUnixNano != 123 {
				http.Error(w, "wrong resume identity", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", control.FileStreamMediaType)
			w.Header().Set(control.FileSizeHeader, "7")
			w.Header().Set(control.FileModifiedHeader, "123")
			w.WriteHeader(http.StatusOK)
			stream := control.NewStreamEncoder(w, w.(http.Flusher).Flush)
			if downloads == 0 {
				downloads++
				_, _ = stream.Stdout().Write([]byte("pay"))
				_ = stream.TransferTimeout(time.Second)
				return
			}
			downloads++
			_, _ = stream.Stdout().Write([]byte("load"))
			_ = stream.Exit(0)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	destination := filepath.Join(t.TempDir(), "artifact.bin")
	statePath := writeTestDaemonState(t, server.URL)
	_, code, copyErr := captureStdout(t, func() (int, error) {
		return copyCommand(context.Background(), statePath, []string{
			"--resume", "prod:/srv/artifact.bin", destination,
		})
	})
	var timeoutError *control.FileTransferTimeoutError
	if code != 124 || !errors.As(copyErr, &timeoutError) {
		t.Fatalf("first copy = %d, %v", code, copyErr)
	}
	partPath, metadataPath := localResumePaths(destination)
	partial, err := os.ReadFile(partPath)
	if err != nil || string(partial) != "pay" {
		t.Fatalf("retained partial file = %q, %v", partial, err)
	}
	if _, err := os.Stat(metadataPath); err != nil {
		t.Fatalf("retained metadata: %v", err)
	}

	output, code, copyErr := captureStdout(t, func() (int, error) {
		return copyCommand(context.Background(), statePath, []string{
			"--resume", "prod:/srv/artifact.bin", destination,
		})
	})
	if copyErr != nil || code != 0 {
		t.Fatalf("resumed copy = %d, %v", code, copyErr)
	}
	data, err := os.ReadFile(destination)
	if err != nil || string(data) != "payload" {
		t.Fatalf("resumed file = %q, %v", data, err)
	}
	if _, err := os.Stat(partPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial file remains after success: %v", err)
	}
	if _, err := os.Stat(metadataPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resume metadata remains after success: %v", err)
	}
	if !strings.Contains(output, "resumed from 3 B") {
		t.Fatalf("stdout = %q", output)
	}
}

func TestCopyCommandRestartsDownloadWhenRetainedPrefixDoesNotMatch(t *testing.T) {
	downloads := 0
	expectedPrefix := sha256.Sum256([]byte("pay"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case "/v1/files/info":
			_ = json.NewEncoder(w).Encode(control.TransferResponse{
				Path: "/srv/artifact.bin", Bytes: 7, ModifiedUnixNano: 123,
			})
		case "/v1/files/download":
			var request control.DownloadRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			wantOffset := int64(0)
			wantPrefix := ""
			if downloads == 1 {
				wantOffset = 3
				wantPrefix = hex.EncodeToString(expectedPrefix[:])
			}
			if request.ResumeOffset != wantOffset ||
				request.ExpectedPrefixSHA256 != wantPrefix {
				http.Error(w, "wrong resume prefix", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", control.FileStreamMediaType)
			w.Header().Set(control.FileSizeHeader, "7")
			w.Header().Set(control.FileModifiedHeader, "123")
			w.WriteHeader(http.StatusOK)
			stream := control.NewStreamEncoder(w, w.(http.Flusher).Flush)
			switch downloads {
			case 0:
				downloads++
				_, _ = stream.Stdout().Write([]byte("pay"))
				_ = stream.TransferTimeout(time.Second)
			case 1:
				downloads++
				_ = stream.ResumeMismatch()
			default:
				downloads++
				_, _ = stream.Stdout().Write([]byte("newdata"))
				_ = stream.Exit(0)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	destination := filepath.Join(t.TempDir(), "artifact.bin")
	statePath := writeTestDaemonState(t, server.URL)
	_, code, copyErr := captureStdout(t, func() (int, error) {
		return copyCommand(context.Background(), statePath, []string{
			"--resume", "prod:/srv/artifact.bin", destination,
		})
	})
	var timeoutError *control.FileTransferTimeoutError
	if code != 124 || !errors.As(copyErr, &timeoutError) {
		t.Fatalf("first copy = %d, %v", code, copyErr)
	}

	_, code, copyErr = captureStdout(t, func() (int, error) {
		return copyCommand(context.Background(), statePath, []string{
			"--resume", "prod:/srv/artifact.bin", destination,
		})
	})
	if copyErr != nil || code != 0 {
		t.Fatalf("restarted copy = %d, %v", code, copyErr)
	}
	data, err := os.ReadFile(destination)
	if err != nil || string(data) != "newdata" {
		t.Fatalf("restarted file = %q, %v", data, err)
	}
	if downloads != 3 {
		t.Fatalf("download requests = %d, want 3", downloads)
	}
	partPath, metadataPath := localResumePaths(destination)
	if _, err := os.Stat(partPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial file remains after restart: %v", err)
	}
	if _, err := os.Stat(metadataPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resume metadata remains after restart: %v", err)
	}
}

func TestResumableDownloadRejectsConcurrentUseOfDestination(t *testing.T) {
	destination := filepath.Join(t.TempDir(), "artifact.bin")
	lock, acquired, err := filelock.Try(localResumeBase(destination) + ".lock")
	if err != nil || !acquired {
		t.Fatalf("hold destination lock = %v, acquired=%t", err, acquired)
	}
	defer lock.Close()

	code, err := downloadResumableCommand(
		context.Background(), nil, copyEndpoint{}, destination, 0, false,
	)
	if code != 1 || err == nil || !strings.Contains(err.Error(), "another resumable download") {
		t.Fatalf("concurrent download = %d, %v", code, err)
	}
}

func TestExecCommandPropagatesRemoteExitCode255(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case "/v1/exec":
			w.Header().Set("Content-Type", control.ExecStreamMediaType)
			w.WriteHeader(http.StatusOK)
			encoder := control.NewStreamEncoder(w, w.(http.Flusher).Flush)
			_ = encoder.Exit(255)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	statePath := writeTestDaemonState(t, server.URL)
	_, code, execErr := captureStdout(t, func() (int, error) {
		return execCommand(context.Background(), statePath, []string{"prod", "fail"})
	})
	if execErr != nil {
		t.Fatalf("error = %v, want nil", execErr)
	}
	if code != 255 {
		t.Fatalf("exit code = %d, want 255", code)
	}
}

func TestAttachCommandPropagatesRemoteExitCode255(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case "/v1/jobs/attach":
			w.Header().Set("Content-Type", control.ExecStreamMediaType)
			w.WriteHeader(http.StatusOK)
			encoder := control.NewStreamEncoder(w, w.(http.Flusher).Flush)
			_, _ = encoder.Stdout().Write([]byte("output\n"))
			_ = encoder.Exit(255)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	statePath := writeTestDaemonState(t, server.URL)
	output, code, attachErr := captureStdout(t, func() (int, error) {
		return attachCommand(context.Background(), statePath, []string{"job-123"})
	})
	if attachErr != nil {
		t.Fatalf("error = %v, want nil", attachErr)
	}
	if code != 255 {
		t.Fatalf("exit code = %d, want 255", code)
	}
	if output != "output\n" {
		t.Fatalf("stdout = %q", output)
	}
}

func TestAttachCommandDetachesCleanlyOnCancel(t *testing.T) {
	released := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case "/v1/jobs/attach":
			w.Header().Set("Content-Type", control.ExecStreamMediaType)
			w.WriteHeader(http.StatusOK)
			encoder := control.NewStreamEncoder(w, w.(http.Flusher).Flush)
			_, _ = encoder.Stdout().Write([]byte("streaming\n"))
			<-released
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer close(released)

	statePath := writeTestDaemonState(t, server.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	exitCode := -1
	go func() {
		code, err := attachCommand(ctx, statePath, []string{"job-123"})
		exitCode = code
		done <- err
	}()

	time.Sleep(250 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("detach on cancel returned error: %v", err)
		}
		if exitCode != 0 {
			t.Fatalf("detach exit code = %d, want 0", exitCode)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("attachCommand did not return after cancel")
	}
}

func TestCopyCommandVerifiesFullyRetainedDownloadBeforeInstall(t *testing.T) {
	verified := 0
	expectedPrefix := sha256.Sum256([]byte("payload"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case "/v1/files/info":
			_ = json.NewEncoder(w).Encode(control.TransferResponse{
				Path: "/srv/artifact.bin", Bytes: 7, ModifiedUnixNano: 123,
			})
		case "/v1/files/download":
			var request control.DownloadRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			// The retained prefix already covers the whole file, so no bytes
			// may be requested — only a server-side prefix re-verification.
			if !request.Resume || request.ResumeOffset != 7 ||
				request.ExpectedSize != 7 || request.ExpectedModifiedUnixNano != 123 ||
				request.ExpectedPrefixSHA256 != hex.EncodeToString(expectedPrefix[:]) {
				http.Error(w, "full prefix must be re-verified", http.StatusBadRequest)
				return
			}
			verified++
			w.Header().Set("Content-Type", control.FileStreamMediaType)
			w.Header().Set(control.FileSizeHeader, "7")
			w.Header().Set(control.FileModifiedHeader, "123")
			w.WriteHeader(http.StatusOK)
			stream := control.NewStreamEncoder(w, w.(http.Flusher).Flush)
			_ = stream.Exit(0)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	destination := filepath.Join(t.TempDir(), "artifact.bin")
	partPath, metadataPath := localResumePaths(destination)
	if err := os.WriteFile(partPath, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeLocalResumeMetadata(metadataPath, localResumeMetadata{
		Marker: localResumeMarker, Version: localResumeVersion,
		Connection: "prod", RemotePath: "/srv/artifact.bin",
		Size: 7, ModifiedUnixNano: 123,
	}); err != nil {
		t.Fatal(err)
	}
	statePath := writeTestDaemonState(t, server.URL)
	output, code, copyErr := captureStdout(t, func() (int, error) {
		return copyCommand(context.Background(), statePath, []string{
			"--resume", "prod:/srv/artifact.bin", destination,
		})
	})
	if copyErr != nil || code != 0 {
		t.Fatalf("verified install = %d, %v", code, copyErr)
	}
	if verified != 1 {
		t.Fatalf("prefix verification requests = %d, want 1", verified)
	}
	data, err := os.ReadFile(destination)
	if err != nil || string(data) != "payload" {
		t.Fatalf("installed file = %q, %v", data, err)
	}
	if !strings.Contains(output, "resumed from 7 B") {
		t.Fatalf("stdout = %q", output)
	}
}

func TestCopyCommandRejectsResumeForRecursiveTransfer(t *testing.T) {
	code, err := copyCommand(context.Background(), "unused", []string{
		"--resume", "-r", "source", "prod:/srv",
	})
	if code != 2 || err == nil || !strings.Contains(err.Error(), "single-file") {
		t.Fatalf("copy = %d, %v", code, err)
	}
}

func TestParseCopyEndpoint(t *testing.T) {
	remote, err := parseCopyEndpoint("prod:/srv/file.txt")
	if err != nil || !remote.remote || remote.connection != "prod" ||
		remote.path != "/srv/file.txt" {
		t.Fatalf("remote endpoint = %#v, %v", remote, err)
	}
	for _, localPath := range []string{
		"artifact.txt", "./dir:name/file", `C:\\work\\artifact.txt`,
	} {
		endpoint, err := parseCopyEndpoint(localPath)
		if err != nil || endpoint.remote || endpoint.path != localPath {
			t.Fatalf("local endpoint %q = %#v, %v", localPath, endpoint, err)
		}
	}
}

func TestCopyCommandRecursivelyUploadsDirectoryWithExcludes(t *testing.T) {
	archives := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case "/v1/files/upload-tree":
			data, _ := io.ReadAll(r.Body)
			archives <- data
			_ = json.NewEncoder(w).Encode(control.TreeTransferResponse{
				Path: "/srv/project", Bytes: 7, Files: 1, Directories: 2,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	root := filepath.Join(t.TempDir(), "project")
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "data.txt"), []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "debug.log"), []byte("skip"), 0o600); err != nil {
		t.Fatal(err)
	}
	statePath := writeTestDaemonState(t, server.URL)
	output, code, copyErr := captureStdout(t, func() (int, error) {
		return copyCommand(context.Background(), statePath, []string{
			"-r", "--exclude", "*.log", root, "prod:/srv",
		})
	})
	if copyErr != nil || code != 0 {
		t.Fatalf("copy = %d, %v", code, copyErr)
	}
	entries := readMainTestArchive(t, <-archives)
	if entries["sub/data.txt"] != "payload" {
		t.Fatalf("archive entries = %#v", entries)
	}
	if _, exists := entries["debug.log"]; exists {
		t.Fatalf("excluded file is present: %#v", entries)
	}
	if !strings.Contains(output, "uploaded directory") {
		t.Fatalf("stdout = %q", output)
	}
}

func TestCopyCommandRecursivelyDownloadsDirectory(t *testing.T) {
	archive := mainTestArchive(t, map[string]string{
		"README.md": "hello", "sub/data.txt": "payload",
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case "/v1/files/download-tree":
			w.Header().Set("Content-Type", control.TreeStreamMediaType)
			w.Header().Set(control.TreeBytesHeader, "12")
			w.Header().Set(control.TreeFilesHeader, "2")
			w.Header().Set(control.TreeDirectoriesHeader, "2")
			w.Header().Set(control.TreeSymlinksHeader, "0")
			w.WriteHeader(http.StatusOK)
			stream := control.NewStreamEncoder(w, w.(http.Flusher).Flush)
			_, _ = stream.Stdout().Write(archive)
			_ = stream.Exit(0)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	destination := filepath.Join(t.TempDir(), "project")
	statePath := writeTestDaemonState(t, server.URL)
	output, code, copyErr := captureStdout(t, func() (int, error) {
		return copyCommand(context.Background(), statePath, []string{
			"-r", "prod:/srv/project", destination,
		})
	})
	if copyErr != nil || code != 0 {
		t.Fatalf("copy = %d, %v", code, copyErr)
	}
	data, err := os.ReadFile(filepath.Join(destination, "sub", "data.txt"))
	if err != nil || string(data) != "payload" {
		t.Fatalf("downloaded file = %q, %v", data, err)
	}
	if !strings.Contains(output, "downloaded directory") {
		t.Fatalf("stdout = %q", output)
	}
}

func mainTestArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	directories := make(map[string]bool)
	for name := range files {
		directory := path.Dir(name)
		if directory != "." {
			directories[directory] = true
		}
	}
	for directory := range directories {
		if err := writer.WriteHeader(&tar.Header{
			Name: directory, Mode: 0o755, Typeflag: tar.TypeDir,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range files {
		if err := writer.WriteHeader(&tar.Header{
			Name: name, Mode: 0o600, Size: int64(len(content)), Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(writer, content)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

func readMainTestArchive(t *testing.T, data []byte) map[string]string {
	t.Helper()
	files := make(map[string]string)
	reader := tar.NewReader(bytes.NewReader(data))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		content, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		files[header.Name] = string(content)
	}
}

func writeTestDaemonState(t *testing.T, serverURL string) string {
	t.Helper()
	statePath := filepath.Join(t.TempDir(), "daemon.json")
	err := control.WriteState(statePath, control.DaemonState{
		Version: control.APIVersion,
		Address: strings.TrimPrefix(serverURL, "http://"),
		Token:   "test-token",
	})
	if err != nil {
		t.Fatal(err)
	}
	return statePath
}

func captureStdout(t *testing.T, action func() (int, error)) (string, int, error) {
	t.Helper()
	readOutput, writeOutput, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	originalStdout := os.Stdout
	os.Stdout = writeOutput
	code, actionErr := action()
	os.Stdout = originalStdout
	_ = writeOutput.Close()
	output, readErr := io.ReadAll(readOutput)
	_ = readOutput.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	return string(output), code, actionErr
}

// TestConnectCommandSavePasswordForwardsAndConflicts exercises the CLI-side
// wiring of --save-password: the flag reaches the daemon request, the success
// message reflects it, and the incompatible combinations exit with code 2.
func TestConnectCommandSavePasswordForwardsAndConflicts(t *testing.T) {
	requests := make(chan control.ConnectRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case "/v1/connect":
			var req control.ConnectRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			requests <- req
			_ = json.NewEncoder(w).Encode(control.ConnectResponse{Persisted: true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	statePath := writeTestDaemonState(t, server.URL)
	output, code, connectErr := captureStdout(t, func() (int, error) {
		return connectCommand(context.Background(), statePath, []string{
			"--password=s3cr3t", "--save-password", "prod", "deploy@example.com",
		})
	})
	if connectErr != nil || code != 0 {
		t.Fatalf("connect = %d, %v", code, connectErr)
	}
	if !strings.Contains(output, "(saved password)") {
		t.Fatalf("stdout = %q, want saved password marker", output)
	}
	req := <-requests
	if !req.SavePassword || req.Password != "s3cr3t" {
		t.Fatalf("request = %+v, want save_password with password", req)
	}

	for _, args := range [][]string{
		{"--save-password", "--no-save", "prod", "deploy@example.com"},
		{"--save-password", "--identity", "key.pem", "prod", "deploy@example.com"},
	} {
		if code, err := connectCommand(context.Background(), statePath, args); code != 2 || err == nil {
			t.Fatalf("connect %v = %d, %v; want exit 2", args, code, err)
		}
	}
}

func TestNormalizeClientPath(t *testing.T) {
	for _, path := range []string{"", "~", "~/.ssh/id_ed25519", `~\.ssh\id_ed25519`} {
		got, err := normalizeClientPath(path)
		if err != nil || got != path {
			t.Fatalf("normalizeClientPath(%q) = %q, %v", path, got, err)
		}
	}
	want, err := filepath.Abs(filepath.Join("keys", "prod"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := normalizeClientPath(filepath.Join("keys", "prod"))
	if err != nil || got != want {
		t.Fatalf("normalize relative path = %q, %v; want %q", got, err, want)
	}
}

// fakeHostKeyDaemon returns an httptest server whose /v1/connect fails the
// first N times with a structured host-key error body, then succeeds. The
// presented key blob is recorded via the daemon's issue so the CLI appends it.
func fakeHostKeyDaemon(
	t *testing.T,
	status control.HostKeyStatus,
	keyBlob []byte,
	failures int,
) (*httptest.Server, *string) {
	t.Helper()
	var host string
	var connectCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case "/v1/connect":
			connectCount++
			if connectCount <= failures {
				var request control.ConnectRequest
				_ = json.NewDecoder(r.Body).Decode(&request)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(control.ConnectErrorBody{
					Error: "host key verification failed",
					HostKey: &control.HostKeyIssue{
						Status:      status,
						Host:        host,
						KeyType:     "ssh-ed25519",
						Fingerprint: "SHA256:testfingerprint",
						Key:         keyBlob,
						KnownHosts:  request.KnownHosts,
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(control.ConnectResponse{Persisted: true})
		default:
			http.NotFound(w, r)
		}
	}))
	host = strings.TrimPrefix(server.URL, "http://")
	return server, &host
}

func TestConnectCommandAcceptNewWritesKnownHostAndRetries(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	blob := signer.PublicKey().Marshal()

	server, host := fakeHostKeyDaemon(t, control.HostKeyUnknown, blob, 1)
	defer server.Close()

	knownHostsPath := filepath.Join(t.TempDir(), "known_hosts")
	statePath := writeTestDaemonState(t, server.URL)
	output, code, connectErr := captureStdout(t, func() (int, error) {
		return connectCommand(context.Background(), statePath, []string{
			"--accept-new", "--known-hosts", knownHostsPath, "prod", "user@" + *host,
		})
	})
	if connectErr != nil || code != 0 {
		t.Fatalf("connect = %d, %v", code, connectErr)
	}
	if !strings.Contains(output, "connected prod") {
		t.Fatalf("stdout = %q", output)
	}

	// The key must be recorded in the file the daemon reported, in a form the
	// knownhosts library accepts for the same host.
	callback, err := knownhosts.New(knownHostsPath)
	if err != nil {
		t.Fatalf("knownhosts.New: %v", err)
	}
	remote := &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 2222}
	if err := callback(*host, remote, signer.PublicKey()); err != nil {
		t.Fatalf("recorded key does not verify for host %q: %v", *host, err)
	}
}

func TestConnectCommandAcceptNewRetryReportsSavedPassword(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}

	server, host := fakeHostKeyDaemon(t, control.HostKeyUnknown, signer.PublicKey().Marshal(), 1)
	defer server.Close()

	knownHostsPath := filepath.Join(t.TempDir(), "known_hosts")
	statePath := writeTestDaemonState(t, server.URL)
	output, code, connectErr := captureStdout(t, func() (int, error) {
		return connectCommand(context.Background(), statePath, []string{
			"--accept-new", "--password=s3cr3t", "--save-password",
			"--known-hosts", knownHostsPath, "prod", "user@" + *host,
		})
	})
	if connectErr != nil || code != 0 {
		t.Fatalf("connect = %d, %v", code, connectErr)
	}
	if !strings.Contains(output, "(saved password)") {
		t.Fatalf("stdout = %q, want saved password marker after first-trust retry", output)
	}
}

func TestConnectCommandNonTTYRefusesUnknownHost(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	server, host := fakeHostKeyDaemon(t, control.HostKeyUnknown, key, 10)
	defer server.Close()

	knownHostsPath := filepath.Join(t.TempDir(), "known_hosts")
	statePath := writeTestDaemonState(t, server.URL)
	_, code, connectErr := captureStdout(t, func() (int, error) {
		return connectCommand(context.Background(), statePath, []string{
			"--known-hosts", knownHostsPath, "prod", "user@" + *host,
		})
	})
	if code != 1 || connectErr == nil {
		t.Fatalf("connect = %d, %v; want exit 1", code, connectErr)
	}
	if !strings.Contains(connectErr.Error(), "ssh-keyscan") {
		t.Fatalf("error lacks ssh-keyscan hint: %v", connectErr)
	}
	if _, err := os.Stat(knownHostsPath); !os.IsNotExist(err) {
		t.Fatalf("known_hosts written on refused connect (err = %v)", err)
	}
}

func TestConnectCommandRefusesMismatchWithKeygenHint(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	server, host := fakeHostKeyDaemon(t, control.HostKeyMismatch, key, 10)
	defer server.Close()

	statePath := writeTestDaemonState(t, server.URL)
	_, code, connectErr := captureStdout(t, func() (int, error) {
		return connectCommand(context.Background(), statePath, []string{"prod", "user@" + *host})
	})
	if code != 1 || connectErr == nil {
		t.Fatalf("connect = %d, %v; want exit 1", code, connectErr)
	}
	if !strings.Contains(connectErr.Error(), "ssh-keygen -R") {
		t.Fatalf("error lacks ssh-keygen hint: %v", connectErr)
	}
}

func TestConnectCommandAcceptNewWithInsecureExits2(t *testing.T) {
	statePath := writeTestDaemonState(t, "http://127.0.0.1:1")
	if code, err := connectCommand(context.Background(), statePath, []string{
		"--accept-new", "--insecure", "prod", "user@example.com",
	}); code != 2 || err == nil {
		t.Fatalf("connect = %d, %v; want exit 2", code, err)
	}
}

func TestConfirmHostKey(t *testing.T) {
	issue := control.HostKeyIssue{Fingerprint: "SHA256:abc123"}

	accepted, err := confirmHostKey(issue, func() (string, error) { return "yes\n", nil })
	if err != nil || !accepted {
		t.Fatalf("yes => accepted %v, err %v", accepted, err)
	}
	accepted, err = confirmHostKey(issue, func() (string, error) { return "SHA256:abc123\n", nil })
	if err != nil || !accepted {
		t.Fatalf("fingerprint => accepted %v, err %v", accepted, err)
	}
	accepted, err = confirmHostKey(issue, func() (string, error) { return "abc123\n", nil })
	if err != nil || !accepted {
		t.Fatalf("bare fingerprint => accepted %v, err %v", accepted, err)
	}
	accepted, err = confirmHostKey(issue, func() (string, error) { return "no\n", nil })
	if err != nil || accepted {
		t.Fatalf("no => accepted %v, err %v", accepted, err)
	}
	accepted, err = confirmHostKey(issue, func() (string, error) { return "maybe\n", nil })
	if err != nil || accepted {
		t.Fatalf("other => accepted %v, err %v", accepted, err)
	}
}
