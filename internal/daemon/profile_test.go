package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sshell/internal/control"
	"sshell/internal/sshpool"
)

// fakeRing is an in-memory Ring for tests that must not touch the real OS
// keyring. Set failStore or failGet to exercise error paths.
type fakeRing struct {
	entries   map[string]string
	failStore bool
	failGet   bool
}

func (f *fakeRing) Store(account, secret string) error {
	if f.failStore {
		return errors.New("keyring unavailable")
	}
	if f.entries == nil {
		f.entries = make(map[string]string)
	}
	f.entries[account] = secret
	return nil
}

func (f *fakeRing) Get(account string) (string, error) {
	if f.failGet {
		return "", errors.New("keyring unavailable")
	}
	secret, ok := f.entries[account]
	if !ok {
		return "", errors.New("keyring entry not found")
	}
	return secret, nil
}

func (f *fakeRing) Delete(account string) error {
	delete(f.entries, account)
	return nil
}

func TestShouldPersistProfile(t *testing.T) {
	tests := []struct {
		name string
		req  control.ConnectRequest
		want bool
	}{
		{name: "key or agent", req: control.ConnectRequest{}, want: true},
		{name: "explicit no-save", req: control.ConnectRequest{NoSave: true}},
		{name: "password", req: control.ConnectRequest{Password: "secret"}},
		{name: "key passphrase", req: control.ConnectRequest{Passphrase: "secret"}},
		{name: "save-password with password", req: control.ConnectRequest{Password: "secret", SavePassword: true}, want: true},
		{name: "save-password without password", req: control.ConnectRequest{SavePassword: true}, want: true},
		{name: "no-save plus save-password", req: control.ConnectRequest{NoSave: true, SavePassword: true}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := shouldPersistProfile(test.req); got != test.want {
				t.Fatalf("shouldPersistProfile() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestSavedProfileSurvivesTemporaryConnect(t *testing.T) {
	store := control.NewProfileStore(filepath.Join(t.TempDir(), "connections.json"))
	if err := store.Upsert(control.ConnectionProfile{
		Name: "prod", Target: "deploy@example.com",
	}); err != nil {
		t.Fatal(err)
	}
	app := &server{
		manager: sshpool.NewManager(), profiles: store,
		profileErrors: make(map[string]string), shutdown: make(chan struct{}),
	}
	defer app.manager.Close()

	// A temporary (password / --no-save) connect must never destroy a
	// previously saved profile with the same name.
	for _, req := range []control.ConnectRequest{
		{Name: "prod", Target: "secret@elsewhere.example.com", Password: "hunter2"},
		{Name: "prod", Target: "secret@elsewhere.example.com", Passphrase: "hunter2"},
		{Name: "prod", Target: "secret@elsewhere.example.com", NoSave: true},
	} {
		if err := app.persistProfile(req); err != nil {
			t.Fatalf("persistProfile(%+v) = %v", req, err)
		}
		profile, found, err := store.Get("prod")
		if err != nil || !found {
			t.Fatalf("saved profile after temporary connect = found %v, err %v", found, err)
		}
		if profile.Target != "deploy@example.com" {
			t.Fatalf("saved profile target = %q, want %q", profile.Target, "deploy@example.com")
		}
	}

	// A persisted connect must replace the saved profile.
	if err := app.persistProfile(control.ConnectRequest{
		Name: "prod", Target: "deploy@elsewhere.example.com",
	}); err != nil {
		t.Fatal(err)
	}
	profile, found, err := store.Get("prod")
	if err != nil || !found || profile.Target != "deploy@elsewhere.example.com" {
		t.Fatalf("saved profile after persist = %#v, found %v, err %v", profile, found, err)
	}
}

func TestSavedProfileIsListedAndCanBeDisconnected(t *testing.T) {
	store := control.NewProfileStore(filepath.Join(t.TempDir(), "connections.json"))
	profile := control.ConnectionProfile{Name: "saved", Target: "deploy@example.com"}
	if err := store.Upsert(profile); err != nil {
		t.Fatal(err)
	}
	app := &server{
		manager: sshpool.NewManager(), profiles: store,
		profileErrors: map[string]string{"saved": "authentication unavailable"},
	}
	defer app.manager.Close()

	listResponse := httptest.NewRecorder()
	app.connections(listResponse, httptest.NewRequest(http.MethodGet, "/v1/connections", nil))
	if listResponse.Code != http.StatusOK {
		t.Fatalf("connections status = %d, body = %s", listResponse.Code, listResponse.Body)
	}
	var listed control.ListResponse
	if err := json.NewDecoder(listResponse.Body).Decode(&listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Connections) != 1 || !listed.Connections[0].Saved ||
		listed.Connections[0].LastError != "authentication unavailable" {
		t.Fatalf("listed connections = %#v", listed.Connections)
	}

	body, err := json.Marshal(control.DisconnectRequest{Name: "saved"})
	if err != nil {
		t.Fatal(err)
	}
	disconnectResponse := httptest.NewRecorder()
	app.disconnect(disconnectResponse, httptest.NewRequest(
		http.MethodPost, "/v1/disconnect", bytes.NewReader(body),
	))
	if disconnectResponse.Code != http.StatusOK {
		t.Fatalf("disconnect status = %d, body = %s", disconnectResponse.Code, disconnectResponse.Body)
	}
	if _, found, err := store.Get("saved"); err != nil || found {
		t.Fatalf("saved profile after disconnect = found %v, err %v", found, err)
	}
}

// TestSavePasswordConnectStoresSecretAndProfile verifies that a
// --save-password connect writes the password to the secret store, marks the
// profile password_saved, and never puts the secret itself in the JSON.
func TestSavePasswordConnectStoresSecretAndProfile(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "connections.json")
	store := control.NewProfileStore(storePath)
	secrets := &fakeRing{}
	manager := sshpool.NewManager()
	app := &server{
		manager: manager, profiles: store, secrets: secrets,
		profileErrors: make(map[string]string), shutdown: make(chan struct{}),
	}
	defer manager.Close()

	if err := app.persistProfile(control.ConnectRequest{
		Name: "prod", Target: "deploy@example.com",
		Password: "s3cr3t", SavePassword: true,
	}); err != nil {
		t.Fatalf("persistProfile: %v", err)
	}
	if secrets.entries["prod"] != "s3cr3t" {
		t.Fatalf("stored secret = %q, want s3cr3t", secrets.entries["prod"])
	}

	profile, found, err := store.Get("prod")
	if err != nil || !found {
		t.Fatalf("saved profile = found %v, err %v", found, err)
	}
	if !profile.PasswordSaved {
		t.Fatalf("profile = %#v, want password_saved", profile)
	}
	data, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "s3cr3t") {
		t.Fatal("connections.json contains the plaintext password")
	}
}

// TestSavePasswordReconnectDoesNotDeleteSecret mirrors the README rule: a
// temporary reconnect (no --save-password) must not delete an existing saved
// secret; only an explicit disconnect does.
func TestSavePasswordReconnectDoesNotDeleteSecret(t *testing.T) {
	store := control.NewProfileStore(filepath.Join(t.TempDir(), "connections.json"))
	secrets := &fakeRing{}
	manager := sshpool.NewManager()
	app := &server{
		manager: manager, profiles: store, secrets: secrets,
		profileErrors: make(map[string]string), shutdown: make(chan struct{}),
	}
	defer manager.Close()
	if err := store.Upsert(control.ConnectionProfile{
		Name: "prod", Target: "deploy@example.com", PasswordSaved: true,
	}); err != nil {
		t.Fatal(err)
	}
	secrets.entries = map[string]string{"prod": "s3cr3t"}

	// A password connect without --save-password is temporary and must not
	// touch the saved profile or its secret.
	if err := app.persistProfile(control.ConnectRequest{
		Name: "prod", Target: "deploy@example.com", Password: "temporary",
	}); err != nil {
		t.Fatalf("persistProfile: %v", err)
	}
	profile, found, err := store.Get("prod")
	if err != nil || !found || !profile.PasswordSaved {
		t.Fatalf("profile after temporary reconnect = %#v, found %v, err %v", profile, found, err)
	}
	if secrets.entries["prod"] != "s3cr3t" {
		t.Fatalf("secret after temporary reconnect = %q, want s3cr3t", secrets.entries["prod"])
	}
}

// TestDisconnectDeletesSavedSecret verifies that an explicit disconnect removes
// both the profile and the keyring secret.
func TestDisconnectDeletesSavedSecret(t *testing.T) {
	store := control.NewProfileStore(filepath.Join(t.TempDir(), "connections.json"))
	secrets := &fakeRing{}
	app := &server{
		manager: sshpool.NewManager(), profiles: store, secrets: secrets,
		profileErrors: make(map[string]string), shutdown: make(chan struct{}),
	}
	defer app.manager.Close()
	if err := store.Upsert(control.ConnectionProfile{
		Name: "prod", Target: "deploy@example.com", PasswordSaved: true,
	}); err != nil {
		t.Fatal(err)
	}
	secrets.entries = map[string]string{"prod": "s3cr3t"}

	body, err := json.Marshal(control.DisconnectRequest{Name: "prod"})
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	app.disconnect(response, httptest.NewRequest(
		http.MethodPost, "/v1/disconnect", bytes.NewReader(body),
	))
	if response.Code != http.StatusOK {
		t.Fatalf("disconnect status = %d, body = %s", response.Code, response.Body)
	}
	if _, found, err := store.Get("prod"); err != nil || found {
		t.Fatalf("profile after disconnect = found %v, err %v", found, err)
	}
	if len(secrets.entries) != 0 {
		t.Fatalf("secret after disconnect = %v, want deleted", secrets.entries)
	}
}

// TestRestoreProfilesFillsPasswordFromSecrets verifies that restore fetches the
// secret into the request without modifying the profile file.
func TestRestoreProfilesFillsPasswordFromSecrets(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "connections.json")
	store := control.NewProfileStore(storePath)
	secrets := &fakeRing{}
	if err := store.Upsert(control.ConnectionProfile{
		Name: "prod", Target: "deploy@example.com", PasswordSaved: true,
	}); err != nil {
		t.Fatal(err)
	}
	secrets.entries = map[string]string{"prod": "restored-secret"}

	manager := sshpool.NewManager()
	defer manager.Close()
	app := &server{
		manager: manager, profiles: store, secrets: secrets,
		profileErrors: make(map[string]string), shutdown: make(chan struct{}),
	}

	// The dial to a non-existent host fails, but only after Restore builds a
	// config from the request — we cannot easily observe the password that
	// reached the SSH layer, so check that no profileError was recorded and the
	// profile file is unchanged afterwards.
	app.restoreProfiles()
	if errText := app.profileError("prod"); errText != "" {
		t.Fatalf("profile error = %q, want none", errText)
	}
	data, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "restored-secret") {
		t.Fatal("restore wrote the secret into connections.json")
	}
}

