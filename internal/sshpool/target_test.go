package sshpool

import "testing"

func TestParseTarget(t *testing.T) {
	tests := []struct {
		name, input, user, wantUser, wantAddress string
		wantErr                                  bool
	}{
		{name: "hostname", input: "alice@example.com", wantUser: "alice", wantAddress: "example.com:22"},
		{name: "port", input: "alice@example.com:2222", wantUser: "alice", wantAddress: "example.com:2222"},
		{name: "override user", input: "example.com", user: "root", wantUser: "root", wantAddress: "example.com:22"},
		{name: "IPv6", input: "alice@[2001:db8::1]:2200", wantUser: "alice", wantAddress: "[2001:db8::1]:2200"},
		{name: "bare IPv6", input: "alice@2001:db8::1", wantUser: "alice", wantAddress: "[2001:db8::1]:22"},
		{name: "missing user", input: "example.com", wantErr: true},
		{name: "bad port", input: "alice@example.com:99999", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ParseTarget(test.input, test.user)
			if test.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseTarget returned an error: %v", err)
			}
			if got.User != test.wantUser || got.Address != test.wantAddress {
				t.Fatalf("got %#v, want user=%q address=%q", got, test.wantUser, test.wantAddress)
			}
		})
	}
}

func TestValidateName(t *testing.T) {
	for _, name := range []string{"prod", "web-01", "team_prod.example"} {
		if err := validateName(name); err != nil {
			t.Errorf("validateName(%q): %v", name, err)
		}
	}
	for _, name := range []string{"", "has space", "../escape", "server:22"} {
		if err := validateName(name); err == nil {
			t.Errorf("validateName(%q) unexpectedly succeeded", name)
		}
	}
}
