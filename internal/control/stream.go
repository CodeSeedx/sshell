package control

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

const (
	ExecStreamMediaType   = "application/vnd.sshell.exec-stream"
	FileStreamMediaType   = "application/vnd.sshell.file-stream"
	TreeStreamMediaType   = "application/vnd.sshell.tree-stream"
	FileSizeHeader        = "X-Sshell-File-Size"
	FileModifiedHeader    = "X-Sshell-File-Modified-Unix-Nano"
	TreeBytesHeader       = "X-Sshell-Tree-Bytes"
	TreeFilesHeader       = "X-Sshell-Tree-Files"
	TreeDirectoriesHeader = "X-Sshell-Tree-Directories"
	TreeSymlinksHeader    = "X-Sshell-Tree-Symlinks"
	maxFramePayload       = 64 << 10

	frameStdout          byte = 1
	frameStderr          byte = 2
	frameExit            byte = 3
	frameError           byte = 4
	frameTimeout         byte = 5
	frameCanceled        byte = 6
	frameTransferTimeout byte = 7
	frameResumeMismatch  byte = 8
)

type CommandTimeoutError struct {
	Limit time.Duration
}

type JobCanceledError struct{}

type FileTransferTimeoutError struct {
	Limit time.Duration
}

type ResumePrefixMismatchError struct{}

func (e *JobCanceledError) Error() string {
	return "background job was canceled"
}

func (e *FileTransferTimeoutError) Error() string {
	return fmt.Sprintf("file transfer timed out after %s", e.Limit)
}

func (e *ResumePrefixMismatchError) Error() string {
	return "remote file prefix no longer matches the retained partial download"
}

func (e *CommandTimeoutError) Error() string {
	return fmt.Sprintf("remote command timed out after %s", e.Limit)
}

type StreamEncoder struct {
	mu    sync.Mutex
	dst   io.Writer
	flush func()
}

type frameWriter struct {
	encoder *StreamEncoder
	kind    byte
}

func NewStreamEncoder(dst io.Writer, flush func()) *StreamEncoder {
	return &StreamEncoder{dst: dst, flush: flush}
}

func (e *StreamEncoder) Stdout() io.Writer {
	return frameWriter{encoder: e, kind: frameStdout}
}

func (e *StreamEncoder) Stderr() io.Writer {
	return frameWriter{encoder: e, kind: frameStderr}
}

func (e *StreamEncoder) Exit(code int) error {
	var payload [4]byte
	binary.BigEndian.PutUint32(payload[:], uint32(int32(code)))
	return e.writeFrame(frameExit, payload[:])
}

func (e *StreamEncoder) Error(err error) error {
	message := []byte(err.Error())
	if len(message) > maxFramePayload {
		message = message[:maxFramePayload]
	}
	return e.writeFrame(frameError, message)
}

func (e *StreamEncoder) Timeout(limit time.Duration) error {
	var payload [8]byte
	binary.BigEndian.PutUint64(payload[:], uint64(int64(limit)))
	return e.writeFrame(frameTimeout, payload[:])
}

func (e *StreamEncoder) Canceled() error {
	return e.writeFrame(frameCanceled, nil)
}

func (e *StreamEncoder) TransferTimeout(limit time.Duration) error {
	var payload [8]byte
	binary.BigEndian.PutUint64(payload[:], uint64(int64(limit)))
	return e.writeFrame(frameTransferTimeout, payload[:])
}

func (e *StreamEncoder) ResumeMismatch() error {
	return e.writeFrame(frameResumeMismatch, nil)
}

func (w frameWriter) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		size := len(data)
		if size > maxFramePayload {
			size = maxFramePayload
		}
		if err := w.encoder.writeFrame(w.kind, data[:size]); err != nil {
			return written, err
		}
		written += size
		data = data[size:]
	}
	return written, nil
}

func (e *StreamEncoder) writeFrame(kind byte, payload []byte) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	var header [5]byte
	header[0] = kind
	binary.BigEndian.PutUint32(header[1:], uint32(len(payload)))
	if err := writeFull(e.dst, header[:]); err != nil {
		return err
	}
	if err := writeFull(e.dst, payload); err != nil {
		return err
	}
	if e.flush != nil {
		e.flush()
	}
	return nil
}

func DecodeExecStream(src io.Reader, stdout, stderr io.Writer) (int, error) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	for {
		var header [5]byte
		if _, err := io.ReadFull(src, header[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return -1, errors.New("execution stream ended without an exit frame")
			}
			return -1, fmt.Errorf("read execution stream header: %w", err)
		}
		kind := header[0]
		length := binary.BigEndian.Uint32(header[1:])
		if length > maxFramePayload {
			return -1, fmt.Errorf("execution stream frame is too large: %d bytes", length)
		}

		switch kind {
		case frameStdout:
			if _, err := io.CopyN(stdout, src, int64(length)); err != nil {
				return -1, fmt.Errorf("read stdout frame: %w", err)
			}
		case frameStderr:
			if _, err := io.CopyN(stderr, src, int64(length)); err != nil {
				return -1, fmt.Errorf("read stderr frame: %w", err)
			}
		case frameExit:
			if length != 4 {
				return -1, fmt.Errorf("invalid exit frame length: %d", length)
			}
			var payload [4]byte
			if _, err := io.ReadFull(src, payload[:]); err != nil {
				return -1, fmt.Errorf("read exit frame: %w", err)
			}
			return int(int32(binary.BigEndian.Uint32(payload[:]))), nil
		case frameError:
			payload := make([]byte, length)
			if _, err := io.ReadFull(src, payload); err != nil {
				return -1, fmt.Errorf("read error frame: %w", err)
			}
			return -1, errors.New(string(payload))
		case frameTimeout:
			if length != 8 {
				return -1, fmt.Errorf("invalid timeout frame length: %d", length)
			}
			var payload [8]byte
			if _, err := io.ReadFull(src, payload[:]); err != nil {
				return -1, fmt.Errorf("read timeout frame: %w", err)
			}
			limit := time.Duration(int64(binary.BigEndian.Uint64(payload[:])))
			return -1, &CommandTimeoutError{Limit: limit}
		case frameCanceled:
			if length != 0 {
				return -1, fmt.Errorf("invalid canceled frame length: %d", length)
			}
			return -1, &JobCanceledError{}
		case frameTransferTimeout:
			if length != 8 {
				return -1, fmt.Errorf("invalid transfer timeout frame length: %d", length)
			}
			var payload [8]byte
			if _, err := io.ReadFull(src, payload[:]); err != nil {
				return -1, fmt.Errorf("read transfer timeout frame: %w", err)
			}
			limit := time.Duration(int64(binary.BigEndian.Uint64(payload[:])))
			return -1, &FileTransferTimeoutError{Limit: limit}
		case frameResumeMismatch:
			if length != 0 {
				return -1, fmt.Errorf("invalid resume mismatch frame length: %d", length)
			}
			return -1, &ResumePrefixMismatchError{}
		default:
			return -1, fmt.Errorf("unknown execution stream frame type: %d", kind)
		}
	}
}

func writeFull(dst io.Writer, data []byte) error {
	for len(data) > 0 {
		written, err := dst.Write(data)
		if err != nil {
			return err
		}
		if written == 0 {
			return io.ErrShortWrite
		}
		data = data[written:]
	}
	return nil
}
