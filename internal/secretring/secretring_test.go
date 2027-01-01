package secretring

import (
	"errors"
	"testing"
)

func TestProbeKeyringRemovesProbeEntry(t *testing.T) {
	var setCalls, deleteCalls []string
	var setPassword string
	set := func(service, user, password string) error {
		setCalls = append(setCalls, service+"\x00"+user)
		setPassword = password
		return nil
	}
	remove := func(service, user string) error {
		deleteCalls = append(deleteCalls, service+"\x00"+user)
		return nil
	}

	if err := probeKeyringWith(set, remove); err != nil {
		t.Fatalf("probeKeyringWith = %v, want nil", err)
	}
	want := Service + "\x00" + probeAccount
	if len(setCalls) != 1 || setCalls[0] != want {
		t.Fatalf("set calls = %v, want [%q]", setCalls, want)
	}
	if len(deleteCalls) != 1 || deleteCalls[0] != want {
		t.Fatalf("delete calls = %v, want [%q]", deleteCalls, want)
	}
	if setPassword != "" {
		t.Fatalf("probe stored password %q, want empty", setPassword)
	}
}

func TestProbeKeyringReportsSetFailure(t *testing.T) {
	wantErr := errors.New("keyring unavailable")
	deleteCalled := false
	err := probeKeyringWith(
		func(string, string, string) error { return wantErr },
		func(string, string) error {
			deleteCalled = true
			return nil
		},
	)
	if !errors.Is(err, wantErr) {
		t.Fatalf("probeKeyringWith = %v, want %v", err, wantErr)
	}
	if deleteCalled {
		t.Fatal("delete was called after the probe write failed")
	}
}

func TestProbeKeyringIgnoresDeleteFailure(t *testing.T) {
	err := probeKeyringWith(
		func(string, string, string) error { return nil },
		func(string, string) error { return errors.New("cleanup failed") },
	)
	if err != nil {
		t.Fatalf("probeKeyringWith = %v, want nil when cleanup fails", err)
	}
}
