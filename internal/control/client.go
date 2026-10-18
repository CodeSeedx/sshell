package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type ProgressFunc func(transferred, total int64)
type TreeMetadataFunc func(TreeTransferResponse)

type DestinationExistsError struct {
	Path string
}

type TransferActiveError struct {
	Path string
}

type DaemonUpgradeRequiredError struct{}

func (e *DestinationExistsError) Error() string {
	return fmt.Sprintf("destination %q already exists", e.Path)
}

func (e *TransferActiveError) Error() string {
	return fmt.Sprintf("another transfer is already active for destination %q", e.Path)
}

func (e *DaemonUpgradeRequiredError) Error() string {
	return "running daemon does not support resumable transfers; run `sshell stop` and retry"
}

type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

func NewClient(state DaemonState) *Client {
	transport := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   2 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}
	return &Client{
		baseURL: "http://" + state.Address,
		token:   state.Token,
		http:    &http.Client{Transport: transport},
	}
}

func (c *Client) Health(ctx context.Context) error {
	return c.call(ctx, http.MethodGet, "/v1/health", nil, nil)
}

func (c *Client) Connect(ctx context.Context, req ConnectRequest) (ConnectResponse, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return ConnectResponse{}, fmt.Errorf("encode request: %w", err)
	}
	r, err := c.request(ctx, http.MethodPost, "/v1/connect", bytes.NewReader(data))
	if err != nil {
		return ConnectResponse{}, err
	}
	r.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(r)
	if err != nil {
		return ConnectResponse{}, fmt.Errorf("contact daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Host-key failures carry a structured body so the CLI can offer
		// first-trust handling; decode it before falling back to the generic
		// daemon error message. The same JSON covers the plain ErrorResponse
		// shape, so a single decode serves both cases.
		var body ConnectErrorBody
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err == nil {
			if body.HostKey != nil {
				return ConnectResponse{}, &HostKeyIssueError{Issue: *body.HostKey}
			}
			if body.Error != "" {
				return ConnectResponse{}, fmt.Errorf("daemon error (%d): %s", resp.StatusCode, body.Error)
			}
		}
		return ConnectResponse{}, daemonResponseError(resp)
	}
	var response ConnectResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&response); err != nil {
		return ConnectResponse{}, fmt.Errorf("decode daemon response: %w", err)
	}
	return response, nil
}

