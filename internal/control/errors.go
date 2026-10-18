package control

import "fmt"

// HostKeyIssueError is returned when a host-key problem (unknown, mismatch, or
// revoked) aborts an SSH dial. The daemon surfaces it to the CLI as a
// structured error (ConnectErrorBody) so the CLI can offer OpenSSH-style
// first-trust handling; all policy lives in the CLI, never in the daemon.
type HostKeyIssueError struct {
	Issue HostKeyIssue
}

func (e *HostKeyIssueError) Error() string {
	switch e.Issue.Status {
	case HostKeyUnknown:
		return fmt.Sprintf("host key verification failed: %s is not in %s", e.Issue.Host, e.Issue.KnownHosts)
	case HostKeyMismatch:
		return fmt.Sprintf(
			"host key for %s does not match the key in %s (possible man-in-the-middle attack)",
			e.Issue.Host, e.Issue.KnownHosts,
		)
	case HostKeyRevoked:
		return fmt.Sprintf("host key for %s is revoked in %s", e.Issue.Host, e.Issue.KnownHosts)
	default:
		return fmt.Sprintf("host key verification failed for %s", e.Issue.Host)
	}
}
