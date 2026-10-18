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

// HostKeyStatus describes why host-key verification failed during a connect.
type HostKeyStatus string

const (
	// HostKeyUnknown means the host is not in known_hosts at all (first connect).
	HostKeyUnknown HostKeyStatus = "unknown"
	// HostKeyMismatch means the presented key differs from the stored one.
	HostKeyMismatch HostKeyStatus = "mismatch"
	// HostKeyRevoked means the key is marked revoked in known_hosts.
	HostKeyRevoked HostKeyStatus = "revoked"
)

// HostKeyIssue carries the details the CLI needs to offer first-trust: the
// host, the presented key and fingerprint, and the known_hosts file the daemon
// verified against. The daemon cannot prompt (it has no terminal), so policy —
// accept-new, interactive confirmation, writing the key — lives in the CLI.
type HostKeyIssue struct {
	Status      HostKeyStatus `json:"status"`
	Host        string        `json:"host"`
	KeyType     string        `json:"key_type"`
	Fingerprint string        `json:"fingerprint"`
	Key         []byte        `json:"key"`
	KnownHosts  string        `json:"known_hosts"`
}

// ConnectErrorBody is the connect error payload when a host-key problem is the
// cause. HostKey is nil for all other errors, which use ErrorResponse instead.
type ConnectErrorBody struct {
	Error   string        `json:"error"`
	HostKey *HostKeyIssue `json:"host_key,omitempty"`
}
