package sshpool

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"

	"sshell/internal/control"
)

func clientConfig(req control.ConnectRequest, target Target) (*ssh.ClientConfig, io.Closer, error) {
	methods, agentConn, err := authMethods(req)
	if err != nil {
		return nil, nil, err
	}
	callback, err := hostKeyCallback(req)
	if err != nil {
		if agentConn != nil {
			_ = agentConn.Close()
		}
		return nil, nil, err
	}
	return &ssh.ClientConfig{
		User:            target.User,
		Auth:            methods,
		HostKeyCallback: callback,
		Timeout:         10 * time.Second,
	}, agentConn, nil
}

func authMethods(req control.ConnectRequest) ([]ssh.AuthMethod, io.Closer, error) {
	var methods []ssh.AuthMethod

	if req.Identity != "" {
		signer, err := readSigner(req.Identity, req.Passphrase)
		if err != nil {
			return nil, nil, err
		}
		methods = append(methods, ssh.PublicKeys(signer))
	} else {
		if signer := defaultSigner(req.Passphrase); signer != nil {
			methods = append(methods, ssh.PublicKeys(signer))
		}
	}

	var agentConn io.Closer
	method, conn, agentErr := agentAuthMethod()
	if agentErr == nil {
		methods = append(methods, method)
		agentConn = conn
	}
	if req.Password != "" {
		methods = append(methods, ssh.Password(req.Password))
	}
	if len(methods) == 0 {
		if agentErr != nil {
			return nil, nil, fmt.Errorf(
				"no SSH credentials found; use --identity or --password (SSH agent unavailable: %v)",
				agentErr,
			)
		}
		return nil, nil, errors.New("no SSH credentials found; use --identity or --password")
	}
	return methods, agentConn, nil
}

func readSigner(path, passphrase string) (ssh.Signer, error) {
	path, err := expandHome(path)
	if err != nil {
		return nil, err
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read identity %s: %w", path, err)
	}
	if passphrase != "" {
		signer, err := ssh.ParsePrivateKeyWithPassphrase(key, []byte(passphrase))
		if err != nil {
			return nil, fmt.Errorf("parse encrypted identity %s: %w", path, err)
		}
		return signer, nil
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		var missing *ssh.PassphraseMissingError
		if errors.As(err, &missing) {
			return nil, fmt.Errorf("identity %s is encrypted; add --ask-passphrase", path)
		}
		return nil, fmt.Errorf("parse identity %s: %w", path, err)
	}
	return signer, nil
}

func defaultSigner(passphrase string) ssh.Signer {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	for _, name := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
		path := filepath.Join(home, ".ssh", name)
		signer, err := readSigner(path, passphrase)
		if err == nil {
			return signer
		}
	}
	return nil
}

func agentAuthMethod() (ssh.AuthMethod, io.Closer, error) {
	conn, err := dialAgent(time.Second)
	if err != nil {
		return nil, nil, err
	}
	signers, err := agent.NewClient(conn).Signers()
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if len(signers) == 0 {
		_ = conn.Close()
		return nil, nil, errors.New("SSH agent has no identities")
	}
	return ssh.PublicKeys(signers...), conn, nil
}

func hostKeyCallback(req control.ConnectRequest) (ssh.HostKeyCallback, error) {
	if req.Insecure {
		return ssh.InsecureIgnoreHostKey(), nil
	}
	path, err := resolveKnownHostsPath(req)
	if err != nil {
		return nil, err
	}
	// Validate the database up front so a broken known_hosts fails the connect
	// with a clear error, then re-read it on every handshake. A connection keeps
	// its ssh.ClientConfig across automatic reconnects, so loading once here
	// would pin the initial snapshot: key rotations, `ssh-keygen -R`, and
	// @revoked entries would not apply until a new `sshell connect`.
	if _, err := loadKnownHosts(path); err != nil {
		return nil, err
	}
	return func(addr string, remote net.Addr, key ssh.PublicKey) error {
		callback, err := loadKnownHosts(path)
		if err != nil {
			return err
		}
		if err := callback(addr, remote, key); err != nil {
			var keyErr *knownhosts.KeyError
			var revokedErr *knownhosts.RevokedError
			switch {
			case errors.As(err, &keyErr):
				status := control.HostKeyUnknown
				if len(keyErr.Want) > 0 {
					status = control.HostKeyMismatch
				}
				return &control.HostKeyIssueError{Issue: hostKeyIssue(status, addr, key, path)}
			case errors.As(err, &revokedErr):
				return &control.HostKeyIssueError{Issue: hostKeyIssue(control.HostKeyRevoked, addr, key, path)}
			}
			return err
		}
		return nil
	}, nil
}

// loadKnownHosts ensures the database exists and parses it. A fresh machine
// usually has no known_hosts file yet; knownhosts.New fails on a missing file,
// so create an empty one first: an absent database must mean "host unknown",
// not "cannot load database", so the first-trust flow can trigger and the CLI
// can append to it later. It is called on every handshake so external edits
// apply to automatic reconnects too.
func loadKnownHosts(path string) (ssh.HostKeyCallback, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("create known_hosts directory: %w", err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			return nil, fmt.Errorf("create known_hosts %s: %w", path, err)
		}
	} else if err != nil {
		return nil, fmt.Errorf("check known_hosts %s: %w", path, err)
	}
	callback, err := knownhosts.New(path)
	if err != nil {
		return nil, fmt.Errorf("load known_hosts %s: %w (use --insecure only for trusted test systems)", path, err)
	}
	return callback, nil
}

func resolveKnownHostsPath(req control.ConnectRequest) (string, error) {
	path := req.KnownHosts
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("find known_hosts: %w", err)
		}
		return filepath.Join(home, ".ssh", "known_hosts"), nil
	}
	return expandHome(path)
}

func hostKeyIssue(status control.HostKeyStatus, addr string, key ssh.PublicKey, path string) control.HostKeyIssue {
	return control.HostKeyIssue{
		Status:      status,
		Host:        addr,
		KeyType:     key.Type(),
		Fingerprint: ssh.FingerprintSHA256(key),
		Key:         key.Marshal(),
		KnownHosts:  path,
	}
}

func expandHome(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, "~\\") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expand home directory: %w", err)
		}
		if path == "~" {
			return home, nil
		}
		return filepath.Join(home, path[2:]), nil
	}
	return filepath.Clean(path), nil
}
