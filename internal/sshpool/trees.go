package sshpool

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/pkg/sftp"

	"sshell/internal/control"
	"sshell/internal/filetree"
)

const maxTreeEntries = 100000

type treeSFTPResult struct {
	response control.TreeTransferResponse
	err      error
}

type remoteTreeEntry struct {
	relative   string
	fullPath   string
	info       os.FileInfo
	linkTarget string
}

func (m *Manager) UploadTree(
	parent context.Context,
	req control.TreeUploadRequest,
	archive io.Reader,
) (control.TreeTransferResponse, error) {
	if archive == nil {
		return control.TreeTransferResponse{}, errors.New("directory archive is required")
	}
	conn, ctx, cancel, limit, err := m.fileTransferContext(
		parent, req.Name, req.RemotePath, req.TimeoutSeconds,
	)
	if err != nil {
		return control.TreeTransferResponse{}, err
	}
	defer cancel()
	sourceName := path.Base(strings.ReplaceAll(req.SourceName, "\\", "/"))
	if sourceName == "" || sourceName == "." || sourceName == ".." || sourceName == "/" {
		return control.TreeTransferResponse{}, errors.New("source directory name is required")
	}
	response, err := conn.withSFTPTree(ctx, func(client *sftp.Client) (control.TreeTransferResponse, error) {
		target, exists, err := resolveTreeUploadTarget(client, req.RemotePath, sourceName)
		if err != nil {
			return control.TreeTransferResponse{}, err
		}
		if exists && !req.Overwrite {
			return control.TreeTransferResponse{}, fmt.Errorf("%w: %s", ErrDestinationExists, target)
		}
		transferKey := conn.target.User + "@" + conn.target.Address + "\x00" + target
		if !m.beginTransfer(transferKey) {
			return control.TreeTransferResponse{}, fmt.Errorf("%w: %s", ErrTransferActive, target)
		}
		defer m.endTransfer(transferKey)
		parentPath := path.Dir(target)
		parentInfo, err := client.Stat(parentPath)
		if err != nil {
			return control.TreeTransferResponse{}, fmt.Errorf("inspect remote parent: %w", err)
		}
		if !parentInfo.IsDir() {
			return control.TreeTransferResponse{}, fmt.Errorf("remote parent %q is not a directory", parentPath)
		}
		tempPath, err := createRemoteTempDirectory(client, target, "part")
		if err != nil {
			return control.TreeTransferResponse{}, err
		}
		keepTemp := true
		defer func() {
			if keepTemp {
				_ = removeRemoteTree(client, tempPath)
			}
		}()
		response, err := extractRemoteArchive(ctx, client, tempPath, archive)
		if err != nil {
			return control.TreeTransferResponse{}, err
		}
		response.Path = target
		if err := commitRemoteTree(client, tempPath, target, exists); err != nil {
			return control.TreeTransferResponse{}, err
		}
		keepTemp = false
		return response, nil
	})
	return response, normalizeTreeTransferError(err, ctx, limit)
}

func (m *Manager) RemoteTreeInfo(
	parent context.Context,
	req control.TreeDownloadRequest,
) (control.TreeTransferResponse, error) {
	if err := validateTreeDownloadRequest(req); err != nil {
		return control.TreeTransferResponse{}, err
	}
	conn, ctx, cancel, limit, err := m.fileTransferContext(
		parent, req.Name, req.RemotePath, req.TimeoutSeconds,
	)
	if err != nil {
		return control.TreeTransferResponse{}, err
	}
	defer cancel()
	response, err := conn.withSFTPTree(ctx, func(client *sftp.Client) (control.TreeTransferResponse, error) {
		_, response, err := scanRemoteTree(client, req)
		return response, err
	})
	return response, normalizeTreeTransferError(err, ctx, limit)
}

