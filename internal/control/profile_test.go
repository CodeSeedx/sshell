package control

import (
	"os"
	"runtime"
	"strings"
	"testing"
)

func TestProfileStoreRoundTripNeverPersistsSecrets(t *testing.T) {
	path := ProfilesPath(t.TempDir() + string(os.PathSeparator) + "daemon.json")
	store := NewProfileStore(path)
	request := ConnectRequest{
		Name: "prod", Target: "deploy@example.com:2222", Identity: "~/.ssh/prod",
		KnownHosts: "~/.ssh/known_hosts", Password: "password-secret",
		Passphrase: "passphrase-secret", SavePassword: true,
	}
	if err := store.Upsert(ProfileFromConnectRequest(request)); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{request.Password, request.Passphrase} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("profile file contains secret %q", secret)
		}
	}
	profiles, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(profiles) != 1 || profiles[0].Name != request.Name || profiles[0].Target != request.Target {
		t.Fatalf("profiles = %#v", profiles)
	}
	if !profiles[0].PasswordSaved {
		t.Fatalf("profiles[0] = %#v, want password_saved", profiles[0])
	}

	updated := profiles[0]
	updated.Target = "deploy@example.net:22"
	if err := store.Upsert(updated); err != nil {
		t.Fatalf("replace profile: %v", err)
	}
	profile, found, err := store.Get("prod")
	if err != nil || !found || profile.Target != updated.Target {
		t.Fatalf("Get() = %#v, %v, %v", profile, found, err)
	}
	removed, err := store.Remove("prod")
	if err != nil || !removed {
		t.Fatalf("Remove() = %v, %v", removed, err)
	}
	if profiles, err := store.List(); err != nil || len(profiles) != 0 {
		t.Fatalf("profiles after remove = %#v, %v", profiles, err)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("profile permissions are too broad: %o", info.Mode().Perm())
		}
	}
}
