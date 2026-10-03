package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

const profileFileVersion = 1

type ConnectionProfile struct {
	Name          string `json:"name"`
	Target        string `json:"target"`
	User          string `json:"user,omitempty"`
	Identity      string `json:"identity,omitempty"`
	KnownHosts    string `json:"known_hosts,omitempty"`
	Insecure      bool   `json:"insecure,omitempty"`
	PasswordSaved bool   `json:"password_saved,omitempty"`
}

func ProfileFromConnectRequest(req ConnectRequest) ConnectionProfile {
	return ConnectionProfile{
		Name: req.Name, Target: req.Target, User: req.User, Identity: req.Identity,
		KnownHosts: req.KnownHosts, Insecure: req.Insecure,
		PasswordSaved: req.SavePassword,
	}
}

func (p ConnectionProfile) ConnectRequest() ConnectRequest {
	return ConnectRequest{
		Name: p.Name, Target: p.Target, User: p.User, Identity: p.Identity,
		KnownHosts: p.KnownHosts, Insecure: p.Insecure,
		SavePassword: p.PasswordSaved,
	}
}

// KeyringAccount is the deterministic keyring account name for the profile's
// stored secret. It survives daemon restarts and separates secrets per
// connection.
func (p ConnectionProfile) KeyringAccount() string { return p.Name }

func ProfilesPath(statePath string) string {
	return filepath.Join(filepath.Dir(statePath), "connections.json")
}

type profileDocument struct {
	Version     int                 `json:"version"`
	Connections []ConnectionProfile `json:"connections"`
}

type ProfileStore struct {
	mu   sync.Mutex
	path string
}

func NewProfileStore(path string) *ProfileStore {
	return &ProfileStore{path: path}
}

func (s *ProfileStore) List() ([]ConnectionProfile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked()
}

func (s *ProfileStore) Get(name string) (ConnectionProfile, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	profiles, err := s.loadLocked()
	if err != nil {
		return ConnectionProfile{}, false, err
	}
	for _, profile := range profiles {
		if profile.Name == name {
			return profile, true, nil
		}
	}
	return ConnectionProfile{}, false, nil
}

func (s *ProfileStore) Upsert(profile ConnectionProfile) error {
	if profile.Name == "" || profile.Target == "" {
		return errors.New("profile name and target are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	profiles, err := s.loadLocked()
	if err != nil {
		return err
	}
	replaced := false
	for index := range profiles {
		if profiles[index].Name == profile.Name {
			profiles[index] = profile
			replaced = true
			break
		}
	}
	if !replaced {
		profiles = append(profiles, profile)
	}
	return s.writeLocked(profiles)
}

func (s *ProfileStore) Remove(name string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	profiles, err := s.loadLocked()
	if err != nil {
		return false, err
	}
	filtered := profiles[:0]
	removed := false
	for _, profile := range profiles {
		if profile.Name == name {
			removed = true
			continue
		}
		filtered = append(filtered, profile)
	}
	if !removed {
		return false, nil
	}
	return true, s.writeLocked(filtered)
}

func (s *ProfileStore) loadLocked() ([]ConnectionProfile, error) {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read connection profiles: %w", err)
	}
	if len(data) > 1<<20 {
		return nil, errors.New("connection profile file exceeds 1 MiB")
	}
	var document profileDocument
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, fmt.Errorf("decode connection profiles: %w", err)
	}
	if document.Version != profileFileVersion {
		return nil, errors.New("invalid or incompatible connection profile file")
	}
	if len(document.Connections) > 1024 {
		return nil, errors.New("connection profile file contains too many entries")
	}
	names := make(map[string]struct{}, len(document.Connections))
	for _, profile := range document.Connections {
		if profile.Name == "" || profile.Target == "" {
			return nil, errors.New("connection profile contains an empty name or target")
		}
		if _, exists := names[profile.Name]; exists {
			return nil, fmt.Errorf("connection profile %q is duplicated", profile.Name)
		}
		names[profile.Name] = struct{}{}
	}
	sort.Slice(document.Connections, func(i, j int) bool {
		return document.Connections[i].Name < document.Connections[j].Name
	})
	return document.Connections, nil
}

func (s *ProfileStore) writeLocked(profiles []ConnectionProfile) error {
	sort.Slice(profiles, func(i, j int) bool { return profiles[i].Name < profiles[j].Name })
	data, err := json.MarshalIndent(profileDocument{
		Version: profileFileVersion, Connections: profiles,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode connection profiles: %w", err)
	}
	if err := writePrivateFile(s.path, data); err != nil {
		return fmt.Errorf("publish connection profiles: %w", err)
	}
	return nil
}