func (m *Manager) DownloadTree(
	parent context.Context,
	req control.TreeDownloadRequest,
	destination io.Writer,
) (control.TreeTransferResponse, error) {
	if destination == nil {
		return control.TreeTransferResponse{}, errors.New("directory archive destination is required")
	}
	if err := validateTreeDownloadRequest(req); err != nil {
		return control.TreeTransferResponse{}, err
	}
	conn, ctx, cancel, limit, err := m.fileTransferContext(
		parent, req.Name, req.RemotePath, req.TimeoutSeconds,
	)
	if err != nil {
		return control.TreeTransferResponse{}, err
	}
	defer cancel()
	response, err := conn.withSFTPTree(ctx, func(client *sftp.Client) (control.TreeTransferResponse, error) {
		transferKey := conn.target.User + "@" + conn.target.Address + "\x00" + req.RemotePath
		if !m.beginTransfer(transferKey) {
			return control.TreeTransferResponse{}, fmt.Errorf("%w: %s", ErrTransferActive, req.RemotePath)
		}
		defer m.endTransfer(transferKey)
		entries, response, err := scanRemoteTree(client, req)
		if err != nil {
			return control.TreeTransferResponse{}, err
		}
		writer := tar.NewWriter(&contextWriter{ctx: ctx, destination: destination})
		for _, entry := range entries {
			header, err := tar.FileInfoHeader(entry.info, entry.linkTarget)
			if err != nil {
				_ = writer.Close()
				return control.TreeTransferResponse{}, fmt.Errorf(
					"archive remote path %q: %w", entry.relative, err,
				)
			}
			header.Name = entry.relative
			if err := writer.WriteHeader(header); err != nil {
				_ = writer.Close()
				return control.TreeTransferResponse{}, fmt.Errorf("write directory archive header: %w", err)
			}
			if !entry.info.Mode().IsRegular() {
				continue
			}
			file, err := client.Open(entry.fullPath)
			if err != nil {
				_ = writer.Close()
				return control.TreeTransferResponse{}, fmt.Errorf(
					"open remote file %q: %w", entry.fullPath, err,
				)
			}
			_, copyErr := io.CopyN(writer, &contextReader{ctx: ctx, source: file}, entry.info.Size())
			closeErr := file.Close()
			if copyErr != nil {
				_ = writer.Close()
				return control.TreeTransferResponse{}, fmt.Errorf(
					"archive remote file %q: %w", entry.fullPath, copyErr,
				)
			}
			if closeErr != nil {
				_ = writer.Close()
				return control.TreeTransferResponse{}, fmt.Errorf(
					"close remote file %q: %w", entry.fullPath, closeErr,
				)
			}
		}
		if err := writer.Close(); err != nil {
			return control.TreeTransferResponse{}, fmt.Errorf("finish directory archive: %w", err)
		}
		return response, nil
	})
	return response, normalizeTreeTransferError(err, ctx, limit)
}

func (c *connection) withSFTPTree(
	ctx context.Context,
	operation func(*sftp.Client) (control.TreeTransferResponse, error),
) (control.TreeTransferResponse, error) {
	sshClient, err := c.ensureClient(ctx)
	if err != nil {
		return control.TreeTransferResponse{}, err
	}
	client, err := c.openSFTPClient(ctx, sshClient)
	if err != nil {
		return control.TreeTransferResponse{}, err
	}
	c.mu.Lock()
	c.lastUsedAt = time.Now()
	c.mu.Unlock()
	result := make(chan treeSFTPResult)
	go func() {
		response, operationErr := operation(client)
		select {
		case result <- treeSFTPResult{response: response, err: operationErr}:
		case <-ctx.Done():
		}
		_ = client.Close()
	}()
	select {
	case completed := <-result:
		return completed.response, completed.err
	case <-ctx.Done():
		c.abandonClient(sshClient, ctx.Err())
		return control.TreeTransferResponse{}, ctx.Err()
	}
}

func resolveTreeUploadTarget(
	client *sftp.Client,
	remotePath string,
	sourceName string,
) (string, bool, error) {
	info, err := client.Stat(remotePath)
	if err == nil {
		if info.IsDir() {
			target := path.Join(remotePath, sourceName)
			_, targetErr := client.Lstat(target)
			if targetErr == nil {
				return target, true, nil
			}
			if !os.IsNotExist(targetErr) {
				return "", false, fmt.Errorf("inspect remote destination: %w", targetErr)
			}
			return target, false, nil
		}
		return remotePath, true, nil
	}
	if !os.IsNotExist(err) {
		return "", false, fmt.Errorf("inspect remote destination: %w", err)
	}
	return remotePath, false, nil
}

