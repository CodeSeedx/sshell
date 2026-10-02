package daemon

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"sshell/internal/control"
	"sshell/internal/sshpool"
)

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
