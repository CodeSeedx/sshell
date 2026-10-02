package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"sshell/internal/control"
	"sshell/internal/filelock"
)

const localResumeVersion = 1
const localResumeMarker = "sshell-download-resume"

type localResumeMetadata struct {
	Marker           string `json:"marker"`
	Version          int    `json:"version"`
	Connection       string `json:"connection"`
	RemotePath       string `json:"remote_path"`
	Size             int64  `json:"size"`
	ModifiedUnixNano int64  `json:"modified_unix_nano"`
}

func localResumeSourceID(info os.FileInfo, sourceName string) string {
	identity := fmt.Sprintf("%s\n%d\n%d", sourceName, info.Size(), info.ModTime().UnixNano())
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:])
}

func retainedResumeError(err error) error {
	return fmt.Errorf(
		"%w; partial data, if any, was retained; rerun the same command with --resume", err,
	)
}

func downloadResumableCommand(
	ctx context.Context,
	client *control.Client,
	source copyEndpoint,
	localPath string,
	timeoutSeconds int,
	overwrite bool,
) (int, error) {
	lockPath := localResumeBase(localPath) + ".lock"
	transferLock, acquired, err := filelock.Try(lockPath)
	if err != nil {
		return 1, fmt.Errorf("lock local resume state: %w", err)
	}
	if !acquired {
		return 1, fmt.Errorf("another resumable download is using destination %q", localPath)
	}
	defer transferLock.Close()
	return downloadResumableCommandLocked(
		ctx, client, source, localPath, timeoutSeconds, overwrite, true,
	)
}

func downloadResumableCommandLocked(
	ctx context.Context,
	client *control.Client,
	source copyEndpoint,
	localPath string,
	timeoutSeconds int,
	overwrite bool,
	allowMismatchRestart bool,
) (int, error) {
	info, err := client.RemoteFileInfo(ctx, control.DownloadRequest{
		Name: source.connection, RemotePath: source.path, TimeoutSeconds: timeoutSeconds,
	})
	if err != nil {
		return transferErrorResult(err)
	}
	metadata := localResumeMetadata{
		Marker: localResumeMarker, Version: localResumeVersion,
		Connection: source.connection, RemotePath: source.path,
		Size: info.Bytes, ModifiedUnixNano: info.ModifiedUnixNano,
	}
	partPath, metadataPath, resumeOffset, err := prepareLocalResumeState(localPath, metadata)
	if err != nil {
		return 1, err
	}
	prefixSHA256 := ""
	if resumeOffset > 0 {
		prefixSHA256, err = localPrefixSHA256(ctx, partPath, resumeOffset)
		if err != nil {
			return transferErrorResult(err)
		}
	}
	file, err := os.OpenFile(partPath, os.O_WRONLY, 0o600)
	if err != nil {
		return 1, fmt.Errorf("open local partial file: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
	}()
	if resumeOffset > 0 {
		if offset, err := file.Seek(resumeOffset, io.SeekStart); err != nil {
			return 1, fmt.Errorf("seek local partial file: %w", err)
		} else if offset != resumeOffset {
			return 1, fmt.Errorf(
				"seek local partial file returned offset %d, expected %d", offset, resumeOffset,
			)
		}
	}

	response := info
	progress := newTransferProgress("download", info.Bytes)
	progress.resumeFrom(resumeOffset)
	progress.start()
	// Always issue the download request even when the retained prefix already
	// covers the whole file: the daemon re-hashes the remote prefix on the same
	// handle before sending anything, which is what detects a same-size rewrite.
	response, err = client.DownloadFile(ctx, control.DownloadRequest{
		Name: source.connection, RemotePath: source.path, Resume: resumeOffset > 0,
		ResumeOffset: resumeOffset, ExpectedSize: info.Bytes,
		ExpectedModifiedUnixNano: info.ModifiedUnixNano,
		ExpectedPrefixSHA256:     prefixSHA256,
		TimeoutSeconds:           timeoutSeconds,
	}, file, progress.update)
	progress.finish(err == nil)
	if err != nil {
		var mismatchError *control.ResumePrefixMismatchError
		if resumeOffset > 0 && allowMismatchRestart && errors.As(err, &mismatchError) {
			if closeErr := file.Close(); closeErr != nil {
				return 1, fmt.Errorf("close mismatched local partial file: %w", closeErr)
			}
			closed = true
			if removeErr := removeLocalResumeState(partPath, metadataPath); removeErr != nil {
				return 1, removeErr
			}
			return downloadResumableCommandLocked(
				ctx, client, source, localPath, timeoutSeconds, overwrite, false,
			)
		}
		return transferErrorResult(retainedResumeError(err))
	}
	if err := file.Sync(); err != nil {
		return 1, retainedResumeError(fmt.Errorf("flush local partial file: %w", err))
	}
	if err := file.Close(); err != nil {
		return 1, retainedResumeError(fmt.Errorf("close local partial file: %w", err))
	}
	closed = true
	if err := installLocalFile(partPath, localPath, overwrite); err != nil {
		return 1, retainedResumeError(err)
	}
	if err := os.Remove(metadataPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 1, fmt.Errorf("remove local resume metadata: %w", err)
	}
	details := formatByteCount(response.Bytes)
	if resumeOffset > 0 {
		details += fmt.Sprintf(", resumed from %s", formatByteCount(resumeOffset))
	}
	fmt.Printf(
		"downloaded %s:%s -> %s (%s)\n",
		source.connection, response.Path, localPath, details,
	)
	return 0, nil
}

func prepareLocalResumeState(
	destination string,
	want localResumeMetadata,
) (string, string, int64, error) {
	partPath, metadataPath := localResumePaths(destination)
	partInfo, partExists, err := localLstat(partPath)
	if err != nil {
		return "", "", 0, fmt.Errorf("inspect local partial file: %w", err)
	}
	metadataInfo, metadataExists, err := localLstat(metadataPath)
	if err != nil {
		return "", "", 0, fmt.Errorf("inspect local resume metadata: %w", err)
	}
	if partExists && !metadataExists {
		return "", "", 0, fmt.Errorf(
			"local partial file %q has no matching sshell metadata; move or remove it first",
			partPath,
		)
	}
	if metadataExists {
		if !metadataInfo.Mode().IsRegular() {
			return "", "", 0, errors.New("local resume metadata is not a regular file")
		}
		if metadataInfo.Size() > 64<<10 {
			return "", "", 0, errors.New("local resume metadata is too large")
		}
		got, err := readLocalResumeMetadata(metadataPath)
		if err != nil {
			return "", "", 0, err
		}
		if got.Marker != localResumeMarker || got.Version != localResumeVersion {
			return "", "", 0, errors.New("local resume metadata is not recognized")
		}
		if !partExists {
			if err := os.Remove(metadataPath); err != nil {
				return "", "", 0, fmt.Errorf("remove incomplete local resume metadata: %w", err)
			}
			return initializeLocalResumeState(partPath, metadataPath, want)
		}
		if !partInfo.Mode().IsRegular() {
			return "", "", 0, errors.New("local partial path is not a regular file")
		}
		if !sameLocalResumeMetadata(got, want) || partInfo.Size() > want.Size {
			if err := removeLocalResumeState(partPath, metadataPath); err != nil {
				return "", "", 0, err
			}
			return initializeLocalResumeState(partPath, metadataPath, want)
		}
		return partPath, metadataPath, partInfo.Size(), nil
	}
	return initializeLocalResumeState(partPath, metadataPath, want)
}

func localResumePaths(destination string) (string, string) {
	base := localResumeBase(destination)
	return base + ".part", base + ".json"
}

func localResumeBase(destination string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(destination)))
	id := hex.EncodeToString(sum[:8])
	return filepath.Join(filepath.Dir(destination), ".sshell-resume-"+id)
}

