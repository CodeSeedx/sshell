package secretring

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// fileRing stores secrets encrypted with AES-256-GCM under a 0600 file. The
// random 32-byte master key lives in the same file, so this backend only
// protects against casual disclosure (e.g. another user on the same machine
// reading the state directory). It is strictly weaker than the OS keyring and
// is opt-in via SSHELL_FILE_KEYRING=1 for headless Linux.
type fileRing struct {
	mu        sync.Mutex
	directory string
	path      string
	masterKey []byte
	entries   map[string]string
}

const fileRingVersion = 1

type fileRingDocument struct {
	Version   int               `json:"version"`
	MasterKey string            `json:"master_key"`
	Entries   map[string]string `json:"entries"`
}

func openFileRing(directory string) (*fileRing, error) {
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, fmt.Errorf("create secrets directory: %w", err)
	}
	ring := &fileRing{
		directory: directory,
		path:      filepath.Join(directory, "secretring.json"),
		entries:   make(map[string]string),
	}
	if err := ring.load(); err != nil {
		return nil, err
	}
	return ring, nil
}

func (r *fileRing) load() error {
	data, err := os.ReadFile(r.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read file keyring: %w", err)
	}
	var document fileRingDocument
	if err := json.Unmarshal(data, &document); err != nil {
		return fmt.Errorf("decode file keyring: %w", err)
	}
	if document.Version != fileRingVersion {
		return errors.New("file keyring has an incompatible version")
	}
	if len(document.MasterKey) != 64 {
		return errors.New("file keyring master key is missing or invalid")
	}
	key, err := hex.DecodeString(document.MasterKey)
	if err != nil || len(key) != 32 {
		return errors.New("file keyring master key is missing or invalid")
	}
	r.masterKey = key
	if document.Entries != nil {
		r.entries = document.Entries
	}
	return nil
}

func (r *fileRing) persist() error {
	document := fileRingDocument{
		Version:   fileRingVersion,
		MasterKey: hex.EncodeToString(r.masterKey),
		Entries:   r.entries,
	}
	data, err := json.Marshal(document)
	if err != nil {
		return fmt.Errorf("encode file keyring: %w", err)
	}
	return writePrivateFile(r.path, data)
}

func (r *fileRing) ensureKey() error {
	if len(r.masterKey) == 32 {
		return nil
	}
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return fmt.Errorf("generate file keyring master key: %w", err)
	}
	r.masterKey = key
	return nil
}

func (r *fileRing) Store(account, secret string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ensureKey(); err != nil {
		return err
	}
	block, err := aes.NewCipher(r.masterKey)
	if err != nil {
		return fmt.Errorf("create file keyring cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return fmt.Errorf("create file keyring AEAD: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return fmt.Errorf("generate file keyring nonce: %w", err)
	}
	ciphertext := gcm.Seal(nonce, nonce, []byte(secret), nil)
	r.entries[account] = hex.EncodeToString(ciphertext)
	if err := r.persist(); err != nil {
		return err
	}
	return nil
}

func (r *fileRing) Get(account string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	encoded, ok := r.entries[account]
	if !ok {
		return "", fmt.Errorf("keyring entry for %q not found", account)
	}
	block, err := aes.NewCipher(r.masterKey)
	if err != nil {
		return "", fmt.Errorf("create file keyring cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("create file keyring AEAD: %w", err)
	}
	data, err := hex.DecodeString(encoded)
	if err != nil || len(data) < gcm.NonceSize() {
		return "", errors.New("file keyring entry is corrupt")
	}
	nonce := data[:gcm.NonceSize()]
	plain, err := gcm.Open(nil, nonce, data[gcm.NonceSize():], nil)
	if err != nil {
		return "", errors.New("file keyring entry failed to decrypt (master key changed?)")
	}
	return string(plain), nil
}

func (r *fileRing) Delete(account string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.entries[account]; !ok {
		return nil
	}
	delete(r.entries, account)
	if err := r.persist(); err != nil {
		return err
	}
	return nil
}

// writePrivateFile mirrors internal/control/privatefile.go (not exported): a
// 0600 atomic replace, so the fallback never needs to publish plaintext or a
// partially written document.
func writePrivateFile(path string, data []byte) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("create private directory: %w", err)
	}
	tmp, err := os.CreateTemp(directory, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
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
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace destination: %w", err)
	}
	return nil
}
