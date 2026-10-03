package secretring

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zalando/go-keyring"
)

// Ring stores secrets under a fixed service name, keyed by account. The OS
// keyring backs the default implementation; an encrypted-file fallback is
// available for headless Linux when explicitly enabled.
type Ring interface {
	Store(account, secret string) error
	Get(account string) (string, error)
	Delete(account string) error
}

// Service is the keyring service name under which all sshell secrets live.
const Service = "sshell"

// Open returns a Ring. The OS keyring is preferred; when it is not available
// and allowFileFallback is true, secrets fall back to an encrypted file under
// stateDir. With allowFileFallback false, a missing keyring returns an error
// so the caller can fail loudly instead of degrading to plaintext.
func Open(stateDir string, allowFileFallback bool) (Ring, error) {
	if err := probeKeyring(); err == nil {
		return keyringRing{}, nil
	}
	if !allowFileFallback {
		return nil, nil
	}
	ring, err := openFileRing(filepath.Join(stateDir, "secrets"))
	if err != nil {
		return nil, fmt.Errorf("open encrypted file keyring: %w", err)
	}
	return ring, nil
}

// probeKeyring checks that the OS keyring is usable without storing anything.
func probeKeyring() error {
	return keyring.Set(Service, Service+".probe", "")
}

type keyringRing struct{}

func (keyringRing) Store(account, secret string) error {
	return keyring.Set(Service, account, secret)
}

func (keyringRing) Get(account string) (string, error) {
	value, err := keyring.Get(Service, account)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", fmt.Errorf("keyring entry for %q not found", account)
	}
	if err != nil {
		return "", err
	}
	return value, nil
}

func (keyringRing) Delete(account string) error {
	if err := keyring.Delete(Service, account); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return err
	}
	return nil
}

// FileKeyringEnv is the environment variable that opts into the encrypted-file
// fallback on systems without a working OS keyring.
const FileKeyringEnv = "SSHELL_FILE_KEYRING"

// AllowFileFallback reports whether the caller opted into the weaker encrypted
// file backend.
func AllowFileFallback() bool {
	return os.Getenv(FileKeyringEnv) == "1"
}
