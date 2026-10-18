package daemon

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	"sshell/internal/control"
	"sshell/internal/sshpool"
)

// minimalTestSSHServer is a self-contained in-process SSH server with an
// ed25519 host key, mirroring sshpool's test helper (which is not exported).
func minimalTestSSHServer(t *testing.T) (address string, stop func(), presentedKey ssh.PublicKey) {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostKey, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(hostKey)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var connections sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			go func() {
				defer connections.Done()
				conn, channels, requests, err := ssh.NewServerConn(raw, config)
				if err != nil {
					_ = raw.Close()
					return
				}
				defer conn.Close()
				go func() {
					for request := range requests {
						if request.WantReply {
							_ = request.Reply(false, nil)
						}
					}
				}()
				for newChannel := range channels {
					if newChannel.ChannelType() != "session" {
						_ = newChannel.Reject(ssh.UnknownChannelType, "session required")
						continue
					}
					channel, reqs, err := newChannel.Accept()
					if err != nil {
						continue
					}
					go func() {
						for request := range reqs {
							if request.WantReply {
								_ = request.Reply(false, nil)
							}
						}
					}()
					_ = channel.Close()
				}
			}()
		}
	}()

	stop = func() {
		_ = listener.Close()
		<-done
		connections.Wait()
	}
	return listener.Addr().String(), stop, hostKey.PublicKey()
}

// TestConnectHandlerSurfacesHostKeyIssueBody verifies the daemon's connect
// endpoint responds to an unknown host with the structured HostKey body the
// CLI needs, then succeeds after the key is recorded — all through the real
// HTTP handler and a real SSH server.
func TestConnectHandlerSurfacesHostKeyIssueBody(t *testing.T) {
	address, stop, presentedKey := minimalTestSSHServer(t)
	defer stop()
	app := &server{
		manager:       sshpool.NewManager(),
		profiles:      control.NewProfileStore(filepath.Join(t.TempDir(), "connections.json")),
		profileErrors: make(map[string]string),
		shutdown:      make(chan struct{}),
	}
	defer app.manager.Close()

	knownHostsPath := filepath.Join(t.TempDir(), "known_hosts")
	req := control.ConnectRequest{
		Name: "trust", Target: "tester@" + address, Password: "unused",
		KnownHosts: knownHostsPath, NoSave: true,
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}

	recorder := httptest.NewRecorder()
	app.connect(recorder, httptest.NewRequest(
		http.MethodPost, "/v1/connect", bytes.NewReader(body),
	))
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body)
	}
	var errorBody control.ConnectErrorBody
	if err := json.NewDecoder(recorder.Body).Decode(&errorBody); err != nil {
		t.Fatal(err)
	}
	if errorBody.Error == "" {
		t.Fatalf("error body has no message: %+v", errorBody)
	}
	if errorBody.HostKey == nil {
		t.Fatalf("host_key missing: %+v", errorBody)
	}
	issue := errorBody.HostKey
	if issue.Status != control.HostKeyUnknown {
		t.Fatalf("status = %q, want unknown", issue.Status)
	}
	if issue.Host != address {
		t.Fatalf("host = %q, want %q", issue.Host, address)
	}
	if issue.Fingerprint != ssh.FingerprintSHA256(presentedKey) {
		t.Fatalf("fingerprint = %q, want %q", issue.Fingerprint, ssh.FingerprintSHA256(presentedKey))
	}
	if issue.KnownHosts != knownHostsPath {
		t.Fatalf("known_hosts = %q, want %q", issue.KnownHosts, knownHostsPath)
	}

	// Record the key exactly as the CLI would, then retry the same request:
	// the connect must now succeed with strict verification in place.
	if err := control.AppendKnownHost(issue.KnownHosts, issue.Host, issue.Key); err != nil {
		t.Fatalf("AppendKnownHost: %v", err)
	}
	recorder = httptest.NewRecorder()
	app.connect(recorder, httptest.NewRequest(
		http.MethodPost, "/v1/connect", bytes.NewReader(body),
	))
	if recorder.Code != http.StatusOK {
		t.Fatalf("retry status = %d, body = %s", recorder.Code, recorder.Body)
	}
	var response control.ConnectResponse
	if err := json.NewDecoder(recorder.Body).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.Persisted {
		t.Fatalf("NoSave connect must not persist, got %+v", response)
	}
}

// TestConnectHandlerGenericErrorKeepsPlainBody proves that non-host-key
// failures still produce the plain ErrorResponse shape.
func TestConnectHandlerGenericErrorKeepsPlainBody(t *testing.T) {
	app := &server{
		manager:       sshpool.NewManager(),
		profiles:      control.NewProfileStore(filepath.Join(t.TempDir(), "connections.json")),
		profileErrors: make(map[string]string),
		shutdown:      make(chan struct{}),
	}
	defer app.manager.Close()

	// 127.0.0.1:1 is virtually always refused → dial error, not host-key.
	req := control.ConnectRequest{
		Name: "unreachable", Target: "tester@127.0.0.1:1", Password: "unused", NoSave: true,
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	app.connect(recorder, httptest.NewRequest(
		http.MethodPost, "/v1/connect", bytes.NewReader(body),
	))
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body)
	}
	var errorBody control.ConnectErrorBody
	if err := json.NewDecoder(recorder.Body).Decode(&errorBody); err != nil {
		t.Fatal(err)
	}
	if errorBody.HostKey != nil {
		t.Fatalf("generic error carried host_key: %+v", errorBody)
	}
	if errorBody.Error == "" {
		t.Fatalf("generic error body has no message: %+v", errorBody)
	}
}