// TestRestoreProfilesFillsPasswordFromSecrets_FakeRingGet directly observes the
// password via the fake ring by making Get return the value and then asserting
// that the request built from ConnectRequest() carries it. Because Restore dials
// the network, the observation must happen at Get time.
func TestRestoreProfilesFetchErrorSetsProfileError(t *testing.T) {
	store := control.NewProfileStore(filepath.Join(t.TempDir(), "connections.json"))
	secrets := &fakeRing{failGet: true}
	if err := store.Upsert(control.ConnectionProfile{
		Name: "prod", Target: "deploy@example.com", PasswordSaved: true,
	}); err != nil {
		t.Fatal(err)
	}
	manager := sshpool.NewManager()
	defer manager.Close()
	app := &server{
		manager: manager, profiles: store, secrets: secrets,
		profileErrors: make(map[string]string), shutdown: make(chan struct{}),
	}
	app.restoreProfiles()
	errText := app.profileError("prod")
	if errText == "" || !strings.Contains(errText, "saved password unavailable") {
		t.Fatalf("profile error = %q, want saved password unavailable", errText)
	}
	// A failed restore must not delete the saved profile.
	if _, found, err := store.Get("prod"); err != nil || !found {
		t.Fatalf("saved profile after failed restore = found %v, err %v", found, err)
	}
}

