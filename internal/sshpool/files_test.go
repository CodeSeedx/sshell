package sshpool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sshell/internal/control"
)

func TestManagerUploadsAndDownloadsFiles(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "incoming"), 0o755); err != nil {
		t.Fatal(err)
	}
	address, stop := startTestSSHServerWithSFTP(t, root)
	defer stop()

	manager := NewManager()
	defer manager.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := manager.Connect(ctx, control.ConnectRequest{
		Name: "test", Target: "tester@" + address, Password: "unused", Insecure: true,
	}); err != nil {
		t.Fatal(err)
	}

	upload := control.UploadRequest{
		Name: "test", RemotePath: "incoming", SourceName: "artifact.txt", Size: 5,
	}
	response, err := manager.UploadFile(ctx, upload, bytes.NewBufferString("first"))
	if err != nil {
		t.Fatal(err)
	}
	if response.Path != "incoming/artifact.txt" || response.Bytes != 5 {
		t.Fatalf("upload response = %#v", response)
	}
	uploadedPath := filepath.Join(root, "incoming", "artifact.txt")
	data, err := os.ReadFile(uploadedPath)
	if err != nil || string(data) != "first" {
		t.Fatalf("uploaded file = %q, %v", data, err)
	}

	_, err = manager.UploadFile(ctx, upload, bytes.NewBufferString("other"))
	if !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("second upload error = %v, want ErrDestinationExists", err)
	}
	upload.Overwrite = true
	upload.Size = 6
	response, err = manager.UploadFile(ctx, upload, bytes.NewBufferString("second"))
	if err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(uploadedPath)
	if err != nil || string(data) != "second" || response.Bytes != 6 {
		t.Fatalf("replaced file = %q, response=%#v, err=%v", data, response, err)
	}

	size, err := manager.RemoteFileInfo(ctx, control.DownloadRequest{
		Name: "test", RemotePath: "incoming/artifact.txt",
	})
	if err != nil || size.Bytes != 6 {
		t.Fatalf("RemoteFileInfo = %#v, %v", size, err)
	}
	var downloaded bytes.Buffer
	response, err = manager.DownloadFile(ctx, control.DownloadRequest{
		Name: "test", RemotePath: "incoming/artifact.txt",
	}, &downloaded)
	if err != nil {
		t.Fatal(err)
	}
	if downloaded.String() != "second" || response.Bytes != 6 {
		t.Fatalf("download = %q, response=%#v", downloaded.String(), response)
	}
}

