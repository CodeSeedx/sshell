package sshpool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"sshell/internal/control"
)

var ErrDestinationExists = errors.New("destination already exists")
var ErrTransferActive = errors.New("another transfer is already active for this destination")
var ErrResumeState = errors.New("resume state is invalid")

type sftpResult struct {
	response control.TransferResponse
	err      error
}

type sftpOpenResult struct {
	client *sftp.Client
	err    error
}

func (m *Manager) UploadFile(
	parent context.Context,
	req control.UploadRequest,
	source io.Reader,
) (control.TransferResponse, error) {
	if source == nil {
		return control.TransferResponse{}, errors.New("upload source is required")
	}
	if req.Size < 0 {
		return control.TransferResponse{}, errors.New("file size cannot be negative")
	}
	if err := validateUploadResumeRequest(req); err != nil {
		return control.TransferResponse{}, err
	}
	conn, ctx, cancel, limit, err := m.fileTransferContext(
		parent, req.Name, req.RemotePath, req.TimeoutSeconds,
	)
	if err != nil {
		return control.TransferResponse{}, err
	}
	defer cancel()

	sourceName := path.Base(strings.ReplaceAll(req.SourceName, "\\", "/"))
	if sourceName == "" || sourceName == "." || sourceName == ".." || sourceName == "/" {
		return control.TransferResponse{}, errors.New("source file name is required")
	}
	response, err := conn.withSFTP(ctx, func(client *sftp.Client) (control.TransferResponse, error) {
		remotePath, err := resolveUploadPath(client, req.RemotePath, sourceName)
		if err != nil {
			return control.TransferResponse{}, err
		}
		transferKey := conn.target.User + "@" + conn.target.Address + "\x00" + remotePath
		if !m.beginTransfer(transferKey) {
			return control.TransferResponse{}, fmt.Errorf("%w: %s", ErrTransferActive, remotePath)
		}
		defer m.endTransfer(transferKey)
		if !req.Overwrite {
			if _, err := client.Stat(remotePath); err == nil {
				return control.TransferResponse{}, fmt.Errorf("%w: %s", ErrDestinationExists, remotePath)
			} else if !os.IsNotExist(err) {
				return control.TransferResponse{}, fmt.Errorf("inspect remote destination: %w", err)
			}
			if !req.Resume {
				return uploadNewFile(ctx, client, remotePath, req.Size, source)
			}
		}
		if req.Resume {
			return uploadResumableFile(ctx, client, remotePath, req, source)
		}
		return uploadReplacement(ctx, client, remotePath, req.Size, source)
	})
	return response, normalizeTransferError(err, ctx, limit)
}

func (m *Manager) PrepareUpload(
	parent context.Context,
	req control.UploadRequest,
) (control.UploadResumeResponse, error) {
	if req.Size < 0 {
		return control.UploadResumeResponse{}, errors.New("file size cannot be negative")
	}
	if !req.Resume {
		return control.UploadResumeResponse{}, errors.New("resume must be enabled")
	}
	if err := validateUploadResumeRequest(req); err != nil {
		return control.UploadResumeResponse{}, err
	}
	conn, ctx, cancel, limit, err := m.fileTransferContext(
		parent, req.Name, req.RemotePath, req.TimeoutSeconds,
	)
	if err != nil {
		return control.UploadResumeResponse{}, err
	}
	defer cancel()
	sourceName := path.Base(strings.ReplaceAll(req.SourceName, string(rune(92)), "/"))
	if sourceName == "" || sourceName == "." || sourceName == ".." || sourceName == "/" {
		return control.UploadResumeResponse{}, errors.New("source file name is required")
	}
	response, err := conn.withSFTP(ctx, func(client *sftp.Client) (control.TransferResponse, error) {
		remotePath, err := resolveUploadPath(client, req.RemotePath, sourceName)
		if err != nil {
			return control.TransferResponse{}, err
		}
		if !req.Overwrite {
			if _, err := client.Stat(remotePath); err == nil {
				return control.TransferResponse{}, fmt.Errorf("%w: %s", ErrDestinationExists, remotePath)
			} else if !os.IsNotExist(err) {
				return control.TransferResponse{}, fmt.Errorf("inspect remote destination: %w", err)
			}
		}
		transferKey := conn.target.User + "@" + conn.target.Address + "\x00" + remotePath
		if !m.beginTransfer(transferKey) {
			return control.TransferResponse{}, fmt.Errorf("%w: %s", ErrTransferActive, remotePath)
		}
		defer m.endTransfer(transferKey)
		partPath, metadataPath := remoteResumePaths(remotePath)
		offset, _, err := inspectRemoteResumeState(
			client, partPath, metadataPath, req.SourceID, req.Size,
		)
		if err != nil {
			return control.TransferResponse{}, err
		}
		return control.TransferResponse{Path: remotePath, Bytes: offset}, nil
	})
	if err != nil {
		return control.UploadResumeResponse{}, normalizeTransferError(err, ctx, limit)
	}
	return control.UploadResumeResponse{Path: response.Path, Offset: response.Bytes}, nil
}

