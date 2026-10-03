package control

import "time"

const APIVersion = 1

type ConnectRequest struct {
	Name         string `json:"name"`
	Target       string `json:"target"`
	User         string `json:"user,omitempty"`
	Identity     string `json:"identity,omitempty"`
	Passphrase   string `json:"passphrase,omitempty"`
	Password     string `json:"password,omitempty"`
	KnownHosts   string `json:"known_hosts,omitempty"`
	Insecure     bool   `json:"insecure,omitempty"`
	NoSave       bool   `json:"no_save,omitempty"`
	SavePassword bool   `json:"save_password,omitempty"`
}

type ConnectResponse struct {
	Persisted bool `json:"persisted"`
}

type ExecRequest struct {
	Name           string `json:"name"`
	Command        string `json:"command"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

type UploadRequest struct {
	Name           string `json:"name"`
	RemotePath     string `json:"remote_path"`
	SourceName     string `json:"source_name"`
	Size           int64  `json:"size"`
	Overwrite      bool   `json:"overwrite,omitempty"`
	Resume         bool   `json:"resume,omitempty"`
	ResumeOffset   int64  `json:"resume_offset,omitempty"`
	SourceID       string `json:"source_id,omitempty"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

type DownloadRequest struct {
	Name                     string `json:"name"`
	RemotePath               string `json:"remote_path"`
	Resume                   bool   `json:"resume,omitempty"`
	ResumeOffset             int64  `json:"resume_offset,omitempty"`
	ExpectedSize             int64  `json:"expected_size,omitempty"`
	ExpectedModifiedUnixNano int64  `json:"expected_modified_unix_nano,omitempty"`
	ExpectedPrefixSHA256     string `json:"expected_prefix_sha256,omitempty"`
	TimeoutSeconds           int    `json:"timeout_seconds,omitempty"`
}

type TransferResponse struct {
	Path             string `json:"path"`
	Bytes            int64  `json:"bytes"`
	ModifiedUnixNano int64  `json:"modified_unix_nano,omitempty"`
}

type UploadResumeResponse struct {
	Path   string `json:"path"`
	Offset int64  `json:"offset"`
}

type TreeUploadRequest struct {
	Name           string `json:"name"`
	RemotePath     string `json:"remote_path"`
	SourceName     string `json:"source_name"`
	Overwrite      bool   `json:"overwrite,omitempty"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

type TreeDownloadRequest struct {
	Name           string   `json:"name"`
	RemotePath     string   `json:"remote_path"`
	Excludes       []string `json:"excludes,omitempty"`
	Links          string   `json:"links,omitempty"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty"`
}

type TreeTransferResponse struct {
	Path        string `json:"path"`
	Bytes       int64  `json:"bytes"`
	Files       int64  `json:"files"`
	Directories int64  `json:"directories"`
	Symlinks    int64  `json:"symlinks"`
}

type JobStatus string

const (
	JobRunning  JobStatus = "running"
	JobExited   JobStatus = "exited"
	JobFailed   JobStatus = "failed"
	JobTimedOut JobStatus = "timed_out"
	JobCanceled JobStatus = "canceled"
)

type StartJobResponse struct {
	Job JobInfo `json:"job"`
}

type JobIDRequest struct {
	ID string `json:"id"`
}

type JobInfo struct {
	ID              string    `json:"id"`
	ConnectionName  string    `json:"connection_name"`
	Command         string    `json:"command"`
	Status          JobStatus `json:"status"`
	TimeoutSeconds  int       `json:"timeout_seconds,omitempty"`
	StartedAt       time.Time `json:"started_at"`
	FinishedAt      time.Time `json:"finished_at,omitempty"`
	ExitCode        *int      `json:"exit_code,omitempty"`
	Error           string    `json:"error,omitempty"`
	OutputBytes     int64     `json:"output_bytes,omitempty"`
	OutputTruncated bool      `json:"output_truncated,omitempty"`
}

type JobsResponse struct {
	Jobs []JobInfo `json:"jobs"`
}

type DisconnectRequest struct {
	Name string `json:"name"`
}

type ConnectionInfo struct {
	Name        string    `json:"name"`
	Target      string    `json:"target"`
	User        string    `json:"user"`
	Connected   bool      `json:"connected"`
	ConnectedAt time.Time `json:"connected_at,omitempty"`
	LastUsedAt  time.Time `json:"last_used_at,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
	Saved       bool      `json:"saved,omitempty"`
}

type ListResponse struct {
	Connections []ConnectionInfo `json:"connections"`
}

type ErrorResponse struct {
	Error string `json:"error"`
}
