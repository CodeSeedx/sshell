package sshpool

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"sshell/internal/control"
	"sshell/internal/filetree"
)

func TestManagerUploadsReplacesAndDownloadsDirectory(t *testing.T) {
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

	first := testTreeArchive(t, map[string]string{
		"README.md": "hello", "sub/data.txt": "payload",
	})
	response, err := manager.UploadTree(ctx, control.TreeUploadRequest{
		Name: "test", RemotePath: "incoming", SourceName: "project",
	}, bytes.NewReader(first))
	if err != nil {
		t.Fatal(err)
	}
	if response.Path != "incoming/project" || response.Bytes != 12 ||
		response.Files != 2 || response.Directories != 2 {
		t.Fatalf("upload response = %#v", response)
	}
	data, err := os.ReadFile(filepath.Join(root, "incoming", "project", "sub", "data.txt"))
	if err != nil || string(data) != "payload" {
		t.Fatalf("uploaded file = %q, %v", data, err)
	}

	_, err = manager.UploadTree(ctx, control.TreeUploadRequest{
		Name: "test", RemotePath: "incoming", SourceName: "project",
	}, bytes.NewReader(first))
	if !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("duplicate tree upload error = %v", err)
	}

	second := testTreeArchive(t, map[string]string{
		"new.txt": "replacement", "debug.log": "excluded",
	})
	response, err = manager.UploadTree(ctx, control.TreeUploadRequest{
		Name: "test", RemotePath: "incoming", SourceName: "project", Overwrite: true,
	}, bytes.NewReader(second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "incoming", "project", "README.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old tree entry remains: %v", err)
	}

	request := control.TreeDownloadRequest{
		Name: "test", RemotePath: "incoming/project",
		Excludes: []string{"*.log"}, Links: filetree.LinksSkip,
	}
	info, err := manager.RemoteTreeInfo(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if info.Bytes != 11 || info.Files != 1 || info.Directories != 1 {
		t.Fatalf("tree info = %#v", info)
	}
	var archive bytes.Buffer
	response, err = manager.DownloadTree(ctx, request, &archive)
	if err != nil {
		t.Fatal(err)
	}
	if !sameTreeTransferStatsForTest(response, info) {
		t.Fatalf("download response = %#v, info = %#v", response, info)
	}
	entries := readTestTreeArchive(t, archive.Bytes())
	if len(entries) != 1 || entries["new.txt"] != "replacement" {
		t.Fatalf("downloaded archive = %#v", entries)
	}
}

func TestTreeUploadRejectsArchivePathEscapeAndCleansTemporaryTree(t *testing.T) {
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

	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	if err := writer.WriteHeader(&tar.Header{
		Name: "../escape.txt", Mode: 0o600, Size: 6, Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(writer, "escape")
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	_, err := manager.UploadTree(ctx, control.TreeUploadRequest{
		Name: "test", RemotePath: "unsafe", SourceName: "unsafe",
	}, &archive)
	if err == nil || !strings.Contains(err.Error(), "unsafe archive path") {
		t.Fatalf("upload error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "escape.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("archive escaped root: %v", err)
	}
	matches, err := filepath.Glob(filepath.Join(root, ".unsafe.sshell-*.part"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("temporary trees = %v, %v", matches, err)
	}
}

func testTreeArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	directories := make(map[string]bool)
	for name := range files {
		directory := filepath.ToSlash(filepath.Dir(name))
		for directory != "." && directory != "/" {
			directories[directory] = true
			directory = filepath.ToSlash(filepath.Dir(directory))
		}
	}
	directoryNames := make([]string, 0, len(directories))
	for name := range directories {
		directoryNames = append(directoryNames, name)
	}
	sort.Strings(directoryNames)
	for _, name := range directoryNames {
		if err := writer.WriteHeader(&tar.Header{
			Name: name, Mode: 0o755, Typeflag: tar.TypeDir,
		}); err != nil {
			t.Fatal(err)
		}
	}
	fileNames := make([]string, 0, len(files))
	for name := range files {
		fileNames = append(fileNames, name)
	}
	sort.Strings(fileNames)
	for _, name := range fileNames {
		content := files[name]
		if err := writer.WriteHeader(&tar.Header{
			Name: name, Mode: 0o600, Size: int64(len(content)), Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(writer, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

func readTestTreeArchive(t *testing.T, data []byte) map[string]string {
	t.Helper()
	entries := make(map[string]string)
	reader := tar.NewReader(bytes.NewReader(data))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return entries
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
		entries[header.Name] = string(content)
	}
}

func sameTreeTransferStatsForTest(
	left control.TreeTransferResponse,
	right control.TreeTransferResponse,
) bool {
	return left.Bytes == right.Bytes && left.Files == right.Files &&
		left.Directories == right.Directories && left.Symlinks == right.Symlinks
}