func (m *Manager) RemoteFileInfo(
	parent context.Context,
	req control.DownloadRequest,
) (control.TransferResponse, error) {
	conn, ctx, cancel, limit, err := m.fileTransferContext(
		parent, req.Name, req.RemotePath, req.TimeoutSeconds,
	)
	if err != nil {
		return control.TransferResponse{}, err
	}
	defer cancel()
	response, err := conn.withSFTP(ctx, func(client *sftp.Client) (control.TransferResponse, error) {
		info, err := client.Stat(req.RemotePath)
		if err != nil {
			return control.TransferResponse{}, fmt.Errorf("inspect remote source: %w", err)
		}
		if !info.Mode().IsRegular() {
			return control.TransferResponse{}, fmt.Errorf("remote source %q is not a regular file", req.RemotePath)
		}
		return control.TransferResponse{
			Path: req.RemotePath, Bytes: info.Size(),
			ModifiedUnixNano: info.ModTime().UnixNano(),
		}, nil
	})
	if err != nil {
		return control.TransferResponse{}, normalizeTransferError(err, ctx, limit)
	}
	return response, nil
}

func (m *Manager) DownloadFile(
	parent context.Context,
	req control.DownloadRequest,
	destination io.Writer,
) (control.TransferResponse, error) {
	if destination == nil {
		return control.TransferResponse{}, errors.New("download destination is required")
	}
	if req.ResumeOffset < 0 {
		return control.TransferResponse{}, errors.New("resume offset cannot be negative")
	}
	if !req.Resume && req.ResumeOffset != 0 {
		return control.TransferResponse{}, errors.New("resume offset requires resume mode")
	}
	if err := validateDownloadResumeRequest(req); err != nil {
		return control.TransferResponse{}, err
	}
	conn, ctx, cancel, limit, err := m.fileTransferContext(
		parent, req.Name, req.RemotePath, req.TimeoutSeconds,
	)
	if err != nil {
		return control.TransferResponse{}, err
	}
	defer cancel()
	response, err := conn.withSFTP(ctx, func(client *sftp.Client) (control.TransferResponse, error) {
		transferKey := conn.target.User + "@" + conn.target.Address + "\x00" + req.RemotePath
		if !m.beginTransfer(transferKey) {
			return control.TransferResponse{}, fmt.Errorf("%w: %s", ErrTransferActive, req.RemotePath)
		}
		defer m.endTransfer(transferKey)
		file, err := client.Open(req.RemotePath)
		if err != nil {
			return control.TransferResponse{}, fmt.Errorf("open remote source: %w", err)
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return control.TransferResponse{}, fmt.Errorf("inspect remote source: %w", err)
		}
		if !info.Mode().IsRegular() {
			return control.TransferResponse{}, fmt.Errorf("remote source %q is not a regular file", req.RemotePath)
		}
		if req.Resume && (info.Size() != req.ExpectedSize ||
			info.ModTime().UnixNano() != req.ExpectedModifiedUnixNano) {
			return control.TransferResponse{}, errors.New("remote source changed before resumed download")
		}
		if req.ResumeOffset > info.Size() {
			return control.TransferResponse{}, fmt.Errorf(
				"resume offset %d exceeds remote file size %d", req.ResumeOffset, info.Size(),
			)
		}
		if err := verifyDownloadResumePrefix(ctx, file, req); err != nil {
			return control.TransferResponse{}, err
		}
		written, err := io.Copy(
			&contextWriter{ctx: ctx, destination: destination},
			&contextReader{ctx: ctx, source: file},
		)
		if err != nil {
			return control.TransferResponse{}, fmt.Errorf("download remote file: %w", err)
		}
		if written != info.Size()-req.ResumeOffset {
			return control.TransferResponse{}, fmt.Errorf(
				"remote file size changed during download: expected %d bytes, received %d",
				info.Size()-req.ResumeOffset, written,
			)
		}
		finalInfo, err := file.Stat()
		if err != nil {
			return control.TransferResponse{}, fmt.Errorf("reinspect remote source: %w", err)
		}
		if finalInfo.Size() != info.Size() || !finalInfo.ModTime().Equal(info.ModTime()) {
			return control.TransferResponse{}, errors.New("remote source changed during download")
		}
		return control.TransferResponse{
			Path: req.RemotePath, Bytes: info.Size(),
			ModifiedUnixNano: info.ModTime().UnixNano(),
		}, nil
	})
	return response, normalizeTransferError(err, ctx, limit)
}