func TestIncompleteUploadRemovesPartialDestination(t *testing.T) {
	root := t.TempDir()
	address, stop := startTestSSHServerWithSFTP(t, root)
	defer stop()
	manager := NewManager()
	defer manager.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := manager.Connect(ctx, control.ConnectRequest{
		Name: "test", Target: "tester@" + address, Password: "unused", Insecure: true,
	}); err != nil {
		t.Fatal(err)
	}

	_, err := manager.UploadFile(ctx, control.UploadRequest{
		Name: "test", RemotePath: "partial.txt", SourceName: "partial.txt", Size: 10,
	}, bytes.NewBufferString("short"))
	if err == nil {
		t.Fatal("incomplete upload succeeded")
	}
	if _, statErr := os.Stat(filepath.Join(root, "partial.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("partial destination remains: %v", statErr)
	}
}

func TestManagerResumesInterruptedUpload(t *testing.T) {
	root := t.TempDir()
	address, stop := startTestSSHServerWithSFTP(t, root)
	defer stop()
	manager := NewManager()
	defer manager.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := manager.Connect(ctx, control.ConnectRequest{
		Name: "test", Target: "tester@" + address, Password: "unused", Insecure: true,
	}); err != nil {
		t.Fatal(err)
	}

	request := control.UploadRequest{
		Name: "test", RemotePath: "artifact.bin", SourceName: "artifact.bin",
		Size: 7, Resume: true, SourceID: strings.Repeat("a", 64),
	}
	status, err := manager.PrepareUpload(ctx, request)
	if err != nil || status.Offset != 0 || status.Path != "artifact.bin" {
		t.Fatalf("initial resume status = %#v, %v", status, err)
	}
	if _, err := manager.UploadFile(ctx, request, strings.NewReader("pay")); err == nil {
		t.Fatal("short resumable upload succeeded")
	}
	status, err = manager.PrepareUpload(ctx, request)
	if err != nil || status.Offset != 3 {
		t.Fatalf("resume status after interruption = %#v, %v", status, err)
	}
	request.ResumeOffset = status.Offset
	response, err := manager.UploadFile(ctx, request, strings.NewReader("load"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, "artifact.bin"))
	if err != nil || string(data) != "payload" || response.Bytes != 7 {
		t.Fatalf("resumed upload = %q, response=%#v, err=%v", data, response, err)
	}
	matches, err := filepath.Glob(filepath.Join(root, ".sshell-resume-*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("remote resume files after success = %v, %v", matches, err)
	}
}

func TestManagerDiscardsResumeStateForChangedUploadSource(t *testing.T) {
	root := t.TempDir()
	address, stop := startTestSSHServerWithSFTP(t, root)
	defer stop()
	manager := NewManager()
	defer manager.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := manager.Connect(ctx, control.ConnectRequest{
		Name: "test", Target: "tester@" + address, Password: "unused", Insecure: true,
	}); err != nil {
		t.Fatal(err)
	}

	request := control.UploadRequest{
		Name: "test", RemotePath: "changed.bin", SourceName: "changed.bin",
		Size: 7, Resume: true, SourceID: strings.Repeat("a", 64),
	}
	if _, err := manager.UploadFile(ctx, request, strings.NewReader("old")); err == nil {
		t.Fatal("short resumable upload succeeded")
	}
	request.SourceID = strings.Repeat("b", 64)
	status, err := manager.PrepareUpload(ctx, request)
	if err != nil || status.Offset != 0 {
		t.Fatalf("changed-source resume status = %#v, %v", status, err)
	}
	matches, err := filepath.Glob(filepath.Join(root, ".sshell-resume-*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("stale remote resume files = %v, %v", matches, err)
	}
}

func TestManagerDownloadsFromResumeOffset(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "artifact.bin"), []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	address, stop := startTestSSHServerWithSFTP(t, root)
	defer stop()
	manager := NewManager()
	defer manager.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := manager.Connect(ctx, control.ConnectRequest{
		Name: "test", Target: "tester@" + address, Password: "unused", Insecure: true,
	}); err != nil {
		t.Fatal(err)
	}
	info, err := manager.RemoteFileInfo(ctx, control.DownloadRequest{
		Name: "test", RemotePath: "artifact.bin",
	})
	if err != nil {
		t.Fatal(err)
	}
	prefix := sha256.Sum256([]byte("pay"))
	var remainder bytes.Buffer
	response, err := manager.DownloadFile(ctx, control.DownloadRequest{
		Name: "test", RemotePath: "artifact.bin", Resume: true, ResumeOffset: 3,
		ExpectedSize: info.Bytes, ExpectedModifiedUnixNano: info.ModifiedUnixNano,
		ExpectedPrefixSHA256: hex.EncodeToString(prefix[:]),
	}, &remainder)
	if err != nil {
		t.Fatal(err)
	}
	if remainder.String() != "load" || response.Bytes != 7 ||
		response.ModifiedUnixNano != info.ModifiedUnixNano {
		t.Fatalf("resumed download = %q, response=%#v", remainder.String(), response)
	}
}

func TestManagerRejectsResumeWhenRemotePrefixChanged(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "artifact.bin"), []byte("newload"), 0o600); err != nil {
		t.Fatal(err)
	}
	address, stop := startTestSSHServerWithSFTP(t, root)
	defer stop()
	manager := NewManager()
	defer manager.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := manager.Connect(ctx, control.ConnectRequest{
		Name: "test", Target: "tester@" + address, Password: "unused", Insecure: true,
	}); err != nil {
		t.Fatal(err)
	}
	info, err := manager.RemoteFileInfo(ctx, control.DownloadRequest{
		Name: "test", RemotePath: "artifact.bin",
	})
	if err != nil {
		t.Fatal(err)
	}
	oldPrefix := sha256.Sum256([]byte("pay"))
	var remainder bytes.Buffer
	_, err = manager.DownloadFile(ctx, control.DownloadRequest{
		Name: "test", RemotePath: "artifact.bin", Resume: true, ResumeOffset: 3,
		ExpectedSize: info.Bytes, ExpectedModifiedUnixNano: info.ModifiedUnixNano,
		ExpectedPrefixSHA256: hex.EncodeToString(oldPrefix[:]),
	}, &remainder)
	var mismatchError *control.ResumePrefixMismatchError
	if !errors.As(err, &mismatchError) {
		t.Fatalf("error = %#v, want ResumePrefixMismatchError", err)
	}
	if remainder.Len() != 0 {
		t.Fatalf("download wrote bytes before checking the prefix: %q", remainder.String())
	}
}

func TestSFTPHandshakeHonorsTransferTimeout(t *testing.T) {
	address, stop := startTestSSHServerWithSFTP(t, blockedSFTPRoot)
	defer stop()
	manager := NewManager()
	defer manager.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := manager.Connect(ctx, control.ConnectRequest{
		Name: "test", Target: "tester@" + address, Password: "unused", Insecure: true,
	}); err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	_, err := manager.RemoteFileInfo(context.Background(), control.DownloadRequest{
		Name: "test", RemotePath: "blocked", TimeoutSeconds: 1,
	})
	var timeoutError *control.FileTransferTimeoutError
	if !errors.As(err, &timeoutError) || timeoutError.Limit != time.Second {
		t.Fatalf("error = %#v", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("timed out after %s, want a bounded return", elapsed)
	}
}