func (c *Client) ExecStream(
	ctx context.Context,
	input ExecRequest,
	stdout io.Writer,
	stderr io.Writer,
) (int, error) {
	data, err := json.Marshal(input)
	if err != nil {
		return -1, fmt.Errorf("encode request: %w", err)
	}
	req, err := c.request(ctx, http.MethodPost, "/v1/exec", bytes.NewReader(data))
	if err != nil {
		return -1, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return -1, fmt.Errorf("contact daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return -1, daemonResponseError(resp)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), ExecStreamMediaType) {
		return -1, fmt.Errorf("daemon returned unexpected content type %q", resp.Header.Get("Content-Type"))
	}
	return DecodeExecStream(resp.Body, stdout, stderr)
}

func (c *Client) UploadFile(
	ctx context.Context,
	input UploadRequest,
	source io.Reader,
	progress ProgressFunc,
) (TransferResponse, error) {
	var response TransferResponse
	if source == nil {
		return response, errors.New("upload source is required")
	}
	if input.ResumeOffset < 0 || input.ResumeOffset > input.Size {
		return response, fmt.Errorf("invalid resume offset %d", input.ResumeOffset)
	}
	remaining := input.Size - input.ResumeOffset
	query := url.Values{
		"name":            {input.Name},
		"remote_path":     {input.RemotePath},
		"source_name":     {input.SourceName},
		"size":            {strconv.FormatInt(input.Size, 10)},
		"overwrite":       {strconv.FormatBool(input.Overwrite)},
		"resume":          {strconv.FormatBool(input.Resume)},
		"resume_offset":   {strconv.FormatInt(input.ResumeOffset, 10)},
		"source_id":       {input.SourceID},
		"timeout_seconds": {strconv.Itoa(input.TimeoutSeconds)},
	}
	body := io.Reader(source)
	if progress != nil {
		body = &progressReader{
			source: source, total: input.Size,
			transferred: input.ResumeOffset, progress: progress,
		}
		progress(input.ResumeOffset, input.Size)
	}
	req, err := c.request(
		ctx, http.MethodPost, "/v1/files/upload?"+query.Encode(), body,
	)
	if err != nil {
		return response, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Expect", "100-continue")
	req.ContentLength = remaining
	resp, err := c.http.Do(req)
	if err != nil {
		return response, fmt.Errorf("contact daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return response, &DestinationExistsError{Path: input.RemotePath}
	}
	if resp.StatusCode == http.StatusLocked {
		return response, &TransferActiveError{Path: input.RemotePath}
	}
	if resp.StatusCode == http.StatusRequestTimeout {
		return response, &FileTransferTimeoutError{
			Limit: time.Duration(input.TimeoutSeconds) * time.Second,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return response, daemonResponseError(resp)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&response); err != nil {
		return response, fmt.Errorf("decode daemon response: %w", err)
	}
	return response, nil
}

func (c *Client) PrepareUpload(
	ctx context.Context,
	input UploadRequest,
) (UploadResumeResponse, error) {
	var response UploadResumeResponse
	data, err := json.Marshal(input)
	if err != nil {
		return response, fmt.Errorf("encode request: %w", err)
	}
	req, err := c.request(
		ctx, http.MethodPost, "/v1/files/upload-status", bytes.NewReader(data),
	)
	if err != nil {
		return response, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return response, fmt.Errorf("contact daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return response, &DaemonUpgradeRequiredError{}
	}
	if resp.StatusCode == http.StatusConflict {
		return response, &DestinationExistsError{Path: input.RemotePath}
	}
	if resp.StatusCode == http.StatusRequestTimeout {
		return response, &FileTransferTimeoutError{
			Limit: time.Duration(input.TimeoutSeconds) * time.Second,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return response, daemonResponseError(resp)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&response); err != nil {
		return response, fmt.Errorf("decode daemon response: %w", err)
	}
	return response, nil
}

func (c *Client) RemoteFileInfo(
	ctx context.Context,
	input DownloadRequest,
) (TransferResponse, error) {
	var response TransferResponse
	data, err := json.Marshal(input)
	if err != nil {
		return response, fmt.Errorf("encode request: %w", err)
	}
	req, err := c.request(ctx, http.MethodPost, "/v1/files/info", bytes.NewReader(data))
	if err != nil {
		return response, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return response, fmt.Errorf("contact daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return response, &DaemonUpgradeRequiredError{}
	}
	if resp.StatusCode == http.StatusRequestTimeout {
		return response, &FileTransferTimeoutError{
			Limit: time.Duration(input.TimeoutSeconds) * time.Second,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return response, daemonResponseError(resp)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&response); err != nil {
		return response, fmt.Errorf("decode daemon response: %w", err)
	}
	return response, nil
}

func (c *Client) DownloadFile(
	ctx context.Context,
	input DownloadRequest,
	destination io.Writer,
	progress ProgressFunc,
) (TransferResponse, error) {
	var response TransferResponse
	data, err := json.Marshal(input)
	if err != nil {
		return response, fmt.Errorf("encode request: %w", err)
	}
	req, err := c.request(ctx, http.MethodPost, "/v1/files/download", bytes.NewReader(data))
	if err != nil {
		return response, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return response, fmt.Errorf("contact daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusRequestTimeout {
		return response, &FileTransferTimeoutError{
			Limit: time.Duration(input.TimeoutSeconds) * time.Second,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return response, daemonResponseError(resp)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), FileStreamMediaType) {
		return response, fmt.Errorf(
			"daemon returned unexpected content type %q", resp.Header.Get("Content-Type"),
		)
	}
	total, err := strconv.ParseInt(resp.Header.Get(FileSizeHeader), 10, 64)
	if err != nil || total < 0 {
		return response, fmt.Errorf(
			"daemon returned invalid file size %q", resp.Header.Get(FileSizeHeader),
		)
	}
	if input.ResumeOffset < 0 || input.ResumeOffset > total {
		return response, fmt.Errorf(
			"resume offset %d exceeds daemon file size %d", input.ResumeOffset, total,
		)
	}
	if modified := resp.Header.Get(FileModifiedHeader); modified != "" {
		response.ModifiedUnixNano, err = strconv.ParseInt(modified, 10, 64)
		if err != nil {
			return response, fmt.Errorf("daemon returned invalid file modification time %q", modified)
		}
	}
	target := destination
	counter := &progressWriter{
		destination: destination, total: total,
		transferred: input.ResumeOffset, progress: progress,
	}
	if progress != nil {
		target = counter
		progress(input.ResumeOffset, total)
	}
	exitCode, err := DecodeExecStream(resp.Body, target, io.Discard)
	if err != nil {
		return response, err
	}
	if exitCode != 0 {
		return response, fmt.Errorf("file transfer returned status %d", exitCode)
	}
	response.Path = input.RemotePath
	response.Bytes = total
	return response, nil
}

func (c *Client) UploadTree(
	ctx context.Context,
	input TreeUploadRequest,
	archive io.Reader,
) (TreeTransferResponse, error) {
	var response TreeTransferResponse
	if archive == nil {
		return response, errors.New("directory archive is required")
	}
	query := url.Values{
		"name":            {input.Name},
		"remote_path":     {input.RemotePath},
		"source_name":     {input.SourceName},
		"overwrite":       {strconv.FormatBool(input.Overwrite)},
		"timeout_seconds": {strconv.Itoa(input.TimeoutSeconds)},
	}
	req, err := c.request(
		ctx, http.MethodPost, "/v1/files/upload-tree?"+query.Encode(), archive,
	)
	if err != nil {
		return response, err
	}
	req.Header.Set("Content-Type", "application/x-tar")
	req.Header.Set("Expect", "100-continue")
	req.ContentLength = -1
	resp, err := c.http.Do(req)
	if err != nil {
		return response, fmt.Errorf("contact daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return response, &DestinationExistsError{Path: input.RemotePath}
	}
	if resp.StatusCode == http.StatusRequestTimeout {
		return response, &FileTransferTimeoutError{
			Limit: time.Duration(input.TimeoutSeconds) * time.Second,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return response, daemonResponseError(resp)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&response); err != nil {
		return response, fmt.Errorf("decode daemon response: %w", err)
	}
	return response, nil
}

func (c *Client) DownloadTree(
	ctx context.Context,
	input TreeDownloadRequest,
	archive io.Writer,
	metadata TreeMetadataFunc,
) (TreeTransferResponse, error) {
	var response TreeTransferResponse
	if archive == nil {
		return response, errors.New("directory archive destination is required")
	}
	data, err := json.Marshal(input)
	if err != nil {
		return response, fmt.Errorf("encode request: %w", err)
	}
	req, err := c.request(
		ctx, http.MethodPost, "/v1/files/download-tree", bytes.NewReader(data),
	)
	if err != nil {
		return response, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return response, fmt.Errorf("contact daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusRequestTimeout {
		return response, &FileTransferTimeoutError{
			Limit: time.Duration(input.TimeoutSeconds) * time.Second,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return response, daemonResponseError(resp)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), TreeStreamMediaType) {
		return response, fmt.Errorf(
			"daemon returned unexpected content type %q", resp.Header.Get("Content-Type"),
		)
	}
	response = TreeTransferResponse{Path: input.RemotePath}
	for header, destination := range map[string]*int64{
		TreeBytesHeader:       &response.Bytes,
		TreeFilesHeader:       &response.Files,
		TreeDirectoriesHeader: &response.Directories,
		TreeSymlinksHeader:    &response.Symlinks,
	} {
		value, err := strconv.ParseInt(resp.Header.Get(header), 10, 64)
		if err != nil || value < 0 {
			return TreeTransferResponse{}, fmt.Errorf(
				"daemon returned invalid tree metadata %s=%q", header, resp.Header.Get(header),
			)
		}
		*destination = value
	}
	if metadata != nil {
		metadata(response)
	}
	exitCode, err := DecodeExecStream(resp.Body, archive, io.Discard)
	if err != nil {
		return TreeTransferResponse{}, err
	}
	if exitCode != 0 {
		return TreeTransferResponse{}, fmt.Errorf("directory transfer returned status %d", exitCode)
	}
	return response, nil
}

type progressReader struct {
	source      io.Reader
	total       int64
	transferred int64
	progress    ProgressFunc
}

func (r *progressReader) Read(data []byte) (int, error) {
	read, err := r.source.Read(data)
	if read > 0 {
		r.transferred += int64(read)
		r.progress(r.transferred, r.total)
	}
	return read, err
}

type progressWriter struct {
	destination io.Writer
	total       int64
	transferred int64
	progress    ProgressFunc
}

func (w *progressWriter) Write(data []byte) (int, error) {
	written, err := w.destination.Write(data)
	if written > 0 {
		w.transferred += int64(written)
		w.progress(w.transferred, w.total)
	}
	return written, err
}

func (c *Client) StartJob(ctx context.Context, req ExecRequest) (StartJobResponse, error) {
	var response StartJobResponse
	err := c.call(ctx, http.MethodPost, "/v1/jobs/start", req, &response)
	return response, err
}

func (c *Client) Jobs(ctx context.Context) (JobsResponse, error) {
	var response JobsResponse
	err := c.call(ctx, http.MethodGet, "/v1/jobs", nil, &response)
	return response, err
}

func (c *Client) AttachJob(
	ctx context.Context,
	id string,
	stdout io.Writer,
	stderr io.Writer,
) (int, error) {
	data, err := json.Marshal(JobIDRequest{ID: id})
	if err != nil {
		return -1, fmt.Errorf("encode request: %w", err)
	}
	req, err := c.request(ctx, http.MethodPost, "/v1/jobs/attach", bytes.NewReader(data))
	if err != nil {
		return -1, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return -1, fmt.Errorf("contact daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return -1, daemonResponseError(resp)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), ExecStreamMediaType) {
		return -1, fmt.Errorf("daemon returned unexpected content type %q", resp.Header.Get("Content-Type"))
	}
	code, err := DecodeExecStream(resp.Body, stdout, stderr)
	if err != nil && ctx.Err() == context.Canceled {
		// The caller stopped this view (for example with Ctrl-C). The stream
		// therefore has no exit frame; report the cancellation cleanly instead
		// of surfacing the raw read error.
		return -1, ctx.Err()
	}
	return code, err
}

func (c *Client) CancelJob(ctx context.Context, id string) (JobInfo, error) {
	var job JobInfo
	err := c.call(ctx, http.MethodPost, "/v1/jobs/cancel", JobIDRequest{ID: id}, &job)
	return job, err
}

func (c *Client) List(ctx context.Context) (ListResponse, error) {
	var response ListResponse
	err := c.call(ctx, http.MethodGet, "/v1/connections", nil, &response)
	return response, err
}

func (c *Client) Disconnect(ctx context.Context, name string) error {
	return c.call(ctx, http.MethodPost, "/v1/disconnect", DisconnectRequest{Name: name}, nil)
}

func (c *Client) Stop(ctx context.Context) error {
	return c.call(ctx, http.MethodPost, "/v1/stop", nil, nil)
}

func (c *Client) call(ctx context.Context, method, path string, input, output any) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		body = bytes.NewReader(data)
	}
	req, err := c.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("contact daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return daemonResponseError(resp)
	}
	if output != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(output); err != nil {
			return fmt.Errorf("decode daemon response: %w", err)
		}
	}
	return nil
}

func (c *Client) request(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	return req, nil
}

func daemonResponseError(resp *http.Response) error {
	var apiErr ErrorResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&apiErr); err == nil && apiErr.Error != "" {
		return fmt.Errorf("daemon error (%d): %s", resp.StatusCode, apiErr.Error)
	}
	return fmt.Errorf("daemon returned %s", resp.Status)
}