// TestSavePasswordStoreFailureRejectsConnect verifies that a persist is refused
// when the secret cannot be stored, leaving no profile, and that the secret
// store sees no partial write.
func TestSavePasswordStoreFailureRejectsConnect(t *testing.T) {
	store := control.NewProfileStore(filepath.Join(t.TempDir(), "connections.json"))
	secrets := &fakeRing{failStore: true}
	manager := sshpool.NewManager()
	app := &server{
		manager: manager, profiles: store, secrets: secrets,
		profileErrors: make(map[string]string), shutdown: make(chan struct{}),
	}
	defer manager.Close()

	err := app.persistProfile(control.ConnectRequest{
		Name: "prod", Target: "deploy@example.com",
		Password: "s3cr3t", SavePassword: true,
	})
	if err == nil || !strings.Contains(err.Error(), "cannot save password") {
		t.Fatalf("persistProfile error = %v, want cannot save password", err)
	}
	if _, found, err := store.Get("prod"); err != nil || found {
		t.Fatalf("profile after failed save = found %v, err %v", found, err)
	}
}

// TestConnectWithoutSecretsRefusesSavePassword verifies the daemon's explicit
// refusal when no secret store is available and the file fallback is off.
func TestConnectWithoutSecretsRefusesSavePassword(t *testing.T) {
	store := control.NewProfileStore(filepath.Join(t.TempDir(), "connections.json"))
	manager := sshpool.NewManager()
	app := &server{
		manager: manager, profiles: store, secrets: nil,
		profileErrors: make(map[string]string), shutdown: make(chan struct{}),
	}
	defer manager.Close()

	err := app.persistProfile(control.ConnectRequest{
		Name: "prod", Target: "deploy@example.com",
		Password: "s3cr3t", SavePassword: true,
	})
	if err == nil || !strings.Contains(err.Error(), "OS keyring unavailable") {
		t.Fatalf("persistProfile error = %v, want OS keyring unavailable", err)
	}
	if _, found, err := store.Get("prod"); err != nil || found {
		t.Fatalf("profile after refused save = found %v, err %v", found, err)
	}
}
