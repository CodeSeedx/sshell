package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestClientUploadsFileWithProgress(t *testing.T) {
	var received UploadRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		received.Name = query.Get("name")
		received.RemotePath = query.Get("remote_path")
		received.SourceName = query.Get("source_name")
		received.Size, _ = strconv.ParseInt(query.Get("size"), 10, 64)
		received.Overwrite, _ = strconv.ParseBool(query.Get("overwrite"))
		received.TimeoutSeconds, _ = strconv.Atoi(query.Get("timeout_seconds"))
		data, _ := io.ReadAll(r.Body)
		if string(data) != "payload" {
			http.Error(w, "wrong body", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(TransferResponse{
			Path: "incoming/file.txt", Bytes: int64(len(data)),
		})
	}))
	defer server.Close()

	client := testHTTPClient(server.URL)
	var transferred, total int64
	response, err := client.UploadFile(
		context.Background(),
		UploadRequest{
			Name: "prod", RemotePath: "incoming", SourceName: "file.txt",
			Size: 7, Overwrite: true, TimeoutSeconds: 9,
		},
		strings.NewReader("payload"),
		func(current, size int64) {
			transferred, total = current, size
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if response.Path != "incoming/file.txt" || response.Bytes != 7 {
		t.Fatalf("response = %#v", response)
	}
	if transferred != 7 || total != 7 {
		t.Fatalf("progress = %d/%d", transferred, total)
	}
	if received.Name != "prod" || received.RemotePath != "incoming" ||
		received.SourceName != "file.txt" || received.Size != 7 ||
		!received.Overwrite || received.TimeoutSeconds != 9 {
		t.Fatalf("request = %#v", received)
	}
}

func TestClientUploadRecognizesDestinationConflict(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(ErrorResponse{Error: "already exists"})
	}))
	defer server.Close()

	client := testHTTPClient(server.URL)
	_, err := client.UploadFile(context.Background(), UploadRequest{
		Name: "prod", RemotePath: "file.txt", Size: 0,
	}, bytes.NewReader(nil), nil)
	var existsError *DestinationExistsError
	if !errors.As(err, &existsError) || existsError.Path != "file.txt" {
		t.Fatalf("error = %#v", err)
	}
}

