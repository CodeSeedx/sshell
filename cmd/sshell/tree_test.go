package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"sshell/internal/filetree"
)

func TestExtractLocalTreeRejectsPathEscape(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	if err := os.Mkdir(root, 0o700); err != nil {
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

	_, err := extractLocalTreeArchive(
		context.Background(), &archive, root, filetree.LinksSkip,
		newTransferProgress("test", 6),
	)
	if err == nil {
		t.Fatal("unsafe archive extraction succeeded")
	}
	if _, statErr := os.Stat(filepath.Join(parent, "escape.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("archive escaped extraction root: %v", statErr)
	}
}

func TestLocalTreeArchivePreservesSafeRelativeSymlink(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(root, "sub", "link")
	if err := os.Symlink(filepath.Join("..", "file.txt"), linkPath); err != nil {
		t.Skipf("symbolic links are not available: %v", err)
	}

	info, err := scanLocalTree(root, nil, filetree.LinksPreserve)
	if err != nil {
		t.Fatal(err)
	}
	if info.Symlinks != 1 || info.Files != 1 {
		t.Fatalf("tree info = %#v", info)
	}
	var archive bytes.Buffer
	if err := writeLocalTreeArchive(
		context.Background(), root, nil, filetree.LinksPreserve, &archive,
		newTransferProgress("test", info.Bytes),
	); err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(&archive)
	found := false
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Name == "sub/link" {
			found = true
			if header.Typeflag != tar.TypeSymlink || header.Linkname != "../file.txt" {
				t.Fatalf("link header = %#v", header)
			}
		}
	}
	if !found {
		t.Fatal("symbolic link was not archived")
	}
}

func TestValidateRecursiveOptions(t *testing.T) {
	if err := validateRecursiveOptions(false, filetree.LinksPreserve, nil); err != nil {
		t.Fatalf("--links without -r rejected: %v", err)
	}
	if err := validateRecursiveOptions(true, "follow", nil); err == nil {
		t.Fatal("invalid link strategy succeeded")
	}
	if err := validateRecursiveOptions(true, filetree.LinksSkip, []string{"["}); err == nil {
		t.Fatal("invalid exclude pattern succeeded")
	}
}