func extractRemoteArchive(
	ctx context.Context,
	client *sftp.Client,
	root string,
	archive io.Reader,
) (control.TreeTransferResponse, error) {
	reader := tar.NewReader(&contextReader{ctx: ctx, source: archive})
	response := control.TreeTransferResponse{Directories: 1}
	kinds := make(map[string]byte)
	var directoryModes []struct {
		path string
		mode os.FileMode
	}
	entries := 0
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return control.TreeTransferResponse{}, fmt.Errorf("read directory archive: %w", err)
		}
		entries++
		if entries > maxTreeEntries {
			return control.TreeTransferResponse{}, fmt.Errorf(
				"directory archive exceeds %d entries", maxTreeEntries,
			)
		}
		relative, err := filetree.CleanRelative(header.Name)
		if err != nil {
			return control.TreeTransferResponse{}, fmt.Errorf("unsafe archive path %q: %w", header.Name, err)
		}
		if _, exists := kinds[relative]; exists {
			return control.TreeTransferResponse{}, fmt.Errorf("duplicate archive path %q", relative)
		}
		if parentIsSymlink(relative, kinds) {
			return control.TreeTransferResponse{}, fmt.Errorf(
				"archive path %q is nested below a symbolic link", relative,
			)
		}
		fullPath := path.Join(root, relative)
		if err := client.MkdirAll(path.Dir(fullPath)); err != nil {
			return control.TreeTransferResponse{}, fmt.Errorf("create remote parent directory: %w", err)
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := client.Mkdir(fullPath); err != nil && !os.IsExist(err) {
				return control.TreeTransferResponse{}, fmt.Errorf("create remote directory: %w", err)
			}
			kinds[relative] = tar.TypeDir
			response.Directories++
			directoryModes = append(directoryModes, struct {
				path string
				mode os.FileMode
			}{path: fullPath, mode: os.FileMode(header.Mode).Perm()})
		case tar.TypeReg, tar.TypeRegA:
			file, err := client.OpenFile(fullPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
			if err != nil {
				return control.TreeTransferResponse{}, fmt.Errorf("create remote file: %w", err)
			}
			written, copyErr := io.CopyN(
				&contextWriter{ctx: ctx, destination: file}, reader, header.Size,
			)
			closeErr := file.Close()
			if copyErr != nil {
				return control.TreeTransferResponse{}, fmt.Errorf("extract remote file: %w", copyErr)
			}
			if closeErr != nil {
				return control.TreeTransferResponse{}, fmt.Errorf("close remote file: %w", closeErr)
			}
			if err := client.Chmod(fullPath, os.FileMode(header.Mode).Perm()); err != nil {
				return control.TreeTransferResponse{}, fmt.Errorf("set remote file mode: %w", err)
			}
			if !header.ModTime.IsZero() {
				if err := client.Chtimes(fullPath, header.ModTime, header.ModTime); err != nil {
					return control.TreeTransferResponse{}, fmt.Errorf("set remote file time: %w", err)
				}
			}
			kinds[relative] = tar.TypeReg
			response.Files++
			response.Bytes += written
		case tar.TypeSymlink:
			target, err := filetree.CleanSymlinkTarget(relative, header.Linkname)
			if err != nil {
				return control.TreeTransferResponse{}, fmt.Errorf(
					"unsafe symbolic link %q: %w", relative, err,
				)
			}
			if err := client.Symlink(target, fullPath); err != nil {
				return control.TreeTransferResponse{}, fmt.Errorf("create remote symbolic link: %w", err)
			}
			kinds[relative] = tar.TypeSymlink
			response.Symlinks++
		default:
			return control.TreeTransferResponse{}, fmt.Errorf(
				"unsupported archive entry type %d for %q", header.Typeflag, relative,
			)
		}
	}
	for index := len(directoryModes) - 1; index >= 0; index-- {
		if err := client.Chmod(directoryModes[index].path, directoryModes[index].mode); err != nil {
			return control.TreeTransferResponse{}, fmt.Errorf("set remote directory mode: %w", err)
		}
	}
	return response, nil
}

func validateTreeDownloadRequest(req control.TreeDownloadRequest) error {
	if err := filetree.ValidateLinkStrategy(req.Links); err != nil {
		return err
	}
	if err := filetree.ValidatePatterns(req.Excludes); err != nil {
		return fmt.Errorf("invalid exclude pattern: %w", err)
	}
	return nil
}