func TestClientPreparesAndUploadsRemainingFileBytes(t *testing.T) {
	var uploaded string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/files/upload-status":
			var request UploadRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil ||
				!request.Resume || request.SourceID != strings.Repeat("a", 64) {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(UploadResumeResponse{Path: "file.bin", Offset: 3})
		case "/v1/files/upload":
			if r.URL.Query().Get("resume_offset") != "3" || r.ContentLength != 4 {
				http.Error(w, "invalid offset", http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(r.Body)
			uploaded = string(data)
			_ = json.NewEncoder(w).Encode(TransferResponse{Path: "file.bin", Bytes: 7})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := testHTTPClient(server.URL)
	request := UploadRequest{
		Name: "prod", RemotePath: "file.bin", SourceName: "file.bin", Size: 7,
		Resume: true, SourceID: strings.Repeat("a", 64),
	}
	status, err := client.PrepareUpload(context.Background(), request)
	if err != nil || status.Offset != 3 {
		t.Fatalf("resume status = %#v, %v", status, err)
	}
	request.ResumeOffset = status.Offset
	var transferred, total int64
	response, err := client.UploadFile(
		context.Background(), request, strings.NewReader("load"),
		func(current, size int64) { transferred, total = current, size },
	)
	if err != nil {
		t.Fatal(err)
	}
	if uploaded != "load" || response.Bytes != 7 || transferred != 7 || total != 7 {
		t.Fatalf(
			"upload=%q response=%#v progress=%d/%d", uploaded, response, transferred, total,
		)
	}
}

func TestClientExplainsWhenRunningDaemonPredatesResumeEndpoints(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	client := testHTTPClient(server.URL)

	_, err := client.PrepareUpload(context.Background(), UploadRequest{
		Name: "prod", RemotePath: "file.bin", SourceName: "file.bin",
		Size: 7, Resume: true, SourceID: strings.Repeat("a", 64),
	})
	var upgradeError *DaemonUpgradeRequiredError
	if !errors.As(err, &upgradeError) {
		t.Fatalf("PrepareUpload error = %#v, want DaemonUpgradeRequiredError", err)
	}

	_, err = client.RemoteFileInfo(context.Background(), DownloadRequest{
		Name: "prod", RemotePath: "file.bin",
	})
	upgradeError = nil
	if !errors.As(err, &upgradeError) {
		t.Fatalf("RemoteFileInfo error = %#v, want DaemonUpgradeRequiredError", err)
	}
	if !strings.Contains(err.Error(), "sshell stop") {
		t.Fatalf("upgrade guidance = %q", err.Error())
	}
}

func TestClientDownloadsFramedFileWithProgress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", FileStreamMediaType)
		w.Header().Set(FileSizeHeader, "7")
		w.WriteHeader(http.StatusOK)
		stream := NewStreamEncoder(w, w.(http.Flusher).Flush)
		_, _ = stream.Stdout().Write([]byte("payload"))
		_ = stream.Exit(0)
	}))
	defer server.Close()

	client := testHTTPClient(server.URL)
	var destination bytes.Buffer
	var transferred, total int64
	response, err := client.DownloadFile(
		context.Background(),
		DownloadRequest{Name: "prod", RemotePath: "file.txt"},
		&destination,
		func(current, size int64) {
			transferred, total = current, size
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if destination.String() != "payload" || response.Bytes != 7 ||
		transferred != 7 || total != 7 {
		t.Fatalf(
			"download=%q response=%#v progress=%d/%d",
			destination.String(), response, transferred, total,
		)
	}
}

func TestClientDownloadPreservesPartialDataOnTransferTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", FileStreamMediaType)
		w.Header().Set(FileSizeHeader, "10")
		w.WriteHeader(http.StatusOK)
		stream := NewStreamEncoder(w, w.(http.Flusher).Flush)
		_, _ = stream.Stdout().Write([]byte("partial"))
		_ = stream.TransferTimeout(2 * time.Second)
	}))
	defer server.Close()

	client := testHTTPClient(server.URL)
	var destination bytes.Buffer
	_, err := client.DownloadFile(
		context.Background(),
		DownloadRequest{Name: "prod", RemotePath: "slow.bin", TimeoutSeconds: 2},
		&destination,
		nil,
	)
	var timeoutError *FileTransferTimeoutError
	if !errors.As(err, &timeoutError) || timeoutError.Limit != 2*time.Second {
		t.Fatalf("error = %#v", err)
	}
	if destination.String() != "partial" {
		t.Fatalf("partial data = %q", destination.String())
	}
}

func TestClientDownloadsRemainingBytesWithTotalProgress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request DownloadRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil ||
			request.ResumeOffset != 3 || request.ExpectedSize != 7 {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", FileStreamMediaType)
		w.Header().Set(FileSizeHeader, "7")
		w.Header().Set(FileModifiedHeader, "123")
		w.WriteHeader(http.StatusOK)
		stream := NewStreamEncoder(w, w.(http.Flusher).Flush)
		_, _ = stream.Stdout().Write([]byte("load"))
		_ = stream.Exit(0)
	}))
	defer server.Close()
	client := testHTTPClient(server.URL)
	var destination bytes.Buffer
	var transferred, total int64
	response, err := client.DownloadFile(
		context.Background(),
		DownloadRequest{
			Name: "prod", RemotePath: "file.bin", Resume: true,
			ResumeOffset: 3, ExpectedSize: 7, ExpectedModifiedUnixNano: 123,
		},
		&destination,
		func(current, size int64) { transferred, total = current, size },
	)
	if err != nil {
		t.Fatal(err)
	}
	if destination.String() != "load" || response.Bytes != 7 ||
		response.ModifiedUnixNano != 123 || transferred != 7 || total != 7 {
		t.Fatalf(
			"download=%q response=%#v progress=%d/%d",
			destination.String(), response, transferred, total,
		)
	}
}

func testHTTPClient(serverURL string) *Client {
	return NewClient(DaemonState{
		Address: strings.TrimPrefix(serverURL, "http://"),
		Token:   "test-token",
	})
}
