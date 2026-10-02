package sshpool

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"

	"github.com/pkg/sftp"

	"sshell/internal/control"
)

const remoteResumeVersion = 1
const remoteResumeMarker = "sshell-upload-resume"

type remoteResumeMetadata struct {
	Marker   string `json:"marker"`
	Version  int    `json:"version"`
	SourceID string `json:"source_id"`
	Size     int64  `json:"size"`
}

func validateDownloadResumeRequest(req control.DownloadRequest) error {
	if !req.Resume {
		if req.ExpectedPrefixSHA256 != "" {
			return errors.New("expected prefix checksum requires resume mode")
		}
		return nil
	}
	if req.ResumeOffset == 0 {
		if req.ExpectedPrefixSHA256 != "" {
			return errors.New("expected prefix checksum requires a positive resume offset")
		}
		return nil
	}
	expected, err := hex.DecodeString(req.ExpectedPrefixSHA256)
	if err != nil || len(expected) != sha256.Size {
		return errors.New("expected prefix checksum must contain 64 hexadecimal characters")
	}
	return nil
}

func verifyDownloadResumePrefix(
	ctx context.Context,
	file *sftp.File,
	req control.DownloadRequest,
) error {
	if req.ResumeOffset == 0 {
		return nil
	}
	expected, _ := hex.DecodeString(req.ExpectedPrefixSHA256)
	hash := sha256.New()
	written, err := io.CopyN(hash, &contextReader{ctx: ctx, source: file}, req.ResumeOffset)
	if err != nil {
		return fmt.Errorf("hash remote file prefix: %w", err)
	}
	if written != req.ResumeOffset {
		return fmt.Errorf(
			"hash remote file prefix: expected %d bytes, received %d",
			req.ResumeOffset, written,
		)
	}
	if subtle.ConstantTimeCompare(hash.Sum(nil), expected) != 1 {
		return &control.ResumePrefixMismatchError{}
	}
	return nil
}

func validateUploadResumeRequest(req control.UploadRequest) error {
	if req.ResumeOffset < 0 || req.ResumeOffset > req.Size {
		return fmt.Errorf("resume offset must be between 0 and %d", req.Size)
	}
	if !req.Resume {
		if req.ResumeOffset != 0 {
			return errors.New("resume offset requires resume mode")
		}
		return nil
	}
	if len(req.SourceID) != 64 {
		return errors.New("resume source ID must contain 64 hexadecimal characters")
	}
	if _, err := hex.DecodeString(req.SourceID); err != nil {
		return errors.New("resume source ID must contain 64 hexadecimal characters")
	}
	return nil
}

func remoteResumePaths(remotePath string) (string, string) {
	sum := sha256.Sum256([]byte(remotePath))
	id := hex.EncodeToString(sum[:8])
	base := ".sshell-resume-" + id
	directory := path.Dir(remotePath)
	return path.Join(directory, base+".part"), path.Join(directory, base+".json")
}

func inspectRemoteResumeState(
	client *sftp.Client,
	partPath string,
	metadataPath string,
	sourceID string,
	size int64,
) (int64, bool, error) {
	partInfo, partExists, err := remoteLstat(client, partPath)
	if err != nil {
		return 0, false, fmt.Errorf("inspect remote resume file: %w", err)
	}
	metadataInfo, metadataExists, err := remoteLstat(client, metadataPath)
	if err != nil {
		return 0, false, fmt.Errorf("inspect remote resume metadata: %w", err)
	}
	if !partExists && !metadataExists {
		return 0, false, nil
	}
	if !metadataExists {
		return 0, false, fmt.Errorf(
			"%w: remote partial file %q has no matching metadata", ErrResumeState, partPath,
		)
	}
	if !metadataInfo.Mode().IsRegular() {
		return 0, false, fmt.Errorf("%w: remote metadata is not a regular file", ErrResumeState)
	}
	if metadataInfo.Size() > 64<<10 {
		return 0, false, fmt.Errorf("%w: remote metadata is too large", ErrResumeState)
	}
	metadata, err := readRemoteResumeMetadata(client, metadataPath)
	if err != nil {
		return 0, false, err
	}
	if metadata.Marker != remoteResumeMarker || metadata.Version != remoteResumeVersion {
		return 0, false, fmt.Errorf("%w: unrecognized remote metadata", ErrResumeState)
	}
	if !partExists {
		if err := client.Remove(metadataPath); err != nil && !os.IsNotExist(err) {
			return 0, false, fmt.Errorf("remove incomplete remote resume metadata: %w", err)
		}
		return 0, false, nil
	}
	if !partInfo.Mode().IsRegular() {
		return 0, false, fmt.Errorf("%w: remote partial path is not a regular file", ErrResumeState)
	}
	if metadata.SourceID != sourceID || metadata.Size != size || partInfo.Size() > size {
		if err := removeRemoteResumeState(client, partPath, metadataPath); err != nil {
			return 0, false, err
		}
		return 0, false, nil
	}
	return partInfo.Size(), true, nil
}

func remoteLstat(client *sftp.Client, target string) (os.FileInfo, bool, error) {
	info, err := client.Lstat(target)
	if err == nil {
		return info, true, nil
	}
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	return nil, false, err
}