func scanRemoteTree(
	client *sftp.Client,
	req control.TreeDownloadRequest,
) ([]remoteTreeEntry, control.TreeTransferResponse, error) {
	rootInfo, err := client.Lstat(req.RemotePath)
	if err != nil {
		return nil, control.TreeTransferResponse{}, fmt.Errorf("inspect remote directory: %w", err)
	}
	if !rootInfo.IsDir() {
		return nil, control.TreeTransferResponse{}, fmt.Errorf(
			"remote source %q is not a directory", req.RemotePath,
		)
	}
	response := control.TreeTransferResponse{
		Path: req.RemotePath, Directories: 1,
	}
	entries := make([]remoteTreeEntry, 0)
	var walk func(string, string) error
	walk = func(fullPath, relative string) error {
		children, err := client.ReadDir(fullPath)
		if err != nil {
			return fmt.Errorf("read remote directory %q: %w", fullPath, err)
		}
		sort.Slice(children, func(i, j int) bool {
			return children[i].Name() < children[j].Name()
		})
		for _, child := range children {
			childRelative := child.Name()
			if relative != "" {
				childRelative = path.Join(relative, child.Name())
			}
			if filetree.MatchExcluded(childRelative, req.Excludes) {
				continue
			}
			if len(entries) >= maxTreeEntries {
				return fmt.Errorf("remote directory exceeds %d entries", maxTreeEntries)
			}
			childPath := path.Join(fullPath, child.Name())
			info, err := client.Lstat(childPath)
			if err != nil {
				return fmt.Errorf("inspect remote path %q: %w", childPath, err)
			}
			entry := remoteTreeEntry{
				relative: childRelative, fullPath: childPath, info: info,
			}
			switch {
			case info.Mode()&os.ModeSymlink != 0:
				if req.Links == filetree.LinksSkip {
					continue
				}
				target, err := client.ReadLink(childPath)
				if err != nil {
					return fmt.Errorf("read remote symbolic link %q: %w", childPath, err)
				}
				target, err = filetree.CleanSymlinkTarget(childRelative, target)
				if err != nil {
					return fmt.Errorf("unsafe remote symbolic link %q: %w", childPath, err)
				}
				entry.linkTarget = target
				response.Symlinks++
			case info.IsDir():
				response.Directories++
			case info.Mode().IsRegular():
				response.Files++
				response.Bytes += info.Size()
			default:
				return fmt.Errorf("remote path %q has an unsupported file type", childPath)
			}
			entries = append(entries, entry)
			if info.IsDir() {
				if err := walk(childPath, childRelative); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(req.RemotePath, ""); err != nil {
		return nil, control.TreeTransferResponse{}, err
	}
	return entries, response, nil
}

func parentIsSymlink(relative string, kinds map[string]byte) bool {
	parent := path.Dir(relative)
	for parent != "." && parent != "/" {
		if kinds[parent] == tar.TypeSymlink {
			return true
		}
		parent = path.Dir(parent)
	}
	return false
}

func createRemoteTempDirectory(
	client *sftp.Client,
	target string,
	suffix string,
) (string, error) {
	for range 10 {
		random := make([]byte, 6)
		if _, err := rand.Read(random); err != nil {
			return "", fmt.Errorf("generate remote temporary name: %w", err)
		}
		name := "." + path.Base(target) + ".sshell-" + hex.EncodeToString(random) + "." + suffix
		tempPath := path.Join(path.Dir(target), name)
		if err := client.Mkdir(tempPath); err == nil {
			return tempPath, nil
		} else if !os.IsExist(err) {
			return "", fmt.Errorf("create remote temporary directory: %w", err)
		}
	}
	return "", errors.New("could not create a unique remote temporary directory")
}

func commitRemoteTree(client *sftp.Client, tempPath, target string, targetExists bool) error {
	if !targetExists {
		if err := client.Rename(tempPath, target); err != nil {
			return fmt.Errorf("install remote directory: %w", err)
		}
		return nil
	}
	backupPath, err := unusedRemotePath(client, target, "backup")
	if err != nil {
		return err
	}
	if err := client.Rename(target, backupPath); err != nil {
		return fmt.Errorf("prepare remote directory replacement: %w", err)
	}
	if err := client.Rename(tempPath, target); err != nil {
		_ = client.Rename(backupPath, target)
		return fmt.Errorf("install remote directory: %w", err)
	}
	if err := removeRemoteTree(client, backupPath); err != nil {
		return fmt.Errorf("remove replaced remote directory: %w", err)
	}
	return nil
}

func unusedRemotePath(client *sftp.Client, target, suffix string) (string, error) {
	for range 10 {
		random := make([]byte, 6)
		if _, err := rand.Read(random); err != nil {
			return "", fmt.Errorf("generate remote backup name: %w", err)
		}
		name := "." + path.Base(target) + ".sshell-" + hex.EncodeToString(random) + "." + suffix
		candidate := path.Join(path.Dir(target), name)
		if _, err := client.Lstat(candidate); os.IsNotExist(err) {
			return candidate, nil
		} else if err != nil {
			return "", fmt.Errorf("inspect remote backup path: %w", err)
		}
	}
	return "", errors.New("could not create a unique remote backup path")
}

func removeRemoteTree(client *sftp.Client, target string) error {
	info, err := client.Lstat(target)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return client.Remove(target)
	}
	children, err := client.ReadDir(target)
	if err != nil {
		return err
	}
	for _, child := range children {
		if err := removeRemoteTree(client, path.Join(target, child.Name())); err != nil {
			return err
		}
	}
	return client.RemoveDirectory(target)
}

func normalizeTreeTransferError(
	err error,
	ctx context.Context,
	limit time.Duration,
) error {
	if err == nil {
		return nil
	}
	if limit > 0 && errors.Is(err, context.DeadlineExceeded) {
		return &control.FileTransferTimeoutError{Limit: limit}
	}
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return ctx.Err()
	}
	return err
}
