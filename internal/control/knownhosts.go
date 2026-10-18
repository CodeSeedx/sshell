package control

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// AppendKnownHost appends the presented host key for host to the known_hosts
// file at path, creating the file (and its directory) if needed. It is
// idempotent: if the exact line is already present it returns nil. The file is
// rewritten atomically, preserving the existing file mode (0600 for new files)
// so an existing world-readable known_hosts stays that way. The CLI calls this
// after the user accepts an unknown host; the daemon reports the resolved
// path (HostKeyIssue.KnownHosts) so both processes agree on which file.
func AppendKnownHost(path, host string, keyBlob []byte) error {
	key, err := ssh.ParsePublicKey(keyBlob)
	if err != nil {
		return fmt.Errorf("parse host key: %w", err)
	}
	line := knownhosts.Line([]string{host}, key) + "\n"

	mode := os.FileMode(0o600)
	existing, err := os.ReadFile(path)
	switch {
	case err == nil:
		mode, err = fileMode(path)
		if err != nil {
			return err
		}
	case os.IsNotExist(err):
		existing = nil
	default:
		return fmt.Errorf("read known_hosts %s: %w", path, err)
	}

	if existing != nil {
		if bytes.Contains(existing, []byte(line)) {
			return nil
		}
		if len(existing) > 0 && existing[len(existing)-1] != '\n' {
			existing = append(existing, '\n')
		}
	}
	data := append(existing, []byte(line)...)

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create known_hosts directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".known_hosts.tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("protect temporary file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temporary file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temporary file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary file: %w", err)
	}
	if err := replaceFile(tmpPath, path); err != nil {
		return fmt.Errorf("replace known_hosts: %w", err)
	}
	return nil
}

func fileMode(path string) (os.FileMode, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, fmt.Errorf("stat known_hosts %s: %w", path, err)
	}
	return info.Mode().Perm(), nil
}