func (m *Manager) fileTransferContext(
	parent context.Context,
	name string,
	remotePath string,
	timeoutSeconds int,
) (*connection, context.Context, context.CancelFunc, time.Duration, error) {
	if name == "" || remotePath == "" {
		return nil, nil, nil, 0, errors.New("connection name and remote path are required")
	}
	if timeoutSeconds < 0 || timeoutSeconds > 86400 {
		return nil, nil, nil, 0, errors.New("timeout must be between 0 and 86400 seconds")
	}
	m.mu.RLock()
	conn := m.connections[name]
	m.mu.RUnlock()
	if conn == nil {
		return nil, nil, nil, 0, fmt.Errorf("connection %q does not exist", name)
	}
	limit := time.Duration(timeoutSeconds) * time.Second
	if limit == 0 {
		ctx, cancel := context.WithCancel(parent)
		return conn, ctx, cancel, 0, nil
	}
	ctx, cancel := context.WithTimeout(parent, limit)
	return conn, ctx, cancel, limit, nil
}

func (c *connection) withSFTP(
	ctx context.Context,
	operation func(*sftp.Client) (control.TransferResponse, error),
) (control.TransferResponse, error) {
	sshClient, err := c.ensureClient(ctx)
	if err != nil {
		return control.TransferResponse{}, err
	}
	client, err := c.openSFTPClient(ctx, sshClient)
	if err != nil {
		return control.TransferResponse{}, err
	}

	c.mu.Lock()
	c.lastUsedAt = time.Now()
	c.mu.Unlock()

	result := make(chan sftpResult)
	go func() {
		response, operationErr := operation(client)
		select {
		case result <- sftpResult{response: response, err: operationErr}:
		case <-ctx.Done():
		}
		_ = client.Close()
	}()
	select {
	case completed := <-result:
		return completed.response, completed.err
	case <-ctx.Done():
		c.abandonClient(sshClient, ctx.Err())
		return control.TransferResponse{}, ctx.Err()
	}
}

func (c *connection) openSFTPClient(
	ctx context.Context,
	sshClient *ssh.Client,
) (*sftp.Client, error) {
	result := make(chan sftpOpenResult)
	go func() {
		client, err := sftp.NewClient(sshClient)
		select {
		case result <- sftpOpenResult{client: client, err: err}:
		case <-ctx.Done():
			if client != nil {
				_ = client.Close()
			}
		}
	}()
	select {
	case opened := <-result:
		if opened.err != nil {
			return nil, fmt.Errorf("open SFTP session: %w", opened.err)
		}
		return opened.client, nil
	case <-ctx.Done():
		c.abandonClient(sshClient, ctx.Err())
		return nil, ctx.Err()
	}
}

func resolveUploadPath(client *sftp.Client, remotePath, sourceName string) (string, error) {
	info, err := client.Stat(remotePath)
	if err == nil && info.IsDir() {
		return path.Join(remotePath, sourceName), nil
	}
	if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("inspect remote destination: %w", err)
	}
	return remotePath, nil
}