func localPrefixSHA256(ctx context.Context, target string, size int64) (string, error) {
	file, err := os.Open(target)
	if err != nil {
		return "", fmt.Errorf("open local partial file for verification: %w", err)
	}
	defer file.Close()
	hash := sha256.New()
	written, err := io.CopyN(hash, &resumeContextReader{ctx: ctx, source: file}, size)
	if err != nil {
		return "", fmt.Errorf("hash local partial file: %w", err)
	}
	if written != size {
		return "", fmt.Errorf(
			"hash local partial file: expected %d bytes, read %d", size, written,
		)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

type resumeContextReader struct {
	ctx    context.Context
	source io.Reader
}

func (r *resumeContextReader) Read(data []byte) (int, error) {
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	default:
		return r.source.Read(data)
	}
}

func localLstat(target string) (os.FileInfo, bool, error) {
	info, err := os.Lstat(target)
	if err == nil {
		return info, true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	return nil, false, err
}

func readLocalResumeMetadata(target string) (localResumeMetadata, error) {
	var metadata localResumeMetadata
	file, err := os.Open(target)
	if err != nil {
		return metadata, fmt.Errorf("open local resume metadata: %w", err)
	}
	defer file.Close()
	decoder := json.NewDecoder(io.LimitReader(file, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&metadata); err != nil {
		return metadata, fmt.Errorf("decode local resume metadata: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return metadata, errors.New("local resume metadata contains trailing data")
	}
	return metadata, nil
}

func initializeLocalResumeState(
	partPath string,
	metadataPath string,
	metadata localResumeMetadata,
) (string, string, int64, error) {
	if err := writeLocalResumeMetadata(metadataPath, metadata); err != nil {
		return "", "", 0, err
	}
	file, err := os.OpenFile(partPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = os.Remove(metadataPath)
		return "", "", 0, fmt.Errorf("create local partial file: %w", err)
	}
	if err := file.Close(); err != nil {
		return "", "", 0, fmt.Errorf("close local partial file: %w", err)
	}
	return partPath, metadataPath, 0, nil
}

func writeLocalResumeMetadata(target string, metadata localResumeMetadata) error {
	data, err := json.Marshal(metadata)
	if err != nil {
		return fmt.Errorf("encode local resume metadata: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(target), ".sshell-resume-*.json.tmp")
	if err != nil {
		return fmt.Errorf("create local resume metadata: %w", err)
	}
	temporaryPath := temporary.Name()
	keep := true
	defer func() {
		_ = temporary.Close()
		if keep {
			_ = os.Remove(temporaryPath)
		}
	}()
	if err := temporary.Chmod(0o600); err != nil {
		return fmt.Errorf("protect local resume metadata: %w", err)
	}
	if _, err := temporary.Write(data); err != nil {
		return fmt.Errorf("write local resume metadata: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		return fmt.Errorf("flush local resume metadata: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close local resume metadata: %w", err)
	}
	if err := os.Rename(temporaryPath, target); err != nil {
		return fmt.Errorf("install local resume metadata: %w", err)
	}
	keep = false
	return nil
}

func sameLocalResumeMetadata(left, right localResumeMetadata) bool {
	return left.Marker == right.Marker && left.Version == right.Version &&
		left.Connection == right.Connection && left.RemotePath == right.RemotePath &&
		left.Size == right.Size && left.ModifiedUnixNano == right.ModifiedUnixNano
}

func removeLocalResumeState(partPath, metadataPath string) error {
	if err := os.Remove(partPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale local partial file: %w", err)
	}
	if err := os.Remove(metadataPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale local resume metadata: %w", err)
	}
	return nil
}