func readRemoteResumeMetadata(
	client *sftp.Client,
	metadataPath string,
) (remoteResumeMetadata, error) {
	var metadata remoteResumeMetadata
	file, err := client.Open(metadataPath)
	if err != nil {
		return metadata, fmt.Errorf("open remote resume metadata: %w", err)
	}
	defer file.Close()
	decoder := json.NewDecoder(io.LimitReader(file, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&metadata); err != nil {
		return metadata, fmt.Errorf("%w: decode remote metadata: %v", ErrResumeState, err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return metadata, fmt.Errorf("%w: remote metadata contains trailing data", ErrResumeState)
	}
	return metadata, nil
}

func writeRemoteResumeMetadata(
	client *sftp.Client,
	metadataPath string,
	metadata remoteResumeMetadata,
) error {
	data, err := json.Marshal(metadata)
	if err != nil {
		return fmt.Errorf("encode remote resume metadata: %w", err)
	}
	file, err := client.OpenFile(metadataPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return fmt.Errorf("create remote resume metadata: %w", err)
	}
	written, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil || written != len(data) || closeErr != nil {
		_ = client.Remove(metadataPath)
		if writeErr != nil {
			return fmt.Errorf("write remote resume metadata: %w", writeErr)
		}
		if written != len(data) {
			return fmt.Errorf("write remote resume metadata: %w", io.ErrShortWrite)
		}
		return fmt.Errorf("close remote resume metadata: %w", closeErr)
	}
	return nil
}

func removeRemoteResumeState(client *sftp.Client, partPath, metadataPath string) error {
	if err := client.Remove(partPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale remote partial file: %w", err)
	}
	if err := client.Remove(metadataPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale remote resume metadata: %w", err)
	}
	return nil
}

func uploadResumableFile(
	ctx context.Context,
	client *sftp.Client,
	remotePath string,
	req control.UploadRequest,
	source io.Reader,
) (control.TransferResponse, error) {
	partPath, metadataPath := remoteResumePaths(remotePath)
	offset, prepared, err := inspectRemoteResumeState(
		client, partPath, metadataPath, req.SourceID, req.Size,
	)
	if err != nil {
		return control.TransferResponse{}, err
	}
	if offset != req.ResumeOffset {
		return control.TransferResponse{}, fmt.Errorf(
			"%w: remote offset is %d, requested offset is %d",
			ErrResumeState, offset, req.ResumeOffset,
		)
	}
	if !prepared {
		metadata := remoteResumeMetadata{
			Marker: remoteResumeMarker, Version: remoteResumeVersion,
			SourceID: req.SourceID, Size: req.Size,
		}
		if err := writeRemoteResumeMetadata(client, metadataPath, metadata); err != nil {
			return control.TransferResponse{}, err
		}
		file, err := client.OpenFile(partPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
		if err != nil {
			_ = client.Remove(metadataPath)
			return control.TransferResponse{}, fmt.Errorf("create remote partial file: %w", err)
		}
		if err := file.Close(); err != nil {
			return control.TransferResponse{}, fmt.Errorf("close remote partial file: %w", err)
		}
	}
	file, err := client.OpenFile(partPath, os.O_WRONLY)
	if err != nil {
		return control.TransferResponse{}, fmt.Errorf("open remote partial file: %w", err)
	}
	if req.ResumeOffset > 0 {
		actual, seekErr := file.Seek(req.ResumeOffset, io.SeekStart)
		if seekErr != nil || actual != req.ResumeOffset {
			_ = file.Close()
			if seekErr != nil {
				return control.TransferResponse{}, fmt.Errorf("seek remote partial file: %w", seekErr)
			}
			return control.TransferResponse{}, fmt.Errorf(
				"seek remote partial file returned offset %d, expected %d", actual, req.ResumeOffset,
			)
		}
	}
	remaining := req.Size - req.ResumeOffset
	_, copyErr := copyUpload(ctx, file, remaining, source)
	closeErr := file.Close()
	if copyErr != nil {
		return control.TransferResponse{}, copyErr
	}
	if closeErr != nil {
		return control.TransferResponse{}, fmt.Errorf("close remote partial file: %w", closeErr)
	}
	if err := installRemoteResumeFile(client, partPath, remotePath, req.Overwrite); err != nil {
		return control.TransferResponse{}, err
	}
	if err := client.Remove(metadataPath); err != nil && !os.IsNotExist(err) {
		return control.TransferResponse{}, fmt.Errorf("remove completed remote resume metadata: %w", err)
	}
	return control.TransferResponse{Path: remotePath, Bytes: req.Size}, nil
}

func installRemoteResumeFile(
	client *sftp.Client,
	partPath string,
	remotePath string,
	overwrite bool,
) error {
	if !overwrite {
		if _, err := client.Stat(remotePath); err == nil {
			return fmt.Errorf("%w: %s", ErrDestinationExists, remotePath)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("inspect remote destination: %w", err)
		}
		if err := client.Rename(partPath, remotePath); err != nil {
			return fmt.Errorf("install remote destination: %w", err)
		}
		return nil
	}
	if _, supported := client.HasExtension("posix-rename@openssh.com"); supported {
		if err := client.PosixRename(partPath, remotePath); err != nil {
			return fmt.Errorf("replace remote destination: %w", err)
		}
		return nil
	}
	if err := client.Remove(remotePath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove remote destination: %w", err)
	}
	if err := client.Rename(partPath, remotePath); err != nil {
		return fmt.Errorf("replace remote destination: %w", err)
	}
	return nil
}