func uploadNewFile(
	ctx context.Context,
	client *sftp.Client,
	remotePath string,
	size int64,
	source io.Reader,
) (control.TransferResponse, error) {
	file, err := client.OpenFile(remotePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		if os.IsExist(err) {
			return control.TransferResponse{}, fmt.Errorf("%w: %s", ErrDestinationExists, remotePath)
		}
		return control.TransferResponse{}, fmt.Errorf("create remote destination: %w", err)
	}
	written, copyErr := copyUpload(ctx, file, size, source)
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil {
		_ = client.Remove(remotePath)
		if copyErr != nil {
			return control.TransferResponse{}, copyErr
		}
		return control.TransferResponse{}, fmt.Errorf("close remote destination: %w", closeErr)
	}
	return control.TransferResponse{Path: remotePath, Bytes: written}, nil
}

func uploadReplacement(
	ctx context.Context,
	client *sftp.Client,
	remotePath string,
	size int64,
	source io.Reader,
) (control.TransferResponse, error) {
	tempPath, file, err := createRemoteTemp(client, remotePath)
	if err != nil {
		return control.TransferResponse{}, err
	}
	removeTemp := true
	defer func() {
		if removeTemp {
			_ = client.Remove(tempPath)
		}
	}()
	written, copyErr := copyUpload(ctx, file, size, source)
	closeErr := file.Close()
	if copyErr != nil {
		return control.TransferResponse{}, copyErr
	}
	if closeErr != nil {
		return control.TransferResponse{}, fmt.Errorf("close remote temporary file: %w", closeErr)
	}
	if _, supported := client.HasExtension("posix-rename@openssh.com"); supported {
		if err := client.PosixRename(tempPath, remotePath); err != nil {
			return control.TransferResponse{}, fmt.Errorf("replace remote destination: %w", err)
		}
	} else {
		if err := client.Remove(remotePath); err != nil && !os.IsNotExist(err) {
			return control.TransferResponse{}, fmt.Errorf("remove remote destination: %w", err)
		}
		if err := client.Rename(tempPath, remotePath); err != nil {
			return control.TransferResponse{}, fmt.Errorf("replace remote destination: %w", err)
		}
	}
	removeTemp = false
	return control.TransferResponse{Path: remotePath, Bytes: written}, nil
}

func createRemoteTemp(client *sftp.Client, remotePath string) (string, *sftp.File, error) {
	for range 10 {
		random := make([]byte, 6)
		if _, err := rand.Read(random); err != nil {
			return "", nil, fmt.Errorf("generate remote temporary name: %w", err)
		}
		name := "." + path.Base(remotePath) + ".sshell-" + hex.EncodeToString(random) + ".part"
		tempPath := path.Join(path.Dir(remotePath), name)
		file, err := client.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
		if err == nil {
			return tempPath, file, nil
		}
		if !os.IsExist(err) {
			return "", nil, fmt.Errorf("create remote temporary file: %w", err)
		}
	}
	return "", nil, errors.New("could not create a unique remote temporary file")
}

func copyUpload(
	ctx context.Context,
	destination io.Writer,
	size int64,
	source io.Reader,
) (int64, error) {
	written, err := io.Copy(
		&contextWriter{ctx: ctx, destination: destination},
		&contextReader{ctx: ctx, source: source},
	)
	if err != nil {
		return written, fmt.Errorf("upload local file: %w", err)
	}
	if written != size {
		return written, fmt.Errorf("upload size changed: expected %d bytes, read %d", size, written)
	}
	return written, nil
}

func normalizeTransferError(err error, ctx context.Context, limit time.Duration) error {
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

type contextReader struct {
	ctx    context.Context
	source io.Reader
}

func (r *contextReader) Read(data []byte) (int, error) {
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	default:
		return r.source.Read(data)
	}
}

type contextWriter struct {
	ctx         context.Context
	destination io.Writer
}

func (w *contextWriter) Write(data []byte) (int, error) {
	select {
	case <-w.ctx.Done():
		return 0, w.ctx.Err()
	default:
		return w.destination.Write(data)
	}
}
