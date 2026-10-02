package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type DaemonState struct {
	Version   int       `json:"version"`
	Address   string    `json:"address"`
	Token     string    `json:"token"`
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
}

func DefaultStatePath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("find user config directory: %w", err)
	}
	return filepath.Join(dir, "sshell", "daemon.json"), nil
}

func ReadState(path string) (DaemonState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return DaemonState{}, err
	}
	var state DaemonState
	if err := json.Unmarshal(data, &state); err != nil {
		return DaemonState{}, fmt.Errorf("decode daemon state: %w", err)
	}
	if state.Version != APIVersion || state.Address == "" || state.Token == "" {
		return DaemonState{}, errors.New("invalid or incompatible daemon state")
	}
	return state, nil
}

func WriteState(path string, state DaemonState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode daemon state: %w", err)
	}
	if err := writePrivateFile(path, data); err != nil {
		return fmt.Errorf("publish daemon state: %w", err)
	}
	return nil
}
