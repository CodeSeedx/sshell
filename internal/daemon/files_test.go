package daemon

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"sshell/internal/sshpool"
)

func TestUploadFileAcceptsPreResumeClientQuery(t *testing.T) {
	manager := sshpool.NewManager()
	defer manager.Close()
	server := &server{manager: manager}
	request := httptest.NewRequest(
		http.MethodPost,
		"/v1/files/upload?name=missing&remote_path=file.bin&source_name=file.bin&size=0&overwrite=false&timeout_seconds=0",
		http.NoBody,
	)
	response := httptest.NewRecorder()

	server.uploadFile(response, request)

	if response.Code != http.StatusBadGateway {
		t.Fatalf(
			"status = %d, body = %q; old client query was rejected before connection lookup",
			response.Code, response.Body.String(),
		)
	}
}
